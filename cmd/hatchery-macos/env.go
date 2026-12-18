//go:build darwin

package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"hatchery/internal/executil"
	"hatchery/internal/forge"
	"hatchery/internal/gitctrl"
	"hatchery/internal/microvm"
	"hatchery/internal/simpool"
)

const (
	agyKeychainService                = "gemini"
	agyKeychainAccount                = "antigravity"
	forgejoBotKeychainService         = "hatchery-forgejo"
	forgejoBotKeychainAccount         = "hatchery-bot"
	forgejoFallbackService            = "forgejo"
	githubAppKeychainService          = "hatchery-github-app"
	githubBotKeychainService          = "hatchery-github"
	githubBotKeychainAccount          = "x-access-token"
	githubFallbackService             = "github"
	meliousKeychainService            = "hatchery-melious"
	exaKeychainService                = "hatchery-exa"
	mobbinKeychainService             = "hatchery-mobbin"
	antigravityPluginsKeychainService = "antigravity.plugins"
	mobbinMCPAccountSuffix            = "mcp-oauth:mobbin:https://api.mobbin.com/mcp"
)

// resolveMacGitBin resolves the path to the current hatchery-macos binary for
// HATCHERY_GIT_BIN and is overridable in unit tests.
var resolveMacGitBin = os.Executable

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

// upsertKeychainSecret writes or updates a macOS Keychain generic password item
// and is overridable in unit tests.
var upsertKeychainSecret = func(service, account, secret string) error {
	cmd := exec.Command("/usr/bin/security", "add-generic-password", "-s", service, "-a", account, "-w", secret, "-A", "-U") //nolint:gosec // fixed /usr/bin/security binary updating configured keychain item
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := microvm.RedactString(strings.TrimSpace(string(out)), []string{secret})
		return fmt.Errorf("upsert keychain secret (service=%s account=%s): %w (%s)", service, account, err, msg)
	}
	return nil
}

// findKeychainAccounts lists generic password account names for a macOS
// Keychain service (metadata only, without -d) and is overridable in tests.
var findKeychainAccounts = func(service string) ([]string, error) {
	out, err := exec.Command("/usr/bin/security", "dump-keychain").Output()
	if err != nil {
		return nil, err
	}
	return parseKeychainAccounts(string(out), service), nil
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
	return microvm.ValidateStreamBundles(input.StreamBundles)
}

func prepareJobEnv(input microvm.StepInput, cacheDir, runtimeDir, scratchDir string) ([]string, []string, error) {
	env := ensureLocalBinPath(os.Environ())
	env = unsetEnvVar(env, gitctrl.EnvAgentTurn)
	env = setEnvVar(env, "HATCHERY_CACHE_DIR", cacheDir)
	env = setEnvVar(env, "TMPDIR", runtimeDir)
	if trimmedScratch := strings.TrimSpace(scratchDir); trimmedScratch != "" {
		env = setEnvVar(env, microvm.EnvScratchDir, trimmedScratch)
	}
	gitBin, err := resolveMacGitBin()
	if err != nil {
		return nil, nil, fmt.Errorf("resolve macOS git controller binary: %w", err)
	}
	if trimmedBin := strings.TrimSpace(gitBin); trimmedBin != "" {
		env = setEnvVar(env, gitctrl.EnvGitBin, trimmedBin)
	}
	env = setEnvVar(env, "OPENSPEC_TELEMETRY", "0")
	env = setEnvVar(env, "OPENSPEC_NO_COMPLETIONS", "1")
	env = setEnvVar(env, "OPENSPEC_NO_UPDATE_CHECK", "1")
	env = setEnvVar(env, "CODEGRAPH_TELEMETRY", "0")
	env = setEnvVar(env, "DO_NOT_TRACK", "1")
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
		env, err = applyMacCredential(env, secrets, cred, runtimeDir, input.EnableCodeGraph)
		if err != nil {
			return nil, nil, err
		}
	}

	return env, microvm.RedactValues(secrets), nil
}

// applySlotEnv injects per-slot DerivedData and optional explicit Simulator UDID
// environment variables so concurrent local jobs do not collide. When explicit
// UDIDs are not configured, Simulator locking and UDID selection are handled
// dynamically per command by `hatchery-sim` against the shared host pool.
func applySlotEnv(env []string, cacheDir string, slot int) ([]string, error) {
	if slot < 0 {
		slot = 0
	}
	slotStr := strconv.Itoa(slot)
	env = setEnvVar(env, "HATCHERY_IOS_SLOT", slotStr)

	if strings.TrimSpace(cacheDir) != "" {
		derivedDataDir := filepath.Join(cacheDir, "slot-"+slotStr, "DerivedData")
		if err := os.MkdirAll(derivedDataDir, 0750); err != nil {
			return nil, fmt.Errorf("create per-slot DerivedData dir: %w", err)
		}
		env = setEnvVar(env, "HATCHERY_IOS_DERIVED_DATA_DIR", derivedDataDir)
	}

	if udid := resolveSlotSimUDID(slot); udid != "" {
		env = setEnvVar(env, "HATCHERY_IOS_SIM_UDID", udid)
		env = setEnvVar(env, "HATCHERY_IOS_SIM_LOCK", simpool.SlotLockPath("", slot))
	}
	return env, nil
}

func resolveSlotSimUDID(slot int) string {
	if slot < 0 {
		return ""
	}
	if perSlot := strings.TrimSpace(os.Getenv(fmt.Sprintf("HATCHERY_IOS_SIM_UDID_%d", slot))); perSlot != "" {
		return perSlot
	}
	rawList := strings.TrimSpace(os.Getenv("HATCHERY_IOS_SIM_UDIDS"))
	if rawList == "" {
		return ""
	}
	parts := strings.Split(rawList, ",")
	if slot >= len(parts) {
		return ""
	}
	return strings.TrimSpace(parts[slot])
}

func applyMacCredential(env []string, secrets map[string]string, cred, runtimeDir string, enableCodeGraph bool) ([]string, error) {
	switch cred {
	case microvm.CredentialAgy:
		return applyHeadlessAgyCredential(env, secrets, runtimeDir)
	case microvm.CredentialMelious:
		key, err := loadMeliousCredential()
		if err != nil {
			return nil, err
		}
		cgBin := ""
		if enableCodeGraph {
			cgBin = resolveMacCodeGraphBin(env)
		}
		cfgPath, err := writeMacOpenCodeConfig(runtimeDir, cgBin)
		if err != nil {
			return nil, err
		}
		secrets["MELIOUS_API_KEY"] = key
		env = setEnvVar(env, "MELIOUS_API_KEY", key)
		if exaKey := loadOptionalExaCredential(); exaKey != "" {
			secrets["EXA_API_KEY"] = exaKey
			env = setEnvVar(env, "EXA_API_KEY", exaKey)
		}
		return setEnvVar(env, "OPENCODE_CONFIG", cfgPath), nil
	case microvm.CredentialMobbin:
		return applyMobbinCredential(env, secrets)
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

func applyMobbinCredential(env []string, secrets map[string]string) ([]string, error) {
	raw, decoded, err := loadMobbinCredential()
	if err != nil {
		if strings.EqualFold(strings.TrimSpace(os.Getenv("HATCHERY_IOS_WORKER_TIER")), workerTierCloud) {
			// Cloud failover workers do not share hatchery-runner's single-use rotating
			// Mobbin refresh token; pr-feedback uses materialized $HATCHERY_SCRATCH_DIR/design/approved/.
			return env, nil
		}
		return nil, err
	}
	secrets["MOBBIN_OAUTH_TOKEN"] = decoded
	if raw != "" && raw != decoded {
		secrets["MOBBIN_OAUTH_TOKEN_RAW"] = raw
	}
	return env, nil
}

func applyHeadlessAgyCredential(env []string, secrets map[string]string, runtimeDir string) ([]string, error) {
	raw, err := loadHeadlessAgyOAuthToken()
	if err != nil {
		return nil, err
	}
	if raw == "" {
		// Normal local MacBook LaunchAgent: authenticate via existing macOS Keychain with zero writes.
		return env, nil
	}
	decodedJSON, err := decodeHeadlessAgyToken(raw)
	if err != nil {
		return nil, err
	}
	secrets["AGY_OAUTH_TOKEN"] = decodedJSON
	if raw != decodedJSON {
		secrets["AGY_OAUTH_TOKEN_RAW"] = raw
	}

	runtimeTokenPath := filepath.Join(runtimeDir, "antigravity-oauth-token")
	if err := os.WriteFile(runtimeTokenPath, []byte(decodedJSON), 0600); err != nil {
		return nil, fmt.Errorf("write ephemeral agy oauth token: %w", err)
	}

	if shouldSeedHeadlessAgyKeychain() {
		if err := seedHeadlessAgyAuth(decodedJSON); err != nil {
			return nil, err
		}
	}
	return setEnvVar(env, "AGY_OAUTH_TOKEN", decodedJSON), nil
}

func loadHeadlessAgyOAuthToken() (string, error) {
	if raw := strings.TrimSpace(os.Getenv("HATCHERY_AGY_OAUTH_TOKEN")); raw != "" {
		return raw, nil
	}
	if tokenFile := strings.TrimSpace(os.Getenv("HATCHERY_AGY_OAUTH_TOKEN_FILE")); tokenFile != "" {
		data, err := os.ReadFile(filepath.Clean(tokenFile)) //nolint:gosec // operator-configured agy oauth token file path
		if err != nil {
			return "", fmt.Errorf("read HATCHERY_AGY_OAUTH_TOKEN_FILE: %w", err)
		}
		return strings.TrimSpace(string(data)), nil
	}
	return "", nil
}

func decodeHeadlessAgyToken(raw string) (string, error) {
	val := strings.TrimSpace(raw)
	if b64, ok := strings.CutPrefix(val, "go-keyring-base64:"); ok {
		decoded, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(b64)
			if err != nil {
				return "", fmt.Errorf("decode headless agy oauth token: %w", err)
			}
		}
		val = strings.TrimSpace(string(decoded))
	}
	if val == "" {
		return "", errors.New("empty headless agy oauth token")
	}
	return val, nil
}

func shouldSeedHeadlessAgyKeychain() bool {
	if strings.TrimSpace(os.Getenv("HATCHERY_SEED_HEADLESS_AGY_KEYCHAIN")) == "1" {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(os.Getenv("HATCHERY_IOS_WORKER_TIER")), workerTierCloud)
}

func seedHeadlessAgyAuth(decodedJSON string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home dir for headless agy token: %w", err)
	}
	cliDir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(cliDir, 0700); err != nil {
		return fmt.Errorf("create agy cli dir: %w", err)
	}
	if err := os.WriteFile(filepath.Join(cliDir, "antigravity-oauth-token"), []byte(decodedJSON), 0600); err != nil {
		return fmt.Errorf("write headless agy cli token: %w", err)
	}
	if existing, err := readKeychainSecret(agyKeychainService, agyKeychainAccount); err != nil || strings.TrimSpace(existing) == "" {
		encoded := "go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(decodedJSON))
		if err := upsertKeychainSecret(agyKeychainService, agyKeychainAccount, encoded); err != nil {
			return err
		}
	}
	return nil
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

func loadOptionalExaCredential() string {
	if key := strings.TrimSpace(os.Getenv("HATCHERY_EXA_API_KEY")); key != "" {
		return key
	}
	if user := strings.TrimSpace(os.Getenv("USER")); user != "" {
		if key, err := readKeychainSecret(exaKeychainService, user); err == nil && key != "" {
			return key
		}
	}
	if key, err := readKeychainSecret(exaKeychainService, ""); err == nil && key != "" {
		return key
	}
	return ""
}

func loadMobbinCredential() (string, string, error) {
	if raw := strings.TrimSpace(os.Getenv("HATCHERY_MOBBIN_OAUTH_TOKEN")); raw != "" {
		decoded, err := decodeMobbinKeychainValue(raw)
		if err != nil {
			return "", "", fmt.Errorf("decode HATCHERY_MOBBIN_OAUTH_TOKEN: %w", err)
		}
		return raw, decoded, nil
	}
	if raw, ok := readHatcheryMobbinKeychain(); ok {
		decoded, err := decodeMobbinKeychainValue(raw)
		if err != nil {
			return "", "", fmt.Errorf("decode mobbin credential from Keychain service=%s: %w", mobbinKeychainService, err)
		}
		return raw, decoded, nil
	}
	if raw, ok := readAntigravityMobbinKeychain(); ok {
		decoded, err := decodeMobbinKeychainValue(raw)
		if err != nil {
			return "", "", fmt.Errorf("decode mobbin credential from Keychain service=%s: %w", antigravityPluginsKeychainService, err)
		}
		return raw, decoded, nil
	}
	return "", "", fmt.Errorf(
		"mobbin credential not found (set HATCHERY_MOBBIN_OAUTH_TOKEN, store Keychain service=%s, or sign in to the Mobbin plugin in Antigravity for Keychain service=%s account=*/%s)",
		mobbinKeychainService, antigravityPluginsKeychainService, mobbinMCPAccountSuffix,
	)
}

func readHatcheryMobbinKeychain() (string, bool) {
	if user := strings.TrimSpace(os.Getenv("USER")); user != "" {
		if raw, err := readKeychainSecret(mobbinKeychainService, user); err == nil && raw != "" {
			return raw, true
		}
	}
	if raw, err := readKeychainSecret(mobbinKeychainService, ""); err == nil && raw != "" {
		return raw, true
	}
	return "", false
}

func readAntigravityMobbinKeychain() (string, bool) {
	if accounts, err := findKeychainAccounts(antigravityPluginsKeychainService); err == nil {
		for _, acct := range accounts {
			if !isMobbinMCPAccount(acct) {
				continue
			}
			if raw, readErr := readKeychainSecret(antigravityPluginsKeychainService, acct); readErr == nil && raw != "" {
				return raw, true
			}
		}
	}
	if raw, err := readKeychainSecret(antigravityPluginsKeychainService, mobbinMCPAccountSuffix); err == nil && raw != "" {
		return raw, true
	}
	return "", false
}

func isMobbinMCPAccount(account string) bool {
	return account == mobbinMCPAccountSuffix || strings.HasSuffix(account, "/"+mobbinMCPAccountSuffix)
}

func decodeMobbinKeychainValue(raw string) (string, error) {
	val := strings.TrimSpace(raw)
	if val == "" {
		return "", errors.New("empty credential value")
	}
	if !strings.HasPrefix(val, "{") && !strings.HasPrefix(val, "go-keyring-base64:") && len(val)%2 == 0 {
		if decoded, err := hex.DecodeString(val); err == nil && utf8.Valid(decoded) {
			candidate := strings.TrimSpace(string(decoded))
			if strings.HasPrefix(candidate, "{") || strings.HasPrefix(candidate, "go-keyring-base64:") {
				val = candidate
			}
		}
	}
	if b64, ok := strings.CutPrefix(val, "go-keyring-base64:"); ok {
		decoded, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(b64)
			if err != nil {
				return "", fmt.Errorf("base64 decode: %w", err)
			}
		}
		val = strings.TrimSpace(string(decoded))
	}
	if val == "" {
		return "", errors.New("empty decoded credential value")
	}
	return val, nil
}

func parseKeychainAccounts(dump, service string) []string {
	var accounts []string
	var itemClass, svce, acct string
	flush := func() {
		if itemClass == "genp" && svce == service && acct != "" && !slices.Contains(accounts, acct) {
			accounts = append(accounts, acct)
		}
		itemClass, svce, acct = "", "", ""
	}
	for line := range strings.SplitSeq(dump, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "keychain:"):
			flush()
		case strings.HasPrefix(trimmed, "class:"):
			if itemClass != "" {
				flush()
			}
			itemClass = parseKeychainQuoted(strings.TrimSpace(strings.TrimPrefix(trimmed, "class:")))
		case strings.HasPrefix(trimmed, `"svce"<blob>=`):
			svce = parseKeychainAttrValue(strings.TrimPrefix(trimmed, `"svce"<blob>=`))
		case strings.HasPrefix(trimmed, `"acct"<blob>=`):
			acct = parseKeychainAttrValue(strings.TrimPrefix(trimmed, `"acct"<blob>=`))
		}
	}
	flush()
	return accounts
}

func parseKeychainAttrValue(raw string) string {
	val := strings.TrimSpace(raw)
	if strings.HasPrefix(val, `"`) {
		return parseKeychainQuoted(val)
	}
	if hexPart, rest, ok := strings.Cut(val, " "); ok && strings.HasPrefix(hexPart, "0x") {
		if quoted := strings.TrimSpace(rest); strings.HasPrefix(quoted, `"`) {
			return parseKeychainQuoted(quoted)
		}
		if decoded, err := hex.DecodeString(strings.TrimPrefix(hexPart, "0x")); err == nil && utf8.Valid(decoded) {
			return string(decoded)
		}
	}
	if hexDigits, ok := strings.CutPrefix(val, "0x"); ok {
		if decoded, err := hex.DecodeString(hexDigits); err == nil && utf8.Valid(decoded) {
			return string(decoded)
		}
	}
	return ""
}

func parseKeychainQuoted(raw string) string {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		return raw[1 : len(raw)-1]
	}
	return ""
}

func resolveMacCodeGraphBin(env []string) string {
	pathVal := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			pathVal = v
			break
		}
	}
	for dir := range strings.SplitSeq(pathVal, string(os.PathListSeparator)) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, "codegraph")
		if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode().Perm()&0111 != 0 {
			return cand
		}
	}
	if p, err := exec.LookPath("codegraph"); err == nil {
		return p
	}
	return ""
}

func writeMacOpenCodeConfig(runtimeDir, codeGraphBin string) (string, error) {
	data, err := microvm.OpenCodeMeliousConfigJSONWithOptions(microvm.OpenCodeConfigOptions{
		EnableCodeGraph:  codeGraphBin != "",
		CodeGraphCommand: codeGraphBin,
	})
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
		filepath.Join(home, "drive", "bin"),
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

func unsetEnvVar(env []string, key string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return out
}

func shutdownBootedSimulators() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cfg, err := simpool.ResolveConfigFromEnv()
	if err != nil {
		return
	}
	_ = simpool.ShutdownUnlockedPoolSimulators(ctx, cfg, simpool.ExecSimctl{})
}
