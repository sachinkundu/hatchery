//go:build linux

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"hatchery/internal/executil"
	"hatchery/internal/microvm"
)

const (
	runtimeMount             = "/run"
	runtimeDir               = "/run/hatchery"
	defaultSkillsStore       = "/usr/share/hatchery/openspec-skills"
	defaultMobbinPluginStore = "/usr/share/hatchery/mobbin-plugin"
	mobbinMCPServerURL       = "https://api.mobbin.com/mcp"
	mobbinOAuthBaseKey       = "mcp-oauth:mobbin:" + mobbinMCPServerURL
)

var allowedSecretKeys = []string{
	"AGY_OAUTH_TOKEN",
	"GEMINI_API_KEY",
	"MELIOUS_API_KEY",
	"EXA_API_KEY",
	"MOBBIN_OAUTH_TOKEN",
	"FORGEJO_TOKEN",
	"FORGEJO_USER",
	"GIT_TOKEN",
	"GIT_USER",
	"GIT_AUTHOR_NAME",
	"GIT_AUTHOR_EMAIL",
	"GIT_COMMITTER_NAME",
	"GIT_COMMITTER_EMAIL",
}

type mobbinMCPConfig struct {
	MCPServers map[string]mobbinMCPServer `json:"mcpServers"`
}

type mobbinMCPServer struct {
	URL       string            `json:"url,omitempty"`
	ServerURL string            `json:"serverUrl,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
}

var lookPathCodeGraph = func() string {
	if p, err := exec.LookPath("codegraph"); err == nil {
		return p
	}
	if _, err := os.Stat("/usr/bin/codegraph"); err == nil {
		return "/usr/bin/codegraph"
	}
	return ""
}

type guestMobbinToken struct {
	isOAuthBundle bool
	accessToken   string
	accountKey    string
}

func mountRuntimeTmpfs() error {
	return mountRuntimeTmpfsWith(syscall.Mount, os.Mkdir, os.Lchown)
}

func mountDevPts() error {
	return mountDevPtsWith(syscall.Mount, os.Mkdir, os.Lstat, os.Symlink)
}

func mountDevPtsWith(
	mountFn func(source, target, fstype string, flags uintptr, data string) error,
	mkdirFn func(name string, perm os.FileMode) error,
	lstatFn func(name string) (os.FileInfo, error),
	symlinkFn func(oldname, newname string) error,
) error {
	if err := mkdirFn("/dev/pts", 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create /dev/pts: %w", err)
	}
	if err := mountFn("devpts", "/dev/pts", "devpts", syscall.MS_NOSUID|syscall.MS_NOEXEC, "newinstance,ptmxmode=0666,mode=0620"); err != nil {
		return fmt.Errorf("mount devpts: %w", err)
	}
	if _, err := lstatFn("/dev/ptmx"); errors.Is(err, os.ErrNotExist) {
		if err := symlinkFn("pts/ptmx", "/dev/ptmx"); err != nil {
			return fmt.Errorf("symlink /dev/ptmx: %w", err)
		}
	}
	return nil
}

func mountRuntimeTmpfsWith(
	mountFn func(source, target, fstype string, flags uintptr, data string) error,
	mkdirFn func(name string, perm os.FileMode) error,
	chownFn func(name string, uid, gid int) error,
) error {
	if err := mountFn("tmpfs", runtimeMount, "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=0755,size=128m"); err != nil {
		return fmt.Errorf("mount runtime tmpfs: %w", err)
	}
	if err := mkdirFn(runtimeDir, 0700); err != nil {
		return fmt.Errorf("create runtime dir: %w", err)
	}
	if err := chownFn(runtimeDir, guestUser, guestUser); err != nil {
		return fmt.Errorf("chown runtime dir: %w", err)
	}
	return nil
}

// prepareRuntimeEnv builds ephemeral per-step environment variables (model
// selection and injected secrets) and writes any helper scripts (such as
// git-askpass) into baseDir on tmpfs so secrets never touch /work.
func prepareRuntimeEnv(baseDir string, input microvm.GuestInput) ([]string, error) {
	env := []string{"CODEGRAPH_TELEMETRY=0", "DO_NOT_TRACK=1"}
	if input.Model != "" {
		env = append(env, "HATCHERY_MODEL="+input.Model, "AGY_MODEL="+input.Model)
	}
	for _, key := range allowedSecretKeys {
		if value := input.Secrets[key]; value != "" {
			env = append(env, key+"="+value)
		}
	}
	agentEnv, err := prepareAgentHomeEnv(baseDir, input.Secrets, input.EnableCodeGraph)
	if err != nil {
		return nil, err
	}
	env = append(env, agentEnv...)
	if input.Secrets["FORGEJO_TOKEN"] != "" || input.Secrets["GIT_TOKEN"] != "" {
		askPass, err := executil.WriteGitAskPass(baseDir)
		if err != nil {
			return nil, err
		}
		if err := chownGuest(askPass); err != nil {
			return nil, fmt.Errorf("chown git-askpass helper: %w", err)
		}
		env = append(env, "GIT_ASKPASS="+askPass, "GIT_TERMINAL_PROMPT=0")
	}
	return env, nil
}

func prepareAgentHomeEnv(baseDir string, secrets map[string]string, enableCodeGraph bool) ([]string, error) {
	agyToken := secrets["AGY_OAUTH_TOKEN"]
	meliousKey := secrets["MELIOUS_API_KEY"]
	mobbinToken := secrets["MOBBIN_OAUTH_TOKEN"]
	if agyToken == "" && meliousKey == "" && mobbinToken == "" {
		return nil, nil
	}
	homeDir, err := ensureGuestHome(baseDir)
	if err != nil {
		return nil, err
	}
	cgBin := ""
	if enableCodeGraph {
		cgBin = lookPathCodeGraph()
	}
	var env []string
	if agyToken != "" {
		if err := writeAgyOAuthToken(homeDir, agyToken); err != nil {
			return nil, err
		}
	}
	if meliousKey != "" {
		cfgPath, err := writeOpenCodeConfig(homeDir, cgBin)
		if err != nil {
			return nil, err
		}
		env = append(env, "OPENCODE_CONFIG="+cfgPath)
	}
	if err := seedOpenSpecSkills(homeDir, defaultSkillsStore); err != nil {
		return nil, err
	}
	if mobbinToken != "" {
		if err := seedMobbinPluginAndAuth(homeDir, defaultMobbinPluginStore, mobbinToken, cgBin); err != nil {
			return nil, err
		}
	} else if cgBin != "" {
		if err := writeGlobalMCPConfig(homeDir, map[string]mobbinMCPServer{
			"codegraph": codeGraphMCPServer(cgBin),
		}); err != nil {
			return nil, err
		}
	}
	return append(env, "HOME="+homeDir), nil
}

func ensureGuestHome(baseDir string) (string, error) {
	homeDir := filepath.Join(baseDir, "home")
	if err := os.MkdirAll(homeDir, 0700); err != nil {
		return "", fmt.Errorf("create guest home dir: %w", err)
	}
	if err := chownGuest(homeDir); err != nil {
		return "", fmt.Errorf("chown guest home dir: %w", err)
	}
	return homeDir, nil
}

func writeAgyOAuthToken(homeDir, token string) error {
	cliDir := filepath.Join(homeDir, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(cliDir, 0700); err != nil {
		return fmt.Errorf("create agy config dir: %w", err)
	}
	tokenPath := filepath.Join(cliDir, "antigravity-oauth-token")
	if err := os.WriteFile(tokenPath, []byte(token), 0600); err != nil {
		return fmt.Errorf("write agy oauth token: %w", err)
	}
	for _, p := range []string{homeDir, filepath.Join(homeDir, ".gemini"), cliDir, tokenPath} {
		if err := chownGuest(p); err != nil {
			return fmt.Errorf("chown agy path: %w", err)
		}
	}
	return nil
}

func writeOpenCodeConfig(homeDir, codeGraphBin string) (string, error) {
	cfgDir := filepath.Join(homeDir, ".config", "opencode")
	if err := os.MkdirAll(cfgDir, 0700); err != nil {
		return "", fmt.Errorf("create opencode config dir: %w", err)
	}
	data, err := microvm.OpenCodeMeliousConfigJSONWithOptions(microvm.OpenCodeConfigOptions{
		EnableCodeGraph:  codeGraphBin != "",
		CodeGraphCommand: codeGraphBin,
	})
	if err != nil {
		return "", fmt.Errorf("marshal opencode config: %w", err)
	}
	cfgPath := filepath.Join(cfgDir, "opencode.json")
	if err := os.WriteFile(cfgPath, data, 0600); err != nil {
		return "", fmt.Errorf("write opencode config: %w", err)
	}
	for _, p := range []string{homeDir, filepath.Join(homeDir, ".config"), cfgDir, cfgPath} {
		if err := chownGuest(p); err != nil {
			return "", fmt.Errorf("chown opencode path: %w", err)
		}
	}
	return cfgPath, nil
}

func codeGraphMCPServer(codeGraphBin string) mobbinMCPServer {
	return mobbinMCPServer{
		Command: codeGraphBin,
		Args:    []string{"serve", "--mcp", "--no-telemetry"},
	}
}

func writeGlobalMCPConfig(homeDir string, servers map[string]mobbinMCPServer) error {
	cfgBytes, err := json.MarshalIndent(mobbinMCPConfig{MCPServers: servers}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal global mcp_config.json: %w", err)
	}
	cfgBytes = append(cfgBytes, '\n')
	globalCfgDir := filepath.Join(homeDir, ".gemini", "config")
	if err := os.MkdirAll(globalCfgDir, 0700); err != nil {
		return fmt.Errorf("create global gemini config dir: %w", err)
	}
	for _, dir := range []string{filepath.Join(homeDir, ".gemini"), globalCfgDir} {
		if err := chownGuest(dir); err != nil {
			return fmt.Errorf("chown global gemini config dir %s: %w", dir, err)
		}
	}
	mcpConfigPath := filepath.Join(globalCfgDir, "mcp_config.json")
	if err := os.WriteFile(mcpConfigPath, cfgBytes, 0600); err != nil {
		return fmt.Errorf("write global mcp_config.json %s: %w", mcpConfigPath, err)
	}
	if err := chownGuest(mcpConfigPath); err != nil {
		return fmt.Errorf("chown global mcp_config.json %s: %w", mcpConfigPath, err)
	}
	return nil
}

// seedMobbinPluginAndAuth stages the pinned Mobbin plugin metadata, skill
// symlinks, Streamable HTTP MCP config, and OAuth credential state strictly
// under the ephemeral tmpfs homeDir without touching /work.
func seedMobbinPluginAndAuth(homeDir, pluginStore, mobbinToken, codeGraphBin string) error {
	pluginDir, err := stageMobbinPlugin(homeDir, pluginStore)
	if err != nil {
		return err
	}
	if err := symlinkMobbinSkills(homeDir, pluginStore, pluginDir); err != nil {
		return err
	}
	return writeMobbinAuthConfig(homeDir, pluginDir, mobbinToken, codeGraphBin)
}

func stageMobbinPlugin(homeDir, pluginStore string) (string, error) {
	pluginDir := filepath.Join(homeDir, ".gemini", "config", "plugins", "mobbin")
	if err := os.MkdirAll(pluginDir, 0700); err != nil {
		return "", fmt.Errorf("create mobbin plugin dir: %w", err)
	}
	manifest := []byte("{\"name\":\"mobbin\"}\n")
	if pluginStore != "" {
		data, err := os.ReadFile(filepath.Join(pluginStore, "plugin.json")) //nolint:gosec // pluginStore is fixed in production and test-supplied in unit tests
		switch {
		case err == nil && len(strings.TrimSpace(string(data))) > 0:
			manifest = data
		case err != nil && !errors.Is(err, os.ErrNotExist):
			return "", fmt.Errorf("read mobbin plugin.json: %w", err)
		}
	}
	manifestPath := filepath.Join(pluginDir, "plugin.json")
	if err := os.WriteFile(manifestPath, manifest, 0600); err != nil { //nolint:gosec // manifestPath is fixed under ephemeral tmpfs homeDir
		return "", fmt.Errorf("write mobbin plugin.json: %w", err)
	}
	for _, p := range []string{
		filepath.Join(homeDir, ".gemini"),
		filepath.Join(homeDir, ".gemini", "config"),
		filepath.Join(homeDir, ".gemini", "config", "plugins"),
		pluginDir,
		manifestPath,
	} {
		if err := chownGuest(p); err != nil {
			return "", fmt.Errorf("chown mobbin plugin path %s: %w", p, err)
		}
	}
	return pluginDir, nil
}

func symlinkMobbinSkills(homeDir, pluginStore, pluginDir string) error {
	if pluginStore == "" {
		return nil
	}
	skillsSrc := filepath.Join(pluginStore, "skills")
	entries, err := os.ReadDir(skillsSrc)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read mobbin skills store: %w", err)
	}
	pluginSkillsDst := filepath.Join(pluginDir, "skills")
	if err := os.Symlink(skillsSrc, pluginSkillsDst); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("symlink mobbin plugin skills: %w", err)
	}
	_ = chownGuest(pluginSkillsDst)

	targets := []string{
		filepath.Join(homeDir, ".agents", "skills"),
		filepath.Join(homeDir, ".config", "opencode", "skills"),
	}
	for _, dstRoot := range targets {
		if err := symlinkSkillEntries(skillsSrc, dstRoot, entries); err != nil {
			return err
		}
	}
	for _, dir := range []string{
		filepath.Join(homeDir, ".agents"),
		filepath.Join(homeDir, ".agents", "skills"),
		filepath.Join(homeDir, ".config"),
		filepath.Join(homeDir, ".config", "opencode"),
		filepath.Join(homeDir, ".config", "opencode", "skills"),
	} {
		if err := chownGuest(dir); err != nil {
			return fmt.Errorf("chown mobbin skills dir %s: %w", dir, err)
		}
	}
	return nil
}

func symlinkSkillEntries(skillsSrc, dstRoot string, entries []os.DirEntry) error {
	if err := os.MkdirAll(dstRoot, 0755); err != nil { //nolint:gosec // guest user skill discovery directory
		return fmt.Errorf("create mobbin skills dir %s: %w", dstRoot, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		src := filepath.Join(skillsSrc, entry.Name())
		dst := filepath.Join(dstRoot, entry.Name())
		if err := os.Symlink(src, dst); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("symlink mobbin skill %s: %w", entry.Name(), err)
		}
		_ = chownGuest(dst)
	}
	return nil
}

func writeMobbinAuthConfig(homeDir, pluginDir, mobbinToken, codeGraphBin string) error {
	trimmed := strings.TrimSpace(mobbinToken)
	parsed := parseGuestMobbinToken(trimmed)

	server := mobbinMCPServer{
		URL:       mobbinMCPServerURL,
		ServerURL: mobbinMCPServerURL,
	}
	if parsed.accessToken != "" {
		server.Headers = map[string]string{
			"Authorization": "Bearer " + parsed.accessToken,
		}
	}
	globalServers := map[string]mobbinMCPServer{"mobbin": server}
	if codeGraphBin != "" {
		globalServers["codegraph"] = codeGraphMCPServer(codeGraphBin)
	}
	if err := writeGlobalMCPConfig(homeDir, globalServers); err != nil {
		return err
	}

	pluginBytes, err := json.MarshalIndent(mobbinMCPConfig{
		MCPServers: map[string]mobbinMCPServer{"mobbin": server},
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal mobbin mcp_config.json: %w", err)
	}
	pluginBytes = append(pluginBytes, '\n')
	pluginMCPPath := filepath.Join(pluginDir, "mcp_config.json")
	if err := os.WriteFile(pluginMCPPath, pluginBytes, 0600); err != nil {
		return fmt.Errorf("write mobbin mcp_config.json %s: %w", pluginMCPPath, err)
	}
	if err := chownGuest(pluginMCPPath); err != nil {
		return fmt.Errorf("chown mobbin mcp_config.json %s: %w", pluginMCPPath, err)
	}

	if parsed.isOAuthBundle {
		return writeAntigravityPluginSecrets(homeDir, trimmed, parsed.accountKey)
	}
	return nil
}

func parseGuestMobbinToken(trimmed string) guestMobbinToken {
	if !strings.HasPrefix(trimmed, "{") {
		return guestMobbinToken{accessToken: trimmed}
	}
	var doc struct {
		ClientID    string `json:"client_id"`
		AccountKey  string `json:"account_key"`
		AccessToken string `json:"access_token"`
		Token       struct {
			AccessToken string `json:"access_token"`
		} `json:"token"`
	}
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
		return guestMobbinToken{accessToken: trimmed}
	}
	clientID := strings.TrimSpace(doc.ClientID)
	nestedAccess := strings.TrimSpace(doc.Token.AccessToken)
	topAccess := strings.TrimSpace(doc.AccessToken)
	if clientID != "" && nestedAccess != "" {
		return guestMobbinToken{
			isOAuthBundle: true,
			accessToken:   nestedAccess,
			accountKey:    strings.TrimSpace(doc.AccountKey),
		}
	}
	if topAccess != "" {
		return guestMobbinToken{accessToken: topAccess}
	}
	if nestedAccess != "" {
		return guestMobbinToken{accessToken: nestedAccess}
	}
	return guestMobbinToken{accessToken: trimmed}
}

func writeAntigravityPluginSecrets(homeDir, serializedOAuth, accountKey string) error {
	cfgDir := filepath.Join(homeDir, ".config", "antigravity")
	if err := os.MkdirAll(cfgDir, 0700); err != nil {
		return fmt.Errorf("create antigravity config dir: %w", err)
	}
	secretStore := map[string]string{
		mobbinOAuthBaseKey: serializedOAuth,
	}
	if accountKey != "" {
		secretStore[accountKey] = serializedOAuth
	}
	data, err := json.MarshalIndent(secretStore, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal antigravity plugin-secrets.json: %w", err)
	}
	data = append(data, '\n')
	secretsPath := filepath.Join(cfgDir, "plugin-secrets.json")
	if err := os.WriteFile(secretsPath, data, 0600); err != nil {
		return fmt.Errorf("write antigravity plugin-secrets.json: %w", err)
	}

	paths := []string{homeDir, filepath.Join(homeDir, ".config"), cfgDir, secretsPath}
	if scope, _, ok := strings.Cut(accountKey, "/mcp-oauth:"); ok && scope != "" {
		scopePath := filepath.Join(cfgDir, "credential-user-scope")
		if err := os.WriteFile(scopePath, []byte(scope), 0600); err != nil {
			return fmt.Errorf("write antigravity credential-user-scope: %w", err)
		}
		paths = append(paths, scopePath)
	}
	for _, p := range paths {
		if err := chownGuest(p); err != nil {
			return fmt.Errorf("chown antigravity path %s: %w", p, err)
		}
	}
	return nil
}

// seedOpenSpecSkills symlinks pre-baked OpenSpec skills from skillsStore into
// the ephemeral guest HOME directory (.agents/skills, .gemini/config/skills,
// and .config/opencode/skills) so agy and opencode discover them without
// modifying the cloned target repository.
func seedOpenSpecSkills(homeDir, skillsStore string) error {
	entries, err := os.ReadDir(skillsStore)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read openspec skills store: %w", err)
	}
	targets := []string{
		filepath.Join(homeDir, ".agents", "skills"),
		filepath.Join(homeDir, ".gemini", "config", "skills"),
		filepath.Join(homeDir, ".config", "opencode", "skills"),
	}
	for _, dstRoot := range targets {
		if err := os.MkdirAll(dstRoot, 0755); err != nil { //nolint:gosec // guest user skill discovery directory
			return fmt.Errorf("create skills dir %s: %w", dstRoot, err)
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			src := filepath.Join(skillsStore, entry.Name())
			dst := filepath.Join(dstRoot, entry.Name())
			if err := os.Symlink(src, dst); err != nil && !errors.Is(err, os.ErrExist) {
				return fmt.Errorf("symlink skill %s: %w", entry.Name(), err)
			}
			_ = chownGuest(dst)
		}
	}
	for _, dir := range []string{
		filepath.Join(homeDir, ".agents"),
		filepath.Join(homeDir, ".agents", "skills"),
		filepath.Join(homeDir, ".gemini"),
		filepath.Join(homeDir, ".gemini", "config"),
		filepath.Join(homeDir, ".gemini", "config", "skills"),
		filepath.Join(homeDir, ".config"),
		filepath.Join(homeDir, ".config", "opencode"),
		filepath.Join(homeDir, ".config", "opencode", "skills"),
	} {
		if err := chownGuest(dir); err != nil {
			return fmt.Errorf("chown skills dir %s: %w", dir, err)
		}
	}
	return nil
}

func chownGuest(path string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	return os.Lchown(path, guestUser, guestUser)
}

func redactValuesForGuest(secrets map[string]string) []string {
	if len(secrets) == 0 {
		return nil
	}
	sensitive := make(map[string]string, 7)
	for _, key := range []string{
		"AGY_OAUTH_TOKEN",
		"GEMINI_API_KEY",
		"MELIOUS_API_KEY",
		"EXA_API_KEY",
		"MOBBIN_OAUTH_TOKEN",
		"FORGEJO_TOKEN",
		"GIT_TOKEN",
	} {
		if v := secrets[key]; v != "" {
			sensitive[key] = v
		}
	}
	return microvm.RedactValues(sensitive)
}
