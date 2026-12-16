package main

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"hatchery/internal/gitctrl"
	"hatchery/internal/microvm"
)

func envSliceToMap(t *testing.T, env []string) map[string]string {
	t.Helper()
	out := make(map[string]string, len(env))
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", entry)
		}
		if prev, dup := out[k]; dup {
			t.Fatalf("duplicate env key %q (previous=%q, next=%q)", k, prev, v)
		}
		out[k] = v
	}
	return out
}

func fileSet(paths ...string) func(string) bool {
	present := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		present[p] = struct{}{}
	}
	return func(path string) bool {
		_, ok := present[path]
		return ok
	}
}

func TestBuildGuestEnvMinimalBusyBoxFallback(t *testing.T) {
	missingEnv := filepath.Join(t.TempDir(), "does-not-exist.env")
	env := buildGuestEnv(missingEnv, fileSet("/bin/busybox", "/go/bin/go"))
	got := envSliceToMap(t, env)

	want := map[string]string{
		"PATH":                     defaultGuestPath,
		"GOROOT":                   "/go",
		"CGO_ENABLED":              "0",
		"HOME":                     "/work/.hatchery",
		"TMPDIR":                   "/work/.hatchery",
		"HATCHERY_SCRATCH_DIR":     "/work/scratch",
		"HATCHERY_GIT_BIN":         "/init",
		"GOCACHE":                  "/work/.hatchery/cache",
		"GOPATH":                   "/work/.hatchery/go",
		"GOMODCACHE":               "/work/.hatchery/go/pkg/mod",
		"XDG_CACHE_HOME":           "/work/.hatchery/xdg-cache",
		"SSL_CERT_FILE":            "/etc/ssl/certs/ca-certificates.crt",
		"GIT_EXEC_PATH":            "/usr/lib/git-core",
		"GIT_SSL_CAINFO":           "/etc/ssl/certs/ca-certificates.crt",
		"GIT_CONFIG_NOSYSTEM":      "1",
		"GOENV":                    "off",
		"GOTOOLCHAIN":              "local",
		"GOMAXPROCS":               "2",
		"OPENSPEC_TELEMETRY":       "0",
		"OPENSPEC_NO_COMPLETIONS":  "1",
		"OPENSPEC_NO_UPDATE_CHECK": "1",
		"NO_COLOR":                 "1",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("minimal guest env mismatch:\ngot:  %v\nwant: %v", got, want)
	}
}

func TestBuildGuestEnvCIDockerfileLayout(t *testing.T) {
	imageEnv := filepath.Join(t.TempDir(), "image.env")
	content := strings.Join([]string{
		"# Exported from deploy/ci.Dockerfile",
		"GOPATH=/go",
		"GOTOOLCHAIN=local",
		"GOLANG_VERSION=1.26.10",
		"SONAR_SCANNER_HOME=/opt/sonar-scanner",
		`PATH="/opt/sonar-scanner/bin:/go/bin:/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"`,
	}, "\n")
	if err := os.WriteFile(imageEnv, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	env := buildGuestEnv(imageEnv, fileSet("/usr/local/go/bin/go", "/usr/bin/gcc"))
	got := envSliceToMap(t, env)

	if _, ok := got["GOROOT"]; ok {
		t.Fatalf("GOROOT should not be set when /go/bin/go is absent, got %q", got["GOROOT"])
	}
	if _, ok := got["CGO_ENABLED"]; ok {
		t.Fatalf("CGO_ENABLED should not be forced when /usr/bin/gcc is present, got %q", got["CGO_ENABLED"])
	}
	if got["GOPATH"] != "/work/.hatchery/go" {
		t.Fatalf("GOPATH = %q, want /work/.hatchery/go (image GOPATH=/go must be blocked)", got["GOPATH"])
	}
	if got["SONAR_SCANNER_HOME"] != "/opt/sonar-scanner" {
		t.Fatalf("SONAR_SCANNER_HOME = %q, want /opt/sonar-scanner", got["SONAR_SCANNER_HOME"])
	}
	if got["GOLANG_VERSION"] != "1.26.10" {
		t.Fatalf("GOLANG_VERSION = %q, want 1.26.10", got["GOLANG_VERSION"])
	}
	if got["GOTOOLCHAIN"] != "local" {
		t.Fatalf("GOTOOLCHAIN = %q, want local", got["GOTOOLCHAIN"])
	}

	wantPath := "/usr/local/go/bin:/usr/local/bin:/go/bin:/usr/bin:/bin:/opt/sonar-scanner/bin:/usr/local/sbin:/usr/sbin:/sbin"
	if got["PATH"] != wantPath {
		t.Fatalf("PATH = %q, want %q", got["PATH"], wantPath)
	}

	// Presence of /usr/bin/cc alone also avoids forcing CGO_ENABLED=0.
	gotCC := envSliceToMap(t, buildGuestEnv(imageEnv, fileSet("/usr/local/go/bin/go", "/usr/bin/cc")))
	if _, ok := gotCC["CGO_ENABLED"]; ok {
		t.Fatalf("CGO_ENABLED should not be forced when /usr/bin/cc is present, got %q", gotCC["CGO_ENABLED"])
	}

	// When both /usr/local/go/bin/go and /go/bin/go exist, /usr/local/go/bin/go wins
	// in PATH and runGoSource, so GOROOT must not be pointed at /go.
	gotBothGo := envSliceToMap(t, buildGuestEnv(imageEnv, fileSet("/usr/local/go/bin/go", "/go/bin/go", "/usr/bin/gcc")))
	if _, ok := gotBothGo["GOROOT"]; ok {
		t.Fatalf("GOROOT should not be set to /go when /usr/local/go/bin/go is also present, got %q", gotBothGo["GOROOT"])
	}
}

func TestBuildGuestEnvExplicitOverridesFromImageEnv(t *testing.T) {
	imageEnv := filepath.Join(t.TempDir(), "image.env")
	content := strings.Join([]string{
		"GOROOT=/opt/custom-go",
		"CGO_ENABLED=1",
		"GOTOOLCHAIN=auto",
	}, "\n")
	if err := os.WriteFile(imageEnv, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	// Even with /go/bin/go present and no gcc/cc, explicit GOROOT and CGO_ENABLED from image.env win.
	got := envSliceToMap(t, buildGuestEnv(imageEnv, fileSet("/go/bin/go")))
	if got["GOROOT"] != "/opt/custom-go" {
		t.Fatalf("GOROOT = %q, want /opt/custom-go", got["GOROOT"])
	}
	if got["CGO_ENABLED"] != "1" {
		t.Fatalf("CGO_ENABLED = %q, want 1", got["CGO_ENABLED"])
	}
	if got["GOTOOLCHAIN"] != "auto" {
		t.Fatalf("GOTOOLCHAIN = %q, want auto", got["GOTOOLCHAIN"])
	}

	// Explicit CGO_ENABLED=0 with gcc present is also respected.
	if err := os.WriteFile(imageEnv, []byte("CGO_ENABLED=0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gotZero := envSliceToMap(t, buildGuestEnv(imageEnv, fileSet("/usr/bin/gcc")))
	if gotZero["CGO_ENABLED"] != "0" {
		t.Fatalf("CGO_ENABLED = %q, want 0", gotZero["CGO_ENABLED"])
	}
}

func TestParseImageEnv(t *testing.T) {
	imageEnv := filepath.Join(t.TempDir(), "image.env")
	content := strings.Join([]string{
		"",
		"   # leading comment",
		"# full-line comment",
		"SIMPLE=value",
		`DOUBLE_QUOTED="hello world"`,
		`SINGLE_QUOTED='foo=bar=baz'`,
		"RAW_EQUALS=a=b=c",
		`MISMATCHED="keep-quotes'`,
		`EMPTY_QUOTED=""`,
		"EMPTY_RAW=",
		"  SPACED_KEY = ' trimmed '  ",
		"INVALID LINE WITHOUT EQUALS",
		"123BAD=ignored",
		"BAD KEY=ignored",
		"DUPLICATE=first",
		"DUPLICATE=second",
		"CRLF_KEY=ok\r",
	}, "\n")
	if err := os.WriteFile(imageEnv, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	entries, values := parseImageEnvFile(imageEnv)
	wantValues := map[string]string{
		"SIMPLE":        "value",
		"DOUBLE_QUOTED": "hello world",
		"SINGLE_QUOTED": "foo=bar=baz",
		"RAW_EQUALS":    "a=b=c",
		"MISMATCHED":    `"keep-quotes'`,
		"EMPTY_QUOTED":  "",
		"EMPTY_RAW":     "",
		"SPACED_KEY":    " trimmed ",
		"DUPLICATE":     "second",
		"CRLF_KEY":      "ok",
	}
	if !reflect.DeepEqual(values, wantValues) {
		t.Fatalf("parsed values mismatch:\ngot:  %#v\nwant: %#v", values, wantValues)
	}
	if len(entries) != len(wantValues) {
		t.Fatalf("entries len = %d, want %d (duplicate key should update in place)", len(entries), len(wantValues))
	}

	// Missing and empty paths return cleanly as empty.
	if gotEntries, gotMap := parseImageEnvFile(""); len(gotEntries) != 0 || len(gotMap) != 0 {
		t.Fatalf("empty path = (%v, %v), want empty", gotEntries, gotMap)
	}
	if gotEntries, gotMap := parseImageEnvFile(filepath.Join(t.TempDir(), "missing.env")); len(gotEntries) != 0 || len(gotMap) != 0 {
		t.Fatalf("missing path = (%v, %v), want empty", gotEntries, gotMap)
	}
}

func TestBuildGuestEnvBlocksReservedOverrides(t *testing.T) {
	imageEnv := filepath.Join(t.TempDir(), "image.env")
	content := strings.Join([]string{
		"HOME=/root",
		"TMPDIR=/tmp",
		"HATCHERY_SCRATCH_DIR=/evil/scratch",
		"SSL_CERT_FILE=/evil/ca.pem",
		"GIT_EXEC_PATH=/evil/git-core",
		"GIT_SSL_CAINFO=/evil/git-ca.pem",
		"GIT_CONFIG_NOSYSTEM=0",
		"GOCACHE=/root/.cache/go-build",
		"GOPATH=/go",
		"GOMODCACHE=/go/pkg/mod",
		"XDG_CACHE_HOME=/root/.cache",
		"ALLOWED_CUSTOM=preserved",
		"PATH=:/opt/custom::/usr/bin:",
	}, "\n")
	if err := os.WriteFile(imageEnv, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	got := envSliceToMap(t, buildGuestEnv(imageEnv, nil))
	wantReserved := map[string]string{
		"HOME":                 "/work/.hatchery",
		"TMPDIR":               "/work/.hatchery",
		"HATCHERY_SCRATCH_DIR": "/work/scratch",
		"SSL_CERT_FILE":        "/etc/ssl/certs/ca-certificates.crt",
		"GIT_EXEC_PATH":        "/usr/lib/git-core",
		"GIT_SSL_CAINFO":       "/etc/ssl/certs/ca-certificates.crt",
		"GIT_CONFIG_NOSYSTEM":  "1",
		"GOCACHE":              "/work/.hatchery/cache",
		"GOPATH":               "/work/.hatchery/go",
		"GOMODCACHE":           "/work/.hatchery/go/pkg/mod",
		"XDG_CACHE_HOME":       "/work/.hatchery/xdg-cache",
		"ALLOWED_CUSTOM":       "preserved",
		"PATH":                 defaultGuestPath + ":/opt/custom",
	}
	for k, wantVal := range wantReserved {
		if got[k] != wantVal {
			t.Errorf("%s = %q, want %q", k, got[k], wantVal)
		}
	}
}

func TestResolveCommand(t *testing.T) {
	tests := []struct {
		name       string
		present    func(string) bool
		busyboxCmd string
		fallbacks  []string
		wantBin    string
		wantPrefix []string
	}{
		{
			name:       "tar prefers busybox when present",
			present:    fileSet("/bin/busybox", "/bin/tar"),
			busyboxCmd: "tar",
			fallbacks:  []string{"/bin/tar", "/usr/bin/tar"},
			wantBin:    "/bin/busybox",
			wantPrefix: []string{"tar"},
		},
		{
			name:       "tar falls back to /bin/tar",
			present:    fileSet("/bin/tar", "/usr/bin/tar"),
			busyboxCmd: "tar",
			fallbacks:  []string{"/bin/tar", "/usr/bin/tar"},
			wantBin:    "/bin/tar",
		},
		{
			name:       "tar falls back to /usr/bin/tar",
			present:    fileSet("/usr/bin/tar"),
			busyboxCmd: "tar",
			fallbacks:  []string{"/bin/tar", "/usr/bin/tar"},
			wantBin:    "/usr/bin/tar",
		},
		{
			name:       "ip prefers busybox when present",
			present:    fileSet("/bin/busybox", "/sbin/ip"),
			busyboxCmd: "ip",
			fallbacks:  []string{"/sbin/ip", "/usr/sbin/ip", "/bin/ip"},
			wantBin:    "/bin/busybox",
			wantPrefix: []string{"ip"},
		},
		{
			name:       "ip falls back to /usr/sbin/ip",
			present:    fileSet("/usr/sbin/ip", "/bin/ip"),
			busyboxCmd: "ip",
			fallbacks:  []string{"/sbin/ip", "/usr/sbin/ip", "/bin/ip"},
			wantBin:    "/usr/sbin/ip",
		},
		{
			name:       "ip falls back to /bin/ip",
			present:    fileSet("/bin/ip"),
			busyboxCmd: "ip",
			fallbacks:  []string{"/sbin/ip", "/usr/sbin/ip", "/bin/ip"},
			wantBin:    "/bin/ip",
		},
		{
			name:       "go prefers /usr/local/go/bin/go even if busybox exists",
			present:    fileSet("/bin/busybox", "/usr/local/go/bin/go", "/go/bin/go"),
			busyboxCmd: "",
			fallbacks:  []string{"/usr/local/go/bin/go", "/go/bin/go"},
			wantBin:    "/usr/local/go/bin/go",
		},
		{
			name:       "go falls back to /go/bin/go",
			present:    fileSet("/bin/busybox", "/go/bin/go"),
			busyboxCmd: "",
			fallbacks:  []string{"/usr/local/go/bin/go", "/go/bin/go"},
			wantBin:    "/go/bin/go",
		},
		{
			name:       "none exist returns first fallback",
			present:    nil,
			busyboxCmd: "tar",
			fallbacks:  []string{"/bin/tar", "/usr/bin/tar"},
			wantBin:    "/bin/tar",
		},
		{
			name:       "no fallbacks returns busybox",
			present:    fileSet(),
			busyboxCmd: "tar",
			wantBin:    "/bin/busybox",
			wantPrefix: []string{"tar"},
		},
		{
			name:    "empty command and fallbacks",
			present: fileSet(),
			wantBin: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bin, prefix := resolveCommand(tc.present, tc.busyboxCmd, tc.fallbacks...)
			if bin != tc.wantBin || !reflect.DeepEqual(prefix, tc.wantPrefix) {
				t.Fatalf("resolveCommand() = (%q, %v), want (%q, %v)", bin, prefix, tc.wantBin, tc.wantPrefix)
			}
		})
	}
}

func TestGuestFileExistsAndGuestEnv(t *testing.T) {
	dir := t.TempDir()
	execFile := filepath.Join(dir, "tool")
	if err := os.WriteFile(execFile, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	nonExecFile := filepath.Join(dir, "data")
	if err := os.WriteFile(nonExecFile, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	symlinkFile := filepath.Join(dir, "cc")
	if err := os.Symlink(execFile, symlinkFile); err != nil {
		t.Fatal(err)
	}

	if !guestFileExists(execFile) {
		t.Fatalf("guestFileExists(%q) = false, want true", execFile)
	}
	if !guestFileExists(symlinkFile) {
		t.Fatalf("guestFileExists(%q) = false, want true", symlinkFile)
	}
	if guestFileExists(nonExecFile) {
		t.Fatalf("guestFileExists(%q) = true, want false for non-executable file", nonExecFile)
	}
	if guestFileExists(dir) {
		t.Fatalf("guestFileExists(%q) = true, want false for directory", dir)
	}
	if guestFileExists(filepath.Join(dir, "missing")) {
		t.Fatal("guestFileExists(missing) = true, want false")
	}

	env := envSliceToMap(t, guestEnv())
	if env["HOME"] != toolDir {
		t.Fatalf("guestEnv() HOME = %q, want %q", env["HOME"], toolDir)
	}
	if env[microvm.EnvScratchDir] != microvm.GuestScratchDir {
		t.Fatalf("guestEnv() %s = %q, want %q", microvm.EnvScratchDir, env[microvm.EnvScratchDir], microvm.GuestScratchDir)
	}
	if env[gitctrl.EnvGitBin] != guestGitBin {
		t.Fatalf("guestEnv() %s = %q, want %q", gitctrl.EnvGitBin, env[gitctrl.EnvGitBin], guestGitBin)
	}
	if env["SSL_CERT_FILE"] != "/etc/ssl/certs/ca-certificates.crt" {
		t.Fatalf("guestEnv() SSL_CERT_FILE = %q", env["SSL_CERT_FILE"])
	}

	// Verify reserved git controller env keys cannot be overridden by image.env.
	imgEnvFile := filepath.Join(dir, "image.env")
	if err := os.WriteFile(imgEnvFile, []byte(gitctrl.EnvGitBin+"=/tmp/evil\n"+gitctrl.EnvAgentTurn+"=1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	overridden := envSliceToMap(t, buildGuestEnv(imgEnvFile, guestFileExists))
	if overridden[gitctrl.EnvGitBin] != guestGitBin {
		t.Fatalf("buildGuestEnv allowed overriding %s: got %q, want %q", gitctrl.EnvGitBin, overridden[gitctrl.EnvGitBin], guestGitBin)
	}
	if _, leaked := overridden[gitctrl.EnvAgentTurn]; leaked {
		t.Fatalf("buildGuestEnv allowed injecting %s", gitctrl.EnvAgentTurn)
	}
}

func TestGuestWorkDirsAndEnsureGuestDirs(t *testing.T) {
	dirs := guestWorkDirs()
	if !slices.Contains(dirs, microvm.GuestScratchDir) {
		t.Fatalf("guestWorkDirs() = %v, missing %q", dirs, microvm.GuestScratchDir)
	}
	if !slices.Contains(dirs, workDir) || !slices.Contains(dirs, toolDir) {
		t.Fatalf("guestWorkDirs() = %v, missing workspace or tool dir", dirs)
	}

	root := t.TempDir()
	targetDirs := []string{
		filepath.Join(root, "workspace"),
		filepath.Join(root, ".hatchery"),
		filepath.Join(root, "scratch"),
	}
	// Pre-create scratch with a persisted artifact to simulate ResumeFrom ext4 persistence.
	if err := os.MkdirAll(filepath.Join(targetDirs[2], "demo"), 0700); err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(targetDirs[2], "demo", "run.sh")
	if err := os.WriteFile(artifact, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}

	var chowned []string
	err := ensureGuestDirs(targetDirs, 1000, 1000, os.Mkdir, func(path string, uid, gid int) error {
		if uid != 1000 || gid != 1000 {
			t.Fatalf("unexpected chown uid/gid (%d, %d) for %s", uid, gid, path)
		}
		chowned = append(chowned, path)
		return nil
	})
	if err != nil {
		t.Fatalf("ensureGuestDirs error = %v", err)
	}
	if !reflect.DeepEqual(chowned, targetDirs) {
		t.Fatalf("chowned = %v, want %v", chowned, targetDirs)
	}
	if data, err := os.ReadFile(artifact); err != nil || string(data) != "#!/bin/sh\n" {
		t.Fatalf("existing scratch artifact not preserved across ensureGuestDirs: data=%q err=%v", data, err)
	}
}
