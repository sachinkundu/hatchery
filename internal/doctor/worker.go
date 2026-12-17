package doctor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"hatchery/internal/packs"
)

const defaultSSHProbeTimeout = 15 * time.Second

var (
	doctorToolNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._+-]{0,63}$`)
	doctorSSHHostRe  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._@:-]{0,127}$`)
)

// ToolProbeResult reports whether a single required binary was found on the target worker.
type ToolProbeResult struct {
	Found  bool
	Path   string
	Detail string
}

// ToolProber checks availability of required binaries on a local or remote worker.
type ToolProber interface {
	ProbeTools(ctx context.Context, tools []string) (map[string]ToolProbeResult, error)
}

func runWorkerChecks(ctx context.Context, report *Report, eff packs.EffectiveProjectConfig, opts Options, deps Deps) {
	if len(eff.RequiresTools) == 0 {
		report.Add(CheckResult{
			Seam:   SeamWorker,
			Name:   "worker_tools",
			Status: StatusPass,
			Detail: "platform pack declares no required worker binaries",
		})
		return
	}

	prober, skipReason := resolveToolProber(eff, opts, deps)
	if prober == nil {
		report.Add(CheckResult{
			Seam:        SeamWorker,
			Name:        "worker_tools_probe",
			Status:      StatusWarn,
			Detail:      skipReason,
			Remediation: workerProbeRemediation(eff.CodeRunner),
		})
		return
	}

	results, err := prober.ProbeTools(ctx, eff.RequiresTools)
	if err != nil {
		report.Add(CheckResult{
			Seam:        SeamWorker,
			Name:        "worker_tools_probe",
			Status:      StatusFail,
			Detail:      fmt.Sprintf("failed to probe worker tools: %v", err),
			Remediation: workerProbeRemediation(eff.CodeRunner),
		})
		return
	}

	for _, tool := range eff.RequiresTools {
		res, ok := results[tool]
		if !ok || !res.Found {
			detail := fmt.Sprintf("required tool %q not found on %s worker PATH", tool, effectiveRunnerLabel(eff.CodeRunner))
			if res.Detail != "" {
				detail = res.Detail
			}
			report.Add(CheckResult{
				Seam:        SeamWorker,
				Name:        "tool_" + tool,
				Status:      StatusFail,
				Detail:      detail,
				Remediation: toolRemediation(tool),
			})
			continue
		}
		detail := fmt.Sprintf("found %s", tool)
		if res.Path != "" {
			detail = fmt.Sprintf("found at %s", res.Path)
		}
		report.Add(CheckResult{
			Seam:   SeamWorker,
			Name:   "tool_" + tool,
			Status: StatusPass,
			Detail: detail,
		})
	}
}

func resolveToolProber(eff packs.EffectiveProjectConfig, opts Options, deps Deps) (ToolProber, string) {
	if deps.ToolProber != nil {
		return deps.ToolProber, ""
	}
	if sshHost := strings.TrimSpace(opts.WorkerSSH); sshHost != "" {
		return SSHToolProber{Host: sshHost}, ""
	}
	curOS := hostOS(deps)
	runner := effectiveRunnerLabel(eff.CodeRunner)
	if opts.LocalTools || runnerMatchesHostOS(runner, curOS) {
		return LocalToolProber{}, ""
	}
	return nil, fmt.Sprintf("skipping local tool probe on %s for runner=%s (pass --worker-ssh <host> or --local-tools)", curOS, runner)
}

func runnerMatchesHostOS(runner, goos string) bool {
	switch runner {
	case packs.RunnerMacOS:
		return goos == "darwin"
	default:
		return goos == "linux"
	}
}

func effectiveRunnerLabel(runner string) string {
	r := strings.ToLower(strings.TrimSpace(runner))
	if r == "" {
		return packs.RunnerFirecracker
	}
	return r
}

func workerProbeRemediation(runner string) string {
	if effectiveRunnerLabel(runner) == packs.RunnerMacOS {
		return "Run `hatchery doctor <project> --local-tools` on the macOS worker or pass `--worker-ssh <macos-host>`."
	}
	return "Run `hatchery doctor <project>` on the Linux worker host (homedesktop) or pass `--worker-ssh homedesktop` / `--local-tools`."
}

func toolRemediation(tool string) string {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "axe":
		return "Install axe on the macOS worker: brew install cameroncooke/axe/axe"
	case "img2webp":
		return "Install WebP tools on the macOS worker: brew install webp"
	case "xcodebuild", "xcrun":
		return "Install Xcode and select it with `sudo xcode-select -s /Applications/Xcode.app/Contents/Developer`."
	case "sips", "lockf":
		return "Ensure macOS system utilities (/usr/bin) are present on the LaunchAgent PATH."
	case "hatchery-sim":
		return "Install hatchery-macos and symlink ~/.local/bin/hatchery-sim -> ~/.local/bin/hatchery-macos (and run `hatchery-sim init`)."
	default:
		return fmt.Sprintf("Install %q and ensure it is available on the target worker PATH.", tool)
	}
}

// LocalToolProber probes required binaries on the current machine using the
// process PATH augmented with Hatchery's standard worker directories.
type LocalToolProber struct {
	HomeDir    string
	BasePath   string
	LookInPath func(tool string, dirs []string) (string, bool)
}

// ProbeTools checks each tool in tools against the augmented local worker PATH.
func (p LocalToolProber) ProbeTools(_ context.Context, tools []string) (map[string]ToolProbeResult, error) {
	dirs := p.searchDirs()
	lookFn := p.LookInPath
	if lookFn == nil {
		lookFn = lookupToolInDirs
	}

	out := make(map[string]ToolProbeResult, len(tools))
	for _, tool := range tools {
		trimmed := strings.TrimSpace(tool)
		if !doctorToolNameRe.MatchString(trimmed) {
			return nil, fmt.Errorf("invalid tool name %q", tool)
		}
		if resolved, ok := lookFn(trimmed, dirs); ok {
			out[tool] = ToolProbeResult{Found: true, Path: resolved}
		} else {
			out[tool] = ToolProbeResult{Found: false}
		}
	}
	return out, nil
}

func (p LocalToolProber) searchDirs() []string {
	home := strings.TrimSpace(p.HomeDir)
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	basePath := p.BasePath
	if basePath == "" {
		basePath = os.Getenv("PATH")
	}

	var raw []string
	if home != "" {
		raw = append(raw,
			filepath.Join(home, "drive", "bin"),
			filepath.Join(home, ".opencode", "bin"),
			filepath.Join(home, ".local", "bin"),
		)
	}
	raw = append(raw, "/opt/homebrew/bin", "/usr/local/bin")
	raw = append(raw, filepath.SplitList(basePath)...)
	raw = append(raw, "/usr/bin", "/bin", "/usr/sbin", "/sbin")

	seen := make(map[string]struct{}, len(raw))
	dirs := make([]string, 0, len(raw))
	for _, d := range raw {
		clean := strings.TrimSpace(d)
		if clean == "" {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		dirs = append(dirs, clean)
	}
	return dirs
}

func lookupToolInDirs(tool string, dirs []string) (string, bool) {
	for _, dir := range dirs {
		candidate := filepath.Join(dir, tool)
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		if info.Mode().Perm()&0o111 != 0 {
			return candidate, true
		}
	}
	return "", false
}

// SSHToolProber probes required binaries on a remote worker over non-interactive SSH.
type SSHToolProber struct {
	Host    string
	Timeout time.Duration
	RunCmd  func(ctx context.Context, host, script string) (string, error)
}

// ValidateSSHHost rejects empty hosts, leading option dashes, whitespace, and control characters.
func ValidateSSHHost(host string) (string, error) {
	trimmed := strings.TrimSpace(host)
	if trimmed == "" {
		return "", errors.New("ssh host must not be empty")
	}
	if strings.HasPrefix(trimmed, "-") || !doctorSSHHostRe.MatchString(trimmed) {
		return "", fmt.Errorf("invalid ssh host %q", host)
	}
	return trimmed, nil
}

// ProbeTools checks each tool in tools on the remote worker host over SSH.
func (p SSHToolProber) ProbeTools(ctx context.Context, tools []string) (map[string]ToolProbeResult, error) {
	host, err := ValidateSSHHost(p.Host)
	if err != nil {
		return nil, err
	}
	validTools := make([]string, 0, len(tools))
	for _, tool := range tools {
		trimmed := strings.TrimSpace(tool)
		if !doctorToolNameRe.MatchString(trimmed) {
			return nil, fmt.Errorf("invalid tool name %q", tool)
		}
		validTools = append(validTools, trimmed)
	}

	script := buildSSHProbeScript(validTools)
	runFn := p.RunCmd
	if runFn == nil {
		runFn = p.runSSH
	}
	rawOut, err := runFn(ctx, host, script)
	if err != nil {
		return nil, err
	}
	return parseToolProbeOutput(validTools, rawOut), nil
}

func (p SSHToolProber) runSSH(ctx context.Context, host, script string) (string, error) {
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = defaultSSHProbeTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "--", host, script) //nolint:gosec // host and tool names strictly regex-validated above and separated with --
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return "", fmt.Errorf("ssh %s: %w (%s)", host, err, errMsg)
		}
		return "", fmt.Errorf("ssh %s: %w", host, err)
	}
	return stdout.String(), nil
}

func buildSSHProbeScript(tools []string) string {
	var b strings.Builder
	b.WriteString(`PATH="$HOME/drive/bin:$HOME/.opencode/bin:$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:$PATH:/usr/bin:/bin:/usr/sbin:/sbin"; `)
	for _, tool := range tools {
		fmt.Fprintf(&b, `p=$(command -v %s 2>/dev/null || true); printf '%%s=%%s\n' %s "$p"; `, tool, tool)
	}
	return b.String()
}

func parseToolProbeOutput(tools []string, raw string) map[string]ToolProbeResult {
	out := make(map[string]ToolProbeResult, len(tools))
	for _, tool := range tools {
		out[tool] = ToolProbeResult{Found: false}
	}
	for line := range strings.SplitSeq(raw, "\n") {
		key, val, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if _, tracked := out[key]; !tracked {
			continue
		}
		if val != "" {
			out[key] = ToolProbeResult{Found: true, Path: val}
		}
	}
	return out
}
