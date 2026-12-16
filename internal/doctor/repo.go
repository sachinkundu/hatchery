package doctor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"hatchery/internal/executil"
	"hatchery/internal/linear"
	"hatchery/internal/packs"
)

const (
	defaultCloneTimeout = 2 * time.Minute
	defaultSetupTimeout = 5 * time.Minute
)

// RepoCloner clones a project repository's base branch into a temporary directory
// and returns the checkout path plus a cleanup callback.
type RepoCloner interface {
	Clone(ctx context.Context, cfg linear.ProjectConfig) (dir string, cleanup func(), err error)
}

// SetupResult captures the outcome of running setup_command and inspecting git status.
type SetupResult struct {
	Output       string
	DirtyEntries []string
}

// SetupRunner executes a repository's setup_command and reports whether the
// Git working tree remained clean (`git status --porcelain`).
type SetupRunner interface {
	RunSetup(ctx context.Context, repoDir, command string) (SetupResult, error)
}

func runRepoChecks(ctx context.Context, report *Report, cfg linear.ProjectConfig, pack packs.Pack, opts Options, deps Deps) packs.EffectiveProjectConfig {
	repoDir, cleanup, ok := resolveRepoDir(ctx, report, cfg, opts, deps)
	if !ok {
		return packs.MergeProjectConfig(pack, cfg, packs.ProjectDelta{}, "")
	}
	if cleanup != nil {
		defer cleanup()
	}

	root, err := os.OpenRoot(repoDir)
	if err != nil {
		report.Add(CheckResult{
			Seam:        SeamRepo,
			Name:        "repo_checkout",
			Status:      StatusFail,
			Detail:      fmt.Sprintf("failed to open repository root %q: %v", repoDir, err),
			Remediation: "Ensure --repo-dir points to a readable local directory.",
		})
		return packs.MergeProjectConfig(pack, cfg, packs.ProjectDelta{}, "")
	}
	defer func() { _ = root.Close() }()
	repoFS := root.FS()

	checkRepoConventions(report, pack, repoFS)
	delta := checkProjectDelta(report, repoDir)
	eff := packs.MergeProjectConfig(pack, cfg, delta, repoDir)
	checkReferencedRepoPaths(report, pack, cfg, delta, eff, repoFS)
	checkSetupCommand(ctx, report, repoDir, eff.SetupCommand, cfg.DeveloperDir, opts, deps)
	return eff
}

func resolveRepoDir(ctx context.Context, report *Report, cfg linear.ProjectConfig, opts Options, deps Deps) (string, func(), bool) {
	if dir := strings.TrimSpace(opts.RepoDir); dir != "" {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			report.Add(CheckResult{
				Seam:        SeamRepo,
				Name:        "repo_checkout",
				Status:      StatusFail,
				Detail:      fmt.Sprintf("--repo-dir %q does not exist or is not a directory", dir),
				Remediation: "Pass a valid local repository directory to --repo-dir or omit it to shallow-clone base_branch.",
			})
			return "", nil, false
		}
		report.Add(CheckResult{
			Seam:   SeamRepo,
			Name:   "repo_checkout",
			Status: StatusPass,
			Detail: fmt.Sprintf("inspecting local checkout %s", dir),
		})
		return dir, nil, true
	}

	cloner := deps.RepoCloner
	if cloner == nil {
		cloner = GitRepoCloner{}
	}
	dir, cleanup, err := cloner.Clone(ctx, cfg)
	if err != nil {
		report.Add(CheckResult{
			Seam:        SeamRepo,
			Name:        "repo_checkout",
			Status:      StatusFail,
			Detail:      fmt.Sprintf("failed to shallow-clone %s (%s): %v", cfg.Repo, cfg.BaseBranch, err),
			Remediation: "Verify Git credentials and network reachability, or pass --repo-dir <local-checkout>.",
		})
		return "", nil, false
	}
	report.Add(CheckResult{
		Seam:   SeamRepo,
		Name:   "repo_checkout",
		Status: StatusPass,
		Detail: fmt.Sprintf("shallow-cloned %s (branch %s)", cfg.Repo, cfg.BaseBranch),
	})
	return dir, cleanup, true
}

func checkRepoConventions(report *Report, pack packs.Pack, repoFS fs.FS) {
	conv := pack.Config.Conventions
	checks := []struct {
		name        string
		relPath     string
		remediation string
	}{
		{
			name:        "convention_agents_md",
			relPath:     conv.AgentsMD,
			remediation: fmt.Sprintf("Add %s documenting repository architecture invariants, build/test commands, and pre-push checks.", conv.AgentsMD),
		},
		{
			name:        "convention_openspec_config",
			relPath:     conv.OpenSpecConfig,
			remediation: fmt.Sprintf("Initialize OpenSpec (%s) so planning stages have project context and artifact rules.", conv.OpenSpecConfig),
		},
		{
			name:        "convention_makefile",
			relPath:     conv.Makefile,
			remediation: fmt.Sprintf("Add a %s exposing deterministic build/verify targets (e.g. make check).", conv.Makefile),
		},
	}

	for _, item := range checks {
		if strings.TrimSpace(item.relPath) == "" {
			continue
		}
		if regularFileInFS(repoFS, item.relPath) {
			report.Add(CheckResult{
				Seam:   SeamRepo,
				Name:   item.name,
				Status: StatusPass,
				Detail: fmt.Sprintf("found %s", item.relPath),
			})
		} else {
			report.Add(CheckResult{
				Seam:        SeamRepo,
				Name:        item.name,
				Status:      StatusWarn,
				Detail:      fmt.Sprintf("optional convention file %s not found", item.relPath),
				Remediation: item.remediation,
			})
		}
	}
}

func checkProjectDelta(report *Report, repoDir string) packs.ProjectDelta {
	delta, err := packs.LoadProjectDelta(repoDir)
	if err != nil {
		report.Add(CheckResult{
			Seam:        SeamRepo,
			Name:        "hatchery_delta",
			Status:      StatusFail,
			Detail:      fmt.Sprintf("invalid .hatchery/ extension: %v", err),
			Remediation: "Fix .hatchery/config.yaml schema/paths or .hatchery/agents/{architect,builder,reviewer,qa}.md (no symlinks, unknown fields, non-canonical filenames, or Go template delimiters {{ / }}).",
		})
		return packs.ProjectDelta{}
	}

	if !delta.HasConfig && len(delta.Agents) == 0 {
		report.Add(CheckResult{
			Seam:   SeamRepo,
			Name:   "hatchery_delta",
			Status: StatusPass,
			Detail: "no .hatchery/ overrides present (using platform pack defaults)",
		})
		return delta
	}

	var parts []string
	if delta.HasConfig {
		parts = append(parts, ".hatchery/config.yaml")
	}
	if len(delta.Agents) > 0 {
		hats := make([]string, 0, len(delta.Agents))
		for hat := range delta.Agents {
			hats = append(hats, hat.Filename())
		}
		slices.Sort(hats)
		parts = append(parts, ".hatchery/agents/["+strings.Join(hats, ", ")+"]")
	}
	report.Add(CheckResult{
		Seam:   SeamRepo,
		Name:   "hatchery_delta",
		Status: StatusPass,
		Detail: fmt.Sprintf("validated %s", strings.Join(parts, " + ")),
	})
	return delta
}

func checkReferencedRepoPaths(
	report *Report,
	pack packs.Pack,
	cfg linear.ProjectConfig,
	delta packs.ProjectDelta,
	eff packs.EffectiveProjectConfig,
	repoFS fs.FS,
) {
	checkReferencedPath(
		report,
		"repo_design_system_path",
		"design_system_path",
		eff.UIDesign.DesignSystemPath,
		delta.Config.UIDesign.DesignSystemPath != "" || cfg.UIDesign.DesignSystemPath != "",
		pack.Config.Conventions.DesignSystemPath,
		eff.UIDesign.IsEnabled(),
		repoFS,
	)
	checkReferencedPath(
		report,
		"repo_screens_path",
		"screens_path",
		eff.UIDesign.ScreensPath,
		delta.Config.UIDesign.ScreensPath != "" || cfg.UIDesign.ScreensPath != "",
		pack.Config.Conventions.ScreensPath,
		eff.UIDesign.IsEnabled(),
		repoFS,
	)
}

func checkReferencedPath(
	report *Report,
	checkName, fieldName, effPath string,
	explicitlyConfigured bool,
	conventionPath string,
	uiEnabled bool,
	repoFS fs.FS,
) {
	if effPath != "" {
		if regularFileInFS(repoFS, effPath) {
			report.Add(CheckResult{
				Seam:   SeamRepo,
				Name:   checkName,
				Status: StatusPass,
				Detail: fmt.Sprintf("%s %q exists", fieldName, effPath),
			})
			return
		}
		report.Add(CheckResult{
			Seam:        SeamRepo,
			Name:        checkName,
			Status:      StatusFail,
			Detail:      fmt.Sprintf("configured %s %q does not exist as a regular file", fieldName, effPath),
			Remediation: fmt.Sprintf("Create %s in the repository or update %s in .hatchery/config.yaml / projects.json.", effPath, fieldName),
		})
		return
	}

	if !explicitlyConfigured && uiEnabled && strings.TrimSpace(conventionPath) != "" {
		report.Add(CheckResult{
			Seam:        SeamRepo,
			Name:        checkName,
			Status:      StatusWarn,
			Detail:      fmt.Sprintf("UI design is enabled but default %s %q was not found", fieldName, conventionPath),
			Remediation: fmt.Sprintf("Add %s or set ui_design.%s explicitly.", conventionPath, fieldName),
		})
	}
}

func checkSetupCommand(ctx context.Context, report *Report, repoDir, setupCmd, developerDir string, opts Options, deps Deps) {
	trimmed := strings.TrimSpace(setupCmd)
	if trimmed == "" {
		report.Add(CheckResult{
			Seam:   SeamRepo,
			Name:   "repo_setup_command",
			Status: StatusPass,
			Detail: "no setup_command configured",
		})
		return
	}

	if !opts.RunSetup {
		report.Add(CheckResult{
			Seam:        SeamRepo,
			Name:        "repo_setup_command",
			Status:      StatusWarn,
			Detail:      fmt.Sprintf("setup_command %q skipped (pass --run-setup to verify clean git status)", trimmed),
			Remediation: "Re-run with --run-setup to execute setup_command and verify `git status --porcelain` stays clean.",
		})
		return
	}

	runner := deps.SetupRunner
	if runner == nil {
		runner = ShellSetupRunner{DeveloperDir: developerDir}
	}
	res, err := runner.RunSetup(ctx, repoDir, trimmed)
	if err != nil {
		detail := fmt.Sprintf("setup_command %q failed: %v", trimmed, err)
		if snippet := strings.TrimSpace(res.Output); snippet != "" {
			if len(snippet) > 240 {
				snippet = snippet[:240] + "..."
			}
			detail += " (" + snippet + ")"
		}
		report.Add(CheckResult{
			Seam:        SeamRepo,
			Name:        "repo_setup_command",
			Status:      StatusFail,
			Detail:      detail,
			Remediation: "Fix setup_command so it succeeds cleanly on a fresh checkout.",
		})
		return
	}

	if len(res.DirtyEntries) > 0 {
		report.Add(CheckResult{
			Seam:        SeamRepo,
			Name:        "repo_setup_command",
			Status:      StatusFail,
			Detail:      fmt.Sprintf("setup_command %q left %d dirty git status entry(s): %s", trimmed, len(res.DirtyEntries), strings.Join(res.DirtyEntries, ", ")),
			Remediation: "Add generated files to .gitignore so setup_command leaves `git status --porcelain` empty.",
		})
		return
	}

	report.Add(CheckResult{
		Seam:   SeamRepo,
		Name:   "repo_setup_command",
		Status: StatusPass,
		Detail: fmt.Sprintf("setup_command %q succeeded and left git status clean", trimmed),
	})
}

func regularFileInFS(fsys fs.FS, relPath string) bool {
	trimmed := strings.TrimSpace(relPath)
	if trimmed == "" || strings.HasPrefix(trimmed, "/") || strings.ContainsAny(trimmed, "\\\x00") {
		return false
	}
	for seg := range strings.SplitSeq(trimmed, "/") {
		if seg == ".." {
			return false
		}
	}
	clean := path.Clean(trimmed)
	if clean == "." || clean == "" || !fs.ValidPath(clean) {
		return false
	}
	info, err := lstatFS(fsys, clean)
	if err != nil {
		return false
	}
	return info.Mode()&fs.ModeSymlink == 0 && info.Mode().IsRegular()
}

func lstatFS(fsys fs.FS, name string) (fs.FileInfo, error) {
	if rl, ok := fsys.(fs.ReadLinkFS); ok {
		return rl.Lstat(name)
	}
	return fs.Stat(fsys, name)
}

// GitRepoCloner performs a shallow single-branch git clone into a temporary directory
// using executil.WriteGitAskPass so credentials are never passed on argv.
type GitRepoCloner struct {
	Timeout time.Duration
}

// Clone shallow-clones cfg.BaseBranch from cfg.GitRemote into a temporary directory.
func (c GitRepoCloner) Clone(ctx context.Context, cfg linear.ProjectConfig) (string, func(), error) {
	remote := strings.TrimSpace(cfg.GitRemote)
	if remote == "" {
		return "", nil, errors.New("git_remote is empty")
	}
	branch := strings.TrimSpace(cfg.BaseBranch)
	if branch == "" {
		branch = "main"
	}

	tmpDir, err := os.MkdirTemp("", "hatchery-doctor-repo-*")
	if err != nil {
		return "", nil, fmt.Errorf("create temp dir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }

	askPassDir, err := os.MkdirTemp("", "hatchery-doctor-auth-*")
	if err != nil {
		cleanup()
		return "", nil, fmt.Errorf("create temp auth dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(askPassDir) }()

	timeout := c.Timeout
	if timeout <= 0 {
		timeout = defaultCloneTimeout
	}
	cloneCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if user, tok := gitCloneCredentials(cloneCtx, cfg); tok != "" {
		askPassPath, apErr := executil.WriteGitAskPass(askPassDir)
		if apErr != nil {
			cleanup()
			return "", nil, apErr
		}
		env = append(env,
			"GIT_ASKPASS="+askPassPath,
			"GIT_USER="+user,
			"GIT_TOKEN="+tok,
		)
	}

	cmd := exec.CommandContext(cloneCtx, "git", "clone", "--depth=1", "--single-branch", "--branch", branch, "--", remote, tmpDir) //nolint:gosec // args are separated with -- and credentials travel via GIT_ASKPASS env
	cmd.Env = env
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		cleanup()
		msg := strings.TrimSpace(out.String())
		if len(msg) > 240 {
			msg = msg[:240] + "..."
		}
		if msg != "" {
			return "", nil, fmt.Errorf("%w: %s", err, msg)
		}
		return "", nil, err
	}
	return tmpDir, cleanup, nil
}

func gitCloneCredentials(ctx context.Context, cfg linear.ProjectConfig) (user, token string) {
	switch effectiveGitProvider(cfg) {
	case "github":
		ts := loadGitHubTokenSource(strings.TrimSpace(os.Getenv("HATCHERY_GITHUB_API_URL")))
		if ts == nil {
			return "", ""
		}
		tok, err := ts.Token(ctx)
		if err != nil {
			return "", ""
		}
		return "x-access-token", tok
	default:
		tok := loadDoctorSecret("FORGEJO_TOKEN", "forgejo-token")
		if tok == "" {
			return "", ""
		}
		u := strings.TrimSpace(cfg.BotUsername)
		if u == "" {
			u = loadDoctorSecret("FORGEJO_USER", "forgejo-user")
		}
		if u == "" {
			u = "hatchery-bot"
		}
		return u, tok
	}
}

// ShellSetupRunner executes setup_command with `/bin/sh -c` under a scrubbed
// minimal environment (allowlisted non-secret variables plus isolated temp HOME
// and TMPDIR) and verifies `git status --porcelain`.
type ShellSetupRunner struct {
	Timeout      time.Duration
	DeveloperDir string
}

// RunSetup executes command in repoDir under a scrubbed minimal environment
// and inspects `git status --porcelain`.
func (r ShellSetupRunner) RunSetup(ctx context.Context, repoDir, command string) (SetupResult, error) {
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = defaultSetupTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	scratchRoot, err := os.MkdirTemp("", "hatchery-doctor-setup-*")
	if err != nil {
		return SetupResult{}, fmt.Errorf("create setup scratch dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(scratchRoot) }()

	homeDir := filepath.Join(scratchRoot, "home")
	tmpDir := filepath.Join(scratchRoot, "tmp")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		return SetupResult{}, fmt.Errorf("create setup HOME dir: %w", err)
	}
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return SetupResult{}, fmt.Errorf("create setup TMPDIR dir: %w", err)
	}
	env := buildScrubbedSetupEnv(homeDir, tmpDir, r.DeveloperDir)

	cmd := exec.CommandContext(runCtx, "/bin/sh", "-c", command) //nolint:gosec // explicitly opt-in via --run-setup; executed with scrubbed allowlisted env
	cmd.Dir = repoDir
	cmd.Env = env
	var combined bytes.Buffer
	cmd.Stdout = &combined
	cmd.Stderr = &combined
	if err := cmd.Run(); err != nil {
		return SetupResult{Output: combined.String()}, err
	}

	statusCmd := exec.CommandContext(runCtx, "git", "status", "--porcelain")
	statusCmd.Dir = repoDir
	statusCmd.Env = append(slices.Clone(env), "GIT_TERMINAL_PROMPT=0")
	statusOut, err := statusCmd.Output()
	if err != nil {
		return SetupResult{Output: combined.String()}, fmt.Errorf("git status --porcelain: %w", err)
	}
	var dirty []string
	for line := range strings.SplitSeq(string(statusOut), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			dirty = append(dirty, trimmed)
		}
	}
	return SetupResult{
		Output:       combined.String(),
		DirtyEntries: dirty,
	}, nil
}

func buildScrubbedSetupEnv(homeDir, tmpDir, developerDir string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + homeDir,
		"TMPDIR=" + tmpDir,
	}
	if lang := strings.TrimSpace(os.Getenv("LANG")); lang != "" {
		env = append(env, "LANG="+lang)
	}
	if lcAll := strings.TrimSpace(os.Getenv("LC_ALL")); lcAll != "" {
		env = append(env, "LC_ALL="+lcAll)
	}
	if devDir := strings.TrimSpace(developerDir); devDir != "" {
		env = append(env, "DEVELOPER_DIR="+devDir)
	}
	return env
}
