//go:build darwin

package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"hatchery/internal/executil"
	"hatchery/internal/forge"
	"hatchery/internal/microvm"
)

const (
	forgejoBotKeychainService = "hatchery-forgejo"
	forgejoBotKeychainAccount = "hatchery-bot"
	forgejoFallbackService    = "forgejo"
	githubAppKeychainService  = "hatchery-github-app"
	githubBotKeychainService  = "hatchery-github"
	githubBotKeychainAccount  = "x-access-token"
	githubFallbackService     = "github"
	meliousKeychainService    = "hatchery-melious"
)

// readKeychainSecret is overridable in unit tests.
var readKeychainSecret = func(service, account string) (string, error) {
	args := []string{"find-generic-password", "-s", service, "-w"}
	if strings.TrimSpace(account) != "" {
		args = []string{"find-generic-password", "-s", service, "-a", account, "-w"}
	}
	out, err := exec.Command("/usr/bin/security", args...).Output() //nolint:gosec // fixed /usr/bin/security binary reading configured keychain item
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func validateStepInput(input microvm.StepInput) error {
	if strings.TrimSpace(input.Command) == "" {
		return errors.New("command is required")
	}
	seen := make(map[string]struct{}, len(input.Credentials))
	for _, cred := range input.Credentials {
		if !microvm.ValidCredential(cred) {
			return fmt.Errorf("unknown credential %q", cred)
		}
		if _, dup := seen[cred]; dup {
			return fmt.Errorf("duplicate credential %q", cred)
		}
		seen[cred] = struct{}{}
	}
	return nil
}

func prepareJobEnv(input microvm.StepInput, cacheDir, runtimeDir string) ([]string, []string, error) {
	env := ensureLocalBinPath(os.Environ())
	env = setEnvVar(env, "HATCHERY_CACHE_DIR", cacheDir)
	env = setEnvVar(env, "TMPDIR", runtimeDir)
	env = setEnvVar(env, "OPENSPEC_TELEMETRY", "0")
	env = setEnvVar(env, "OPENSPEC_NO_COMPLETIONS", "1")
	env = setEnvVar(env, "OPENSPEC_NO_UPDATE_CHECK", "1")
	env = setEnvVar(env, "NO_COLOR", "1")

	if model := strings.TrimSpace(input.Model); model != "" {
		env = setEnvVar(env, "HATCHERY_MODEL", model)
		env = setEnvVar(env, "AGY_MODEL", model)
	}
	if devDir := strings.TrimSpace(input.DeveloperDir); devDir != "" {
		resolved, err := validateDeveloperDir(devDir)
		if err != nil {
			return nil, nil, err
		}
		env = setEnvVar(env, "DEVELOPER_DIR", resolved)
	}

	secrets := make(map[string]string)
	for _, cred := range input.Credentials {
		var err error
		env, err = applyMacCredential(env, secrets, cred, runtimeDir)
		if err != nil {
			return nil, nil, err
		}
	}

	return env, microvm.RedactValues(secrets), nil
}

func applyMacCredential(env []string, secrets map[string]string, cred, runtimeDir string) ([]string, error) {
	switch cred {
	case microvm.CredentialAgy:
		// macOS agy authenticates directly via the user's macOS Keychain.
		return env, nil
	case microvm.CredentialMelious:
		key, err := loadMeliousCredential()
		if err != nil {
			return nil, err
		}
		cfgPath, err := writeMacOpenCodeConfig(runtimeDir)
		if err != nil {
			return nil, err
		}
		secrets["MELIOUS_API_KEY"] = key
		env = setEnvVar(env, "MELIOUS_API_KEY", key)
		return setEnvVar(env, "OPENCODE_CONFIG", cfgPath), nil
	case microvm.CredentialForgejo:
		user, token, err := loadForgejoCredential()
		if err != nil {
			return nil, err
		}
		askPass, err := executil.WriteGitAskPass(runtimeDir)
		if err != nil {
			return nil, err
		}
		secrets["FORGEJO_TOKEN"] = token
		env = setEnvVar(env, "FORGEJO_USER", user)
		env = setEnvVar(env, "FORGEJO_TOKEN", token)
		env = setEnvVar(env, "GIT_USER", user)
		env = setEnvVar(env, "GIT_TOKEN", token)
		env = setEnvVar(env, "GIT_ASKPASS", askPass)
		return setEnvVar(env, "GIT_TERMINAL_PROMPT", "0"), nil
	case microvm.CredentialGitHub:
		user, token, err := loadGitHubCredential()
		if err != nil {
			return nil, err
		}
		askPass, err := executil.WriteGitAskPass(runtimeDir)
		if err != nil {
			return nil, err
		}
		secrets["GIT_TOKEN"] = token
		env = setEnvVar(env, "GIT_USER", user)
		env = setEnvVar(env, "GIT_TOKEN", token)
		env = setEnvVar(env, "GIT_ASKPASS", askPass)
		return setEnvVar(env, "GIT_TERMINAL_PROMPT", "0"), nil
	default:
		return env, nil
	}
}

func loadForgejoCredential() (string, string, error) {
	if token := strings.TrimSpace(os.Getenv("HATCHERY_FORGEJO_TOKEN")); token != "" {
		user := strings.TrimSpace(os.Getenv("HATCHERY_FORGEJO_USER"))
		if user == "" {
			user = forgejoBotKeychainAccount
		}
		return user, token, nil
	}
	if token, err := readKeychainSecret(forgejoBotKeychainService, forgejoBotKeychainAccount); err == nil && token != "" {
		return forgejoBotKeychainAccount, token, nil
	}
	user := strings.TrimSpace(os.Getenv("USER"))
	if token, err := readKeychainSecret(forgejoFallbackService, user); err == nil && token != "" {
		if user == "" {
			user = forgejoBotKeychainAccount
		}
		return user, token, nil
	}
	return "", "", fmt.Errorf("forgejo credential not found in macOS Keychain (tried service=%s account=%s and service=%s)",
		forgejoBotKeychainService, forgejoBotKeychainAccount, forgejoFallbackService)
}

func loadMeliousCredential() (string, error) {
	if key := strings.TrimSpace(os.Getenv("HATCHERY_MELIOUS_API_KEY")); key != "" {
		return key, nil
	}
	if user := strings.TrimSpace(os.Getenv("USER")); user != "" {
		if key, err := readKeychainSecret(meliousKeychainService, user); err == nil && key != "" {
			return key, nil
		}
	}
	if key, err := readKeychainSecret(meliousKeychainService, ""); err == nil && key != "" {
		return key, nil
	}
	return "", fmt.Errorf("melious credential not found in macOS Keychain (tried service=%s)", meliousKeychainService)
}

func writeMacOpenCodeConfig(runtimeDir string) (string, error) {
	data, err := microvm.OpenCodeMeliousConfigJSON()
	if err != nil {
		return "", fmt.Errorf("marshal opencode config: %w", err)
	}
	cfgPath := filepath.Join(runtimeDir, "opencode.json")
	if err := os.WriteFile(cfgPath, data, 0600); err != nil {
		return "", fmt.Errorf("write opencode config: %w", err)
	}
	return cfgPath, nil
}

func loadGitHubCredential() (string, string, error) {
	if token, ok, err := mintGitHubAppToken(); err != nil {
		return "", "", err
	} else if ok {
		return githubBotKeychainAccount, token, nil
	}
	if token := strings.TrimSpace(os.Getenv("HATCHERY_GITHUB_TOKEN")); token != "" {
		user := strings.TrimSpace(os.Getenv("HATCHERY_GITHUB_USER"))
		if user == "" {
			user = githubBotKeychainAccount
		}
		return user, token, nil
	}
	if token, err := readKeychainSecret(githubBotKeychainService, githubBotKeychainAccount); err == nil && token != "" {
		return githubBotKeychainAccount, token, nil
	}
	user := strings.TrimSpace(os.Getenv("USER"))
	if token, err := readKeychainSecret(githubFallbackService, user); err == nil && token != "" {
		return githubBotKeychainAccount, token, nil
	}
	return "", "", fmt.Errorf("github credential not found (configure GitHub App HATCHERY_GITHUB_APP_ID/HATCHERY_GITHUB_INSTALLATION_ID + Keychain %s, or Keychain %s)",
		githubAppKeychainService, githubBotKeychainService)
}

func mintGitHubAppToken() (string, bool, error) {
	appID := strings.TrimSpace(os.Getenv("HATCHERY_GITHUB_APP_ID"))
	instID := strings.TrimSpace(os.Getenv("HATCHERY_GITHUB_INSTALLATION_ID"))
	if appID == "" && instID == "" {
		return "", false, nil
	}
	var pemBytes []byte
	if keyFile := strings.TrimSpace(os.Getenv("HATCHERY_GITHUB_APP_PRIVATE_KEY_FILE")); keyFile != "" {
		data, err := os.ReadFile(filepath.Clean(keyFile)) //nolint:gosec // operator-configured GitHub App private key path
		if err != nil {
			return "", true, fmt.Errorf("read HATCHERY_GITHUB_APP_PRIVATE_KEY_FILE: %w", err)
		}
		pemBytes = data
	} else {
		raw, err := readKeychainSecret(githubAppKeychainService, appID)
		if err != nil || raw == "" {
			return "", true, fmt.Errorf("github app private key not found in macOS Keychain (service=%s account=%s)", githubAppKeychainService, appID)
		}
		pemBytes = decodeKeychainPEM(raw)
	}
	ts, err := forge.NewGitHubAppTokenSource(forge.GitHubAppConfig{
		AppID:          appID,
		InstallationID: instID,
		PrivateKeyPEM:  pemBytes,
		BaseURL:        strings.TrimSpace(os.Getenv("HATCHERY_GITHUB_API_URL")),
	})
	if err != nil {
		return "", true, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	token, err := ts.Token(ctx)
	if err != nil {
		return "", true, fmt.Errorf("mint github app installation token: %w", err)
	}
	return token, true, nil
}

// decodeKeychainPEM decodes hex-encoded PEM strings returned by macOS `security -w`
// for multi-line values.
func decodeKeychainPEM(raw string) []byte {
	trimmed := strings.TrimSpace(raw)
	if !strings.Contains(trimmed, "-----BEGIN") && len(trimmed)%2 == 0 {
		if decoded, err := hex.DecodeString(trimmed); err == nil && strings.Contains(string(decoded), "-----BEGIN") {
			return decoded
		}
	}
	return []byte(trimmed)
}

func validateDeveloperDir(dir string) (string, error) {
	clean := filepath.Clean(dir)
	if !filepath.IsAbs(clean) {
		return "", errors.New("developer_dir must be an absolute path")
	}
	if !strings.HasPrefix(clean, "/Applications/") && !strings.HasPrefix(clean, "/Library/Developer/") {
		return "", fmt.Errorf("developer_dir must be under /Applications or /Library/Developer: %s", clean)
	}
	info, err := os.Stat(clean)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("developer_dir does not exist or is not a directory: %s", clean)
	}
	return clean, nil
}

func ensureLocalBinPath(env []string) []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return env
	}
	required := []string{
		filepath.Join(home, ".local", "bin"),
		filepath.Join(home, ".opencode", "bin"),
	}
	sep := string(os.PathListSeparator)
	for i, kv := range env {
		if val, ok := strings.CutPrefix(kv, "PATH="); ok {
			missing := missingPathEntries(val, required)
			if len(missing) == 0 {
				return env
			}
			env[i] = "PATH=" + strings.Join(missing, sep) + sep + val
			return env
		}
	}
	return append(env, "PATH="+strings.Join(required, sep)+":/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin")
}

func missingPathEntries(pathVal string, required []string) []string {
	present := make(map[string]struct{})
	for entry := range strings.SplitSeq(pathVal, string(os.PathListSeparator)) {
		present[entry] = struct{}{}
	}
	var missing []string
	for _, dir := range required {
		if _, ok := present[dir]; !ok {
			missing = append(missing, dir)
		}
	}
	return missing
}

func setEnvVar(env []string, key, value string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

func shutdownBootedSimulators() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, "/usr/bin/xcrun", "simctl", "shutdown", "all").Run()
}
