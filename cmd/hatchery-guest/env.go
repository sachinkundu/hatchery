package main

import (
	"errors"
	"os"
	"strings"

	"hatchery/internal/gitctrl"
	"hatchery/internal/microvm"
)

const (
	defaultImageEnvPath = "/etc/hatchery/image.env"
	defaultGuestPath    = "/usr/local/go/bin:/usr/local/bin:/go/bin:/usr/bin:/bin"
	workDir             = "/work/workspace"
	toolDir             = "/work/.hatchery"
	scratchDir          = microvm.GuestScratchDir
	guestGitBin         = "/init"
	busyboxPath         = "/bin/busybox"
)

func guestWorkDirs() []string {
	return []string{workDir, toolDir, scratchDir}
}

func ensureGuestDirs(
	dirs []string,
	uid, gid int,
	mkdirFn func(string, os.FileMode) error,
	lchownFn func(string, int, int) error,
) error {
	for _, dir := range dirs {
		if err := mkdirFn(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if err := lchownFn(dir, uid, gid); err != nil {
			return err
		}
	}
	return nil
}

type envEntry struct {
	key   string
	value string
}

var reservedGuestEnvKeys = map[string]struct{}{
	"HOME":                {},
	"TMPDIR":              {},
	microvm.EnvScratchDir: {},
	gitctrl.EnvGitBin:     {},
	gitctrl.EnvAgentTurn:  {},
	"SSL_CERT_FILE":       {},
	"GIT_EXEC_PATH":       {},
	"GIT_SSL_CAINFO":      {},
	"GIT_CONFIG_NOSYSTEM": {},
	"GOCACHE":             {},
	"GOPATH":              {},
	"GOMODCACHE":          {},
	"XDG_CACHE_HOME":      {},
}

var defaultOverridableGuestEnv = []envEntry{
	{key: "GOENV", value: "off"},
	{key: "GOTOOLCHAIN", value: "local"},
	{key: "GOMAXPROCS", value: "2"},
	{key: "OPENSPEC_TELEMETRY", value: "0"},
	{key: "OPENSPEC_NO_COMPLETIONS", value: "1"},
	{key: "OPENSPEC_NO_UPDATE_CHECK", value: "1"},
	{key: "NO_COLOR", value: "1"},
}

func guestEnv() []string {
	return buildGuestEnv(defaultImageEnvPath, guestFileExists)
}

func guestFileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0
}

func buildGuestEnv(imageEnvPath string, fileExists func(string) bool) []string {
	if fileExists == nil {
		fileExists = func(string) bool { return false }
	}
	imageEntries, imageValues := parseImageEnvFile(imageEnvPath)

	env := []string{
		"PATH=" + mergeGuestPath(defaultGuestPath, imageValues["PATH"]),
		"HOME=" + toolDir,
		"TMPDIR=" + toolDir,
		microvm.EnvScratchDir + "=" + scratchDir,
		gitctrl.EnvGitBin + "=" + guestGitBin,
		"GOCACHE=" + toolDir + "/cache",
		"GOPATH=" + toolDir + "/go",
		"GOMODCACHE=" + toolDir + "/go/pkg/mod",
		"XDG_CACHE_HOME=" + toolDir + "/xdg-cache",
		"SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt",
		"GIT_EXEC_PATH=/usr/lib/git-core",
		"GIT_SSL_CAINFO=/etc/ssl/certs/ca-certificates.crt",
		"GIT_CONFIG_NOSYSTEM=1",
	}

	goBin, _ := resolveCommand(fileExists, "", "/usr/local/go/bin/go", "/go/bin/go")
	if _, hasGoRoot := imageValues["GOROOT"]; !hasGoRoot && goBin == "/go/bin/go" {
		env = append(env, "GOROOT=/go")
	}
	if _, hasCGO := imageValues["CGO_ENABLED"]; !hasCGO && !fileExists("/usr/bin/gcc") && !fileExists("/usr/bin/cc") {
		env = append(env, "CGO_ENABLED=0")
	}

	for _, entry := range defaultOverridableGuestEnv {
		if _, overridden := imageValues[entry.key]; !overridden {
			env = append(env, entry.key+"="+entry.value)
		}
	}

	for _, entry := range imageEntries {
		if entry.key == "PATH" {
			continue
		}
		if _, reserved := reservedGuestEnvKeys[entry.key]; reserved {
			continue
		}
		env = append(env, entry.key+"="+entry.value)
	}

	return env
}

func resolveCommand(fileExists func(string) bool, busyboxCmd string, fallbacks ...string) (string, []string) {
	if fileExists == nil {
		fileExists = func(string) bool { return false }
	}
	if busyboxCmd != "" && fileExists(busyboxPath) {
		return busyboxPath, []string{busyboxCmd}
	}
	for _, candidate := range fallbacks {
		if candidate != "" && fileExists(candidate) {
			return candidate, nil
		}
	}
	if len(fallbacks) > 0 {
		return fallbacks[0], nil
	}
	if busyboxCmd != "" {
		return busyboxPath, []string{busyboxCmd}
	}
	return "", nil
}

func mergeGuestPath(basePath, imagePath string) string {
	seen := make(map[string]struct{})
	var parts []string
	addEntries := func(raw string) {
		for entry := range strings.SplitSeq(raw, ":") {
			if entry == "" {
				continue
			}
			if _, ok := seen[entry]; ok {
				continue
			}
			seen[entry] = struct{}{}
			parts = append(parts, entry)
		}
	}
	addEntries(basePath)
	addEntries(imagePath)
	return strings.Join(parts, ":")
}

func parseImageEnvFile(path string) ([]envEntry, map[string]string) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // reads rootfs image.env baked into the read-only guest image
	if err != nil {
		return nil, nil
	}
	return parseImageEnv(string(data))
}

func parseImageEnv(content string) ([]envEntry, map[string]string) {
	var entries []envEntry
	index := make(map[string]int)
	values := make(map[string]string)

	for rawLine := range strings.SplitSeq(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if !isValidEnvKey(key) {
			continue
		}
		val = unquoteEnvValue(strings.TrimSpace(val))
		if pos, exists := index[key]; exists {
			entries[pos].value = val
		} else {
			index[key] = len(entries)
			entries = append(entries, envEntry{key: key, value: val})
		}
		values[key] = val
	}
	return entries, values
}

func unquoteEnvValue(val string) string {
	if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
		return val[1 : len(val)-1]
	}
	return val
}

func isValidEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i := range len(key) {
		c := key[i]
		isAlpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}
