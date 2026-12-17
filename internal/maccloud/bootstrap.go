package maccloud

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"hatchery/internal/microvm"
)

const (
	DefaultHomedesktopTailscaleIP = "100.117.123.66"
	DefaultHomedesktopHost        = "homedesktop.tailde98db.ts.net"
	DefaultDriveDir               = "$HOME/drive"
	cloudBootstrapEnvPath         = "/tmp/.hatchery-cloud-env"
	cloudGitHubAppKeyPath         = "/tmp/.hatchery-github-app.pem"
	bootstrapExecTimeoutSeconds   = 180
)

// BootstrapConfig holds runtime configuration and secrets staged onto a cloud
// macOS host to bring up ephemeral Tailscale and hatchery-macos.
type BootstrapConfig struct {
	TailscaleAuthKey       string
	HatchetServerURL       string
	HatchetGRPCHostPort    string
	HatchetToken           string
	HomedesktopTailscaleIP string
	HomedesktopHost        string
	DriveDir               string
	AgyOAuthToken          string
	ForgejoToken           string
	ForgejoUser            string
	MeliousAPIKey          string
	ExaAPIKey              string
	GitHubAppID            string
	GitHubInstallationID   string
	GitHubPrivateKeyPEM    string
	MaxConcurrentRuns      int
}

// BootstrapCloudWorker stages secrets out-of-band via Provider.WriteFile and
// runs an idempotent bash script that ensures host dependencies (including axe)
// are available, starts ephemeral mem-state Tailscale, updates /etc/hosts, and
// launches hatchery-macos in cloud tier mode.
func BootstrapCloudWorker(ctx context.Context, provider MacHostProvider, session HostSession, cfg BootstrapConfig) error {
	if provider == nil {
		return errors.New("mac host provider is required")
	}
	if err := validateBootstrapConfig(session, cfg); err != nil {
		return err
	}

	secrets := collectBootstrapSecrets(cfg)
	envFile := buildBootstrapEnvFile(session, cfg)
	if err := provider.WriteFile(ctx, session.ID, BootstrapFile{
		Path:       cloudBootstrapEnvPath,
		Content:    []byte(envFile),
		Executable: false,
	}); err != nil {
		return fmt.Errorf("stage cloud bootstrap env: %s", microvm.RedactString(err.Error(), secrets))
	}

	if pem := strings.TrimSpace(cfg.GitHubPrivateKeyPEM); pem != "" {
		if err := provider.WriteFile(ctx, session.ID, BootstrapFile{
			Path:       cloudGitHubAppKeyPath,
			Content:    []byte(pem + "\n"),
			Executable: false,
		}); err != nil {
			return fmt.Errorf("stage cloud github app key: %s", microvm.RedactString(err.Error(), secrets))
		}
	}

	script := buildBootstrapScript(session, cfg)
	res, err := provider.Exec(ctx, session.ID, ExecSpec{
		Argv:           []string{"/bin/bash", "-lc", script},
		TimeoutSeconds: bootstrapExecTimeoutSeconds,
	})
	if err != nil {
		return fmt.Errorf("bootstrap cloud worker on session %s: %s", session.ID, microvm.RedactString(err.Error(), secrets))
	}
	if res.ExitCode != 0 {
		detail := microvm.RedactString(strings.TrimSpace(cmp.Or(res.Stderr, res.Error, res.Stdout)), secrets)
		return fmt.Errorf("bootstrap cloud worker on session %s exited with status %d: %s", session.ID, res.ExitCode, detail)
	}
	return nil
}

func validateBootstrapConfig(session HostSession, cfg BootstrapConfig) error {
	if strings.TrimSpace(session.ID) == "" {
		return errors.New("bootstrap session ID is required")
	}
	if strings.TrimSpace(cfg.TailscaleAuthKey) == "" {
		return errors.New("tailscale auth key is required for cloud mac bootstrap")
	}
	if strings.TrimSpace(cfg.HatchetServerURL) == "" {
		return errors.New("hatchet server URL is required for cloud mac bootstrap")
	}
	if strings.TrimSpace(cfg.HatchetGRPCHostPort) == "" {
		return errors.New("hatchet gRPC host:port is required for cloud mac bootstrap")
	}
	if strings.TrimSpace(cfg.HatchetToken) == "" {
		return errors.New("hatchet client token is required for cloud mac bootstrap")
	}
	return nil
}

func buildBootstrapEnvFile(session HostSession, cfg BootstrapConfig) string {
	workerID := cloudWorkerID(session)
	lines := []string{
		"TS_AUTHKEY=" + shellSingleQuote(strings.TrimSpace(cfg.TailscaleAuthKey)),
		"HATCHET_CLIENT_SERVER_URL=" + shellSingleQuote(strings.TrimSpace(cfg.HatchetServerURL)),
		"HATCHET_CLIENT_HOST_PORT=" + shellSingleQuote(strings.TrimSpace(cfg.HatchetGRPCHostPort)),
		"HATCHET_CLIENT_TLS_STRATEGY='tls'",
		"HATCHET_CLIENT_TOKEN=" + shellSingleQuote(strings.TrimSpace(cfg.HatchetToken)),
		"HATCHERY_IOS_WORKER_TIER='cloud'",
		"HATCHERY_IOS_WORKER_ID=" + shellSingleQuote(workerID),
		"HATCHERY_SEED_HEADLESS_AGY_KEYCHAIN='1'",
	}
	if cfg.MaxConcurrentRuns > 0 {
		lines = append(lines, "HATCHERY_IOS_MAX_CONCURRENT_RUNS="+shellSingleQuote(strconv.Itoa(cfg.MaxConcurrentRuns)))
	}
	if v := strings.TrimSpace(cfg.AgyOAuthToken); v != "" {
		lines = append(lines, "HATCHERY_AGY_OAUTH_TOKEN="+shellSingleQuote(v))
	}
	if v := strings.TrimSpace(cfg.ForgejoToken); v != "" {
		lines = append(lines, "HATCHERY_FORGEJO_TOKEN="+shellSingleQuote(v))
	}
	if v := strings.TrimSpace(cfg.ForgejoUser); v != "" {
		lines = append(lines, "HATCHERY_FORGEJO_USER="+shellSingleQuote(v))
	}
	if v := strings.TrimSpace(cfg.MeliousAPIKey); v != "" {
		lines = append(lines, "HATCHERY_MELIOUS_API_KEY="+shellSingleQuote(v))
	}
	if v := strings.TrimSpace(cfg.ExaAPIKey); v != "" {
		lines = append(lines, "HATCHERY_EXA_API_KEY="+shellSingleQuote(v))
	}
	if v := strings.TrimSpace(cfg.GitHubAppID); v != "" {
		lines = append(lines, "HATCHERY_GITHUB_APP_ID="+shellSingleQuote(v))
	}
	if v := strings.TrimSpace(cfg.GitHubInstallationID); v != "" {
		lines = append(lines, "HATCHERY_GITHUB_INSTALLATION_ID="+shellSingleQuote(v))
	}
	if strings.TrimSpace(cfg.GitHubPrivateKeyPEM) != "" {
		lines = append(lines, "HATCHERY_GITHUB_APP_PRIVATE_KEY_FILE="+shellSingleQuote(cloudGitHubAppKeyPath))
	}
	return strings.Join(lines, "\n") + "\n"
}

func buildBootstrapScript(session HostSession, cfg BootstrapConfig) string {
	driveDir := cmp.Or(strings.TrimSpace(cfg.DriveDir), DefaultDriveDir)
	tsIP := cmp.Or(strings.TrimSpace(cfg.HomedesktopTailscaleIP), DefaultHomedesktopTailscaleIP)
	tsHost := cmp.Or(strings.TrimSpace(cfg.HomedesktopHost), DefaultHomedesktopHost)
	shortID := shortSessionID(session.ID)

	driveExpr := driveDir
	if !strings.HasPrefix(driveExpr, "$HOME") && !strings.HasPrefix(driveExpr, "${HOME}") {
		driveExpr = shellSingleQuote(driveExpr)
	} else {
		driveExpr = `"` + strings.ReplaceAll(driveExpr, `"`, `\"`) + `"`
	}

	lines := []string{
		"set -euo pipefail",
		fmt.Sprintf("trap 'rm -f %s' EXIT", cloudBootstrapEnvPath),
		fmt.Sprintf("chmod 600 %s", cloudBootstrapEnvPath),
		"set -a",
		fmt.Sprintf(". %s", cloudBootstrapEnvPath),
		"set +a",
		fmt.Sprintf("rm -f %s", cloudBootstrapEnvPath),
		fmt.Sprintf("if [ -f %s ]; then chmod 600 %s; fi", cloudGitHubAppKeyPath, cloudGitHubAppKeyPath),
		"DRIVE_DIR=" + driveExpr,
		`export HATCHERY_IOS_DATA_DIR="${DRIVE_DIR}/hatchery-ios"`,
		`export PATH="${DRIVE_DIR}/bin:$HOME/.local/bin:$HOME/.opencode/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"`,
		`if [ -x "$DRIVE_DIR/bin/ensure-host-deps.sh" ]; then`,
		`  "$DRIVE_DIR/bin/ensure-host-deps.sh"`,
		`fi`,
	}
	lines = append(lines, axeBootstrapLines()...)
	lines = append(lines,
		`if ! pgrep -f 'tailscaled.*--socket=/tmp/tailscaled.sock' >/dev/null 2>&1; then`,
		`  sudo nohup "$DRIVE_DIR/bin/tailscaled" --state=mem: --socket=/tmp/tailscaled.sock >/tmp/tailscaled.log 2>&1 </dev/null &`,
		`  for _ in $(seq 1 30); do`,
		`    if [ -S /tmp/tailscaled.sock ]; then break; fi`,
		`    sleep 0.5`,
		`  done`,
		`fi`,
		fmt.Sprintf(`sudo "$DRIVE_DIR/bin/tailscale" --socket=/tmp/tailscaled.sock up --authkey="$TS_AUTHKEY" --hostname=%s --accept-routes=false`,
			shellSingleQuote("nomac-ios-"+shortID)),
		`unset TS_AUTHKEY`,
		fmt.Sprintf(`HOMEDESKTOP_TS_IP=%s`, shellSingleQuote(tsIP)),
		fmt.Sprintf(`HOMEDESKTOP_TS_HOST=%s`, shellSingleQuote(tsHost)),
		`if ! grep -qF "$HOMEDESKTOP_TS_IP $HOMEDESKTOP_TS_HOST" /etc/hosts; then`,
		`  printf '%s %s\n' "$HOMEDESKTOP_TS_IP" "$HOMEDESKTOP_TS_HOST" | sudo tee -a /etc/hosts >/dev/null`,
		`fi`,
		`ln -sf "$DRIVE_DIR/bin/hatchery-macos" "$DRIVE_DIR/bin/hatchery-sim"`,
		`if ! pgrep -f hatchery-macos >/dev/null 2>&1; then`,
		`  nohup "$DRIVE_DIR/bin/hatchery-macos" >/tmp/hatchery-macos.log 2>&1 </dev/null &`,
		`  sleep 1`,
		`fi`,
		`pgrep -f hatchery-macos >/dev/null 2>&1`,
	)
	return strings.Join(lines, "\n")
}

func axeBootstrapLines() []string {
	return []string{
		`if ! command -v axe >/dev/null 2>&1; then`,
		`  if command -v brew >/dev/null 2>&1; then`,
		`    (`,
		`      unset TS_AUTHKEY HATCHET_CLIENT_TOKEN HATCHERY_AGY_OAUTH_TOKEN HATCHERY_FORGEJO_TOKEN HATCHERY_MELIOUS_API_KEY HATCHERY_EXA_API_KEY HATCHERY_GITHUB_APP_PRIVATE_KEY_FILE`,
		`      if [ -d "$DRIVE_DIR/brew-cache" ]; then`,
		`        export HOMEBREW_CACHE="$DRIVE_DIR/brew-cache"`,
		`      fi`,
		`      HOMEBREW_NO_AUTO_UPDATE=1 HOMEBREW_NO_INSTALL_CLEANUP=1 brew install cameroncooke/axe/axe`,
		`    )`,
		`  fi`,
		`fi`,
		`if ! command -v axe >/dev/null 2>&1; then`,
		`  echo "axe binary not found on PATH after bootstrap" >&2`,
		`  exit 1`,
		`fi`,
	}
}

func cloudWorkerID(session HostSession) string {
	provider := cmp.Or(strings.TrimSpace(session.Provider), "nomac")
	return fmt.Sprintf("cloud-%s-%s", provider, strings.TrimSpace(session.ID))
}

func shortSessionID(id string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(id)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			if b.Len() == 8 {
				break
			}
		}
	}
	if b.Len() == 0 {
		return "worker"
	}
	return b.String()
}

func shellSingleQuote(v string) string {
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}

func collectBootstrapSecrets(cfg BootstrapConfig) []string {
	m := map[string]string{
		"TS_AUTHKEY":              cfg.TailscaleAuthKey,
		"HATCHET_CLIENT_TOKEN":    cfg.HatchetToken,
		"HATCHERY_AGY_OAUTH":      cfg.AgyOAuthToken,
		"HATCHERY_FORGEJO_TOKEN":  cfg.ForgejoToken,
		"HATCHERY_MELIOUS_KEY":    cfg.MeliousAPIKey,
		"HATCHERY_EXA_KEY":        cfg.ExaAPIKey,
		"HATCHERY_GITHUB_APP_PEM": cfg.GitHubPrivateKeyPEM,
	}
	return microvm.RedactValues(m)
}
