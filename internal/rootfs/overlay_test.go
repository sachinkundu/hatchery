package rootfs

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupTestHarness(t *testing.T, withBusybox, withSkills bool) (string, string) {
	t.Helper()
	harness := filepath.Join(t.TempDir(), "harness")
	if err := os.MkdirAll(harness, 0755); err != nil {
		t.Fatal(err)
	}
	for _, bin := range []string{"init", "agy", "opencode", "openspec", "termshot"} {
		if err := os.WriteFile(filepath.Join(harness, bin), []byte("bin-"+bin), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if withBusybox {
		if err := os.WriteFile(filepath.Join(harness, "busybox"), []byte("bin-busybox"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if withSkills {
		skillDir := filepath.Join(harness, "openspec-skills", "openspec-propose")
		if err := os.MkdirAll(skillDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# propose skill\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	caFile := filepath.Join(t.TempDir(), "ca-certificates.crt")
	if err := os.WriteFile(caFile, []byte("-----BEGIN CERTIFICATE-----\ntest-ca\n-----END CERTIFICATE-----\n"), 0644); err != nil {
		t.Fatal(err)
	}
	return harness, caFile
}

func TestApplyOverlay_FullIntegrity(t *testing.T) {
	harness, caFile := setupTestHarness(t, true, true)
	stageRoot := filepath.Join(t.TempDir(), "stage")
	if err := os.MkdirAll(filepath.Join(stageRoot, "usr", "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stageRoot, "etc", "ssl", "certs"), 0755); err != nil {
		t.Fatal(err)
	}
	// Simulate Debian usrmerge (/bin -> usr/bin) and dangling symlinks.
	if err := os.Symlink("usr/bin", filepath.Join(stageRoot, "bin")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../run/systemd/resolve/stub-resolv.conf", filepath.Join(stageRoot, "etc", "resolv.conf")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent/ca.crt", filepath.Join(stageRoot, "etc", "ssl", "certs", "ca-certificates.crt")); err != nil {
		t.Fatal(err)
	}
	// Pre-populate /etc/passwd and /etc/group without UID/GID 1000.
	origPasswd := "root:x:0:0:root:/root:/bin/bash\nnobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n"
	origGroup := "root:x:0:\nnogroup:x:65534:\n"
	if err := os.WriteFile(filepath.Join(stageRoot, "etc", "passwd"), []byte(origPasswd), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageRoot, "etc", "group"), []byte(origGroup), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageRoot, "etc", "hosts"), []byte("::1 ip6-localhost\n"), 0644); err != nil {
		t.Fatal(err)
	}

	err := ApplyOverlay(stageRoot, OverlayConfig{
		HarnessDir:   harness,
		CABundlePath: caFile,
		ImageEnv: []string{
			"PATH=/opt/sonar-scanner/bin:/usr/local/go/bin:/usr/bin",
			"GOTOOLCHAIN=local",
			"QUOTED= leading-space",
			"BAD\nKEY=skip",
			"MULTILINE=foo\nbar",
			"NO_EQUALS",
		},
	})
	if err != nil {
		t.Fatalf("ApplyOverlay: %v", err)
	}

	// Verify all 5 required binaries + busybox (resolved through /bin -> usr/bin).
	for _, tc := range []struct {
		rel  string
		want string
	}{
		{"init", "bin-init"},
		{"usr/bin/agy", "bin-agy"},
		{"usr/bin/opencode", "bin-opencode"},
		{"usr/bin/openspec", "bin-openspec"},
		{"usr/bin/termshot", "bin-termshot"},
		{"usr/bin/busybox", "bin-busybox"},
	} {
		full := filepath.Join(stageRoot, filepath.FromSlash(tc.rel))
		info, err := os.Stat(full)
		if err != nil {
			t.Fatalf("stat %s: %v", tc.rel, err)
		}
		if info.Mode().Perm() != 0755 {
			t.Errorf("%s perm = %04o, want 0755", tc.rel, info.Mode().Perm())
		}
		got, _ := os.ReadFile(full)
		if string(got) != tc.want {
			t.Errorf("%s content = %q, want %q", tc.rel, got, tc.want)
		}
	}

	// Verify openspec-skills tree.
	skillPath := filepath.Join(stageRoot, "usr/share/hatchery/openspec-skills/openspec-propose/SKILL.md")
	skillInfo, err := os.Stat(skillPath)
	if err != nil {
		t.Fatalf("stat skill: %v", err)
	}
	if skillInfo.Mode().Perm() != 0644 {
		t.Errorf("skill perm = %04o, want 0644", skillInfo.Mode().Perm())
	}

	// Verify /tmp sticky mode.
	tmpInfo, err := os.Stat(filepath.Join(stageRoot, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if tmpInfo.Mode()&os.ModeSticky == 0 || tmpInfo.Mode().Perm() != 0777 {
		t.Errorf("/tmp mode = %v, want sticky 0777", tmpInfo.Mode())
	}

	// Verify /etc/hatchery/image.env.
	envBytes, err := os.ReadFile(filepath.Join(stageRoot, "etc/hatchery/image.env"))
	if err != nil {
		t.Fatal(err)
	}
	envText := string(envBytes)
	for _, wantLine := range []string{
		"PATH=/opt/sonar-scanner/bin:/usr/local/go/bin:/usr/bin\n",
		"GOTOOLCHAIN=local\n",
		"QUOTED=\" leading-space\"\n",
	} {
		if !strings.Contains(envText, wantLine) {
			t.Errorf("image.env missing %q; got:\n%s", wantLine, envText)
		}
	}
	if strings.Contains(envText, "MULTILINE") || strings.Contains(envText, "NO_EQUALS") {
		t.Errorf("image.env included invalid entry:\n%s", envText)
	}

	// Verify /etc/passwd and /etc/group preserved existing entries and appended UID/GID 1000.
	passwdData, _ := os.ReadFile(filepath.Join(stageRoot, "etc/passwd"))
	if !strings.Contains(string(passwdData), "nobody:x:65534:65534:") || !strings.Contains(string(passwdData), hatcheryAccountLine) {
		t.Errorf("unexpected /etc/passwd:\n%s", passwdData)
	}
	groupData, _ := os.ReadFile(filepath.Join(stageRoot, "etc/group"))
	if !strings.Contains(string(groupData), "nogroup:x:65534:") || !strings.Contains(string(groupData), hatcheryGroupLine) {
		t.Errorf("unexpected /etc/group:\n%s", groupData)
	}

	// Verify /etc/resolv.conf replaced dangling symlink with regular file.
	resolvInfo, err := os.Lstat(filepath.Join(stageRoot, "etc/resolv.conf"))
	if err != nil || !resolvInfo.Mode().IsRegular() {
		t.Fatalf("resolv.conf not regular file: info=%v err=%v", resolvInfo, err)
	}
	resolvData, _ := os.ReadFile(filepath.Join(stageRoot, "etc/resolv.conf"))
	if string(resolvData) != "nameserver 10.200.0.1\n" {
		t.Errorf("resolv.conf = %q", resolvData)
	}

	// Verify CA bundle replaced symlink.
	caInfo, err := os.Lstat(filepath.Join(stageRoot, "etc/ssl/certs/ca-certificates.crt"))
	if err != nil || !caInfo.Mode().IsRegular() || caInfo.Mode().Perm() != 0644 {
		t.Fatalf("ca bundle invalid: info=%v err=%v", caInfo, err)
	}

	// Verify /etc/hosts preserved ::1 and appended 127.0.0.1 localhost.
	hostsData, _ := os.ReadFile(filepath.Join(stageRoot, "etc/hosts"))
	if !strings.Contains(string(hostsData), "::1 ip6-localhost") || !strings.Contains(string(hostsData), "127.0.0.1 localhost") {
		t.Errorf("unexpected /etc/hosts:\n%s", hostsData)
	}
}

func TestApplyOverlay_PreservesExistingUID1000AndBusybox(t *testing.T) {
	harness, caFile := setupTestHarness(t, true, false)
	stageRoot := filepath.Join(t.TempDir(), "stage")
	if err := os.MkdirAll(filepath.Join(stageRoot, "etc"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stageRoot, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageRoot, "bin/busybox"), []byte("existing-busybox"), 0755); err != nil {
		t.Fatal(err)
	}
	existingPasswd := "root:x:0:0:root:/root:/bin/sh\nnode:x:1000:1000:node:/home/node:/bin/bash\n"
	existingGroup := "root:x:0:\nnode:x:1000:\n"
	if err := os.WriteFile(filepath.Join(stageRoot, "etc/passwd"), []byte(existingPasswd), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageRoot, "etc/group"), []byte(existingGroup), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageRoot, "etc/hosts"), []byte("127.0.0.1\tlocalhost\n"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: harness, CABundlePath: caFile}); err != nil {
		t.Fatalf("ApplyOverlay: %v", err)
	}

	bb, _ := os.ReadFile(filepath.Join(stageRoot, "bin/busybox"))
	if string(bb) != "existing-busybox" {
		t.Errorf("busybox overwritten: got %q", bb)
	}
	passwd, _ := os.ReadFile(filepath.Join(stageRoot, "etc/passwd"))
	if string(passwd) != existingPasswd {
		t.Errorf("passwd modified when UID 1000 existed:\n%s", passwd)
	}
	group, _ := os.ReadFile(filepath.Join(stageRoot, "etc/group"))
	if string(group) != existingGroup {
		t.Errorf("group modified when GID 1000 existed:\n%s", group)
	}
	hosts, _ := os.ReadFile(filepath.Join(stageRoot, "etc/hosts"))
	if string(hosts) != "127.0.0.1\tlocalhost\n" {
		t.Errorf("hosts duplicated localhost:\n%s", hosts)
	}
}

func TestExtractTarStream_SafeAndRejectsTraversal(t *testing.T) {
	// Build a valid tar with dirs, read-only dir, regular file, symlinks (usrmerge), and hardlink.
	var validTar bytes.Buffer
	tw := tar.NewWriter(&validTar)
	entries := []struct {
		hdr  tar.Header
		body string
	}{
		{hdr: tar.Header{Name: "usr/", Typeflag: tar.TypeDir, Mode: 0755}},
		{hdr: tar.Header{Name: "usr/bin/", Typeflag: tar.TypeDir, Mode: 0755}},
		{hdr: tar.Header{Name: "bin", Typeflag: tar.TypeSymlink, Linkname: "usr/bin"}},
		{hdr: tar.Header{Name: "usr/bin/tool", Typeflag: tar.TypeReg, Mode: 0755, Size: 5}, body: "hello"},
		{hdr: tar.Header{Name: "usr/bin/tool-hard", Typeflag: tar.TypeLink, Linkname: "usr/bin/tool"}},
		{hdr: tar.Header{Name: "readonly/", Typeflag: tar.TypeDir, Mode: 0555}},
		{hdr: tar.Header{Name: "readonly/data.txt", Typeflag: tar.TypeReg, Mode: 0444, Size: 4}, body: "data"},
		{hdr: tar.Header{Name: "etc/abs-link", Typeflag: tar.TypeSymlink, Linkname: "/usr/bin/tool"}},
	}
	const systemdSlicePath = `usr/lib/systemd/system/system-systemd\x2dcryptsetup.slice`
	if os.PathSeparator == '/' {
		entries = append(entries, struct {
			hdr  tar.Header
			body string
		}{
			hdr:  tar.Header{Name: systemdSlicePath, Typeflag: tar.TypeReg, Mode: 0644, Size: 7},
			body: "[Slice]",
		})
	}
	for _, e := range entries {
		if err := tw.WriteHeader(&e.hdr); err != nil {
			t.Fatal(err)
		}
		if e.body != "" {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(t.TempDir(), "root")
	t.Cleanup(func() { removeTree(dst) })
	if err := ExtractTarStream(&validTar, dst); err != nil {
		t.Fatalf("ExtractTarStream valid: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "usr/bin/tool-hard"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("hardlink read: got=%q err=%v", got, err)
	}
	gotRO, err := os.ReadFile(filepath.Join(dst, "readonly/data.txt"))
	if err != nil || string(gotRO) != "data" {
		t.Fatalf("readonly file read: got=%q err=%v", gotRO, err)
	}
	if os.PathSeparator == '/' {
		gotSlice, err := os.ReadFile(filepath.Join(dst, systemdSlicePath))
		if err != nil || string(gotSlice) != "[Slice]" {
			t.Fatalf("systemd backslash slice read: got=%q err=%v", gotSlice, err)
		}
	}

	// Reject tar-slip path traversal, symlink escape, and hardlink escape.
	badCases := []struct {
		name string
		hdr  tar.Header
	}{
		{name: "dotdot-reg", hdr: tar.Header{Name: "../escape.txt", Typeflag: tar.TypeReg, Mode: 0644, Size: 1}},
		{name: "backslash-dotdot-leading", hdr: tar.Header{Name: `..\escape.txt`, Typeflag: tar.TypeReg, Mode: 0644, Size: 1}},
		{name: "backslash-dotdot-nested", hdr: tar.Header{Name: `a\..\b.txt`, Typeflag: tar.TypeReg, Mode: 0644, Size: 1}},
		{name: "symlink-escape", hdr: tar.Header{Name: "a/link", Typeflag: tar.TypeSymlink, Linkname: "../../../etc/passwd"}},
		{name: "hardlink-escape", hdr: tar.Header{Name: "a/hard", Typeflag: tar.TypeLink, Linkname: "../../etc/passwd"}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			w := tar.NewWriter(&buf)
			if err := w.WriteHeader(&tc.hdr); err != nil {
				t.Fatal(err)
			}
			if tc.hdr.Size > 0 {
				_, _ = w.Write([]byte("x"))
			}
			_ = w.Close()
			if err := ExtractTarStream(&buf, filepath.Join(t.TempDir(), "out")); err == nil {
				t.Fatalf("expected error for malicious tar entry %s", tc.name)
			}
		})
	}
}

func TestApplyOverlay_SeedsFreshIdentityAndValidatesErrors(t *testing.T) {
	harness, caFile := setupTestHarness(t, false, false)
	stageRoot := filepath.Join(t.TempDir(), "fresh-stage")
	if err := os.MkdirAll(stageRoot, 0755); err != nil {
		t.Fatal(err)
	}

	if err := ApplyOverlay(stageRoot, OverlayConfig{
		HarnessDir:   harness,
		CABundlePath: caFile,
		DNSServer:    "10.200.0.53",
		ImageEnv: []string{
			`DOUBLE="already-quoted"`,
			`MIXED='has "double"'`,
			`1INVALID=bad`,
			`=emptykey`,
		},
	}); err != nil {
		t.Fatalf("ApplyOverlay fresh: %v", err)
	}

	passwd, _ := os.ReadFile(filepath.Join(stageRoot, "etc/passwd"))
	if !strings.Contains(string(passwd), rootAccountLine) || !strings.Contains(string(passwd), hatcheryAccountLine) {
		t.Errorf("fresh passwd missing seed lines:\n%s", passwd)
	}
	group, _ := os.ReadFile(filepath.Join(stageRoot, "etc/group"))
	if !strings.Contains(string(group), rootGroupLine) || !strings.Contains(string(group), hatcheryGroupLine) {
		t.Errorf("fresh group missing seed lines:\n%s", group)
	}
	hosts, _ := os.ReadFile(filepath.Join(stageRoot, "etc/hosts"))
	if string(hosts) != "127.0.0.1 localhost\n" {
		t.Errorf("fresh hosts = %q", hosts)
	}
	resolv, _ := os.ReadFile(filepath.Join(stageRoot, "etc/resolv.conf"))
	if string(resolv) != "nameserver 10.200.0.53\n" {
		t.Errorf("resolv.conf = %q", resolv)
	}
	imgEnv, _ := os.ReadFile(filepath.Join(stageRoot, "etc/hatchery/image.env"))
	if !strings.Contains(string(imgEnv), `DOUBLE='"already-quoted"'`) || strings.Contains(string(imgEnv), "1INVALID") {
		t.Errorf("unexpected image.env:\n%s", imgEnv)
	}

	// Error cases: empty harnessDir, missing required binary, missing CA bundle.
	if err := ApplyOverlay(stageRoot, OverlayConfig{}); err == nil {
		t.Error("expected error for empty harnessDir")
	}
	badHarness := t.TempDir()
	if err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: badHarness, CABundlePath: caFile}); err == nil {
		t.Error("expected error for missing harness binaries")
	}
	if err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: harness, CABundlePath: filepath.Join(t.TempDir(), "missing.crt")}); err == nil {
		t.Error("expected error for missing CA bundle")
	}
}

func TestExtractTarGzFileAndSymlinkLoop(t *testing.T) {
	dir := t.TempDir()

	// Container tar stream permits container-absolute symlinks (/var/run -> /run).
	var containerTar bytes.Buffer
	ctw := tar.NewWriter(&containerTar)
	_ = ctw.WriteHeader(&tar.Header{Name: "var/", Typeflag: tar.TypeDir, Mode: 0755, Uid: 1000, Gid: 1000})
	_ = ctw.WriteHeader(&tar.Header{Name: "run/", Typeflag: tar.TypeDir, Mode: 0755})
	_ = ctw.WriteHeader(&tar.Header{Name: "var/run", Typeflag: tar.TypeSymlink, Linkname: "/run"})
	_ = ctw.WriteHeader(&tar.Header{Name: "var/run/app.pid", Typeflag: tar.TypeReg, Mode: 0644, Size: 3, Uid: 1000, Gid: 1000})
	_, _ = ctw.Write([]byte("123"))
	_ = ctw.WriteHeader(&tar.Header{Name: "tmp/", Typeflag: tar.TypeDir, Mode: 01777})
	_ = ctw.Close()

	ctrOut := filepath.Join(dir, "ctr-out")
	if err := ExtractTarStream(&containerTar, ctrOut); err != nil {
		t.Fatalf("ExtractTarStream container: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(ctrOut, "run/app.pid"))
	if err != nil || string(got) != "123" {
		t.Fatalf("resolved /var/run/app.pid: got=%q err=%v", got, err)
	}

	// Workspace .tar.gz extracts relative files/symlinks cleanly.
	archive := filepath.Join(dir, "workspace.tar.gz")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	_ = tw.WriteHeader(&tar.Header{Name: "sub/", Typeflag: tar.TypeDir, Mode: 0755})
	_ = tw.WriteHeader(&tar.Header{Name: "sub/data.txt", Typeflag: tar.TypeReg, Mode: 0644, Size: 2})
	_, _ = tw.Write([]byte("ok"))
	_ = tw.WriteHeader(&tar.Header{Name: "sub/rel-link", Typeflag: tar.TypeSymlink, Linkname: "data.txt"})
	_ = tw.Close()
	_ = gw.Close()
	_ = f.Close()

	out := filepath.Join(dir, "out")
	if err := ExtractTarGzFile(archive, out, 1<<20); err != nil {
		t.Fatalf("ExtractTarGzFile: %v", err)
	}
	wsData, err := os.ReadFile(filepath.Join(out, "sub/data.txt"))
	if err != nil || string(wsData) != "ok" {
		t.Fatalf("workspace extract: got=%q err=%v", wsData, err)
	}

	// Workspace .tar.gz skips absolute symlinks cleanly without failing the repo extraction.
	absArchive := filepath.Join(dir, "abs-link.tar.gz")
	af, _ := os.Create(absArchive)
	agw := gzip.NewWriter(af)
	atw := tar.NewWriter(agw)
	_ = atw.WriteHeader(&tar.Header{Name: "escape", Typeflag: tar.TypeSymlink, Linkname: "/etc"})
	_ = atw.WriteHeader(&tar.Header{Name: "ok.txt", Typeflag: tar.TypeReg, Mode: 0644, Size: 2})
	_, _ = atw.Write([]byte("hi"))
	_ = atw.Close()
	_ = agw.Close()
	_ = af.Close()
	absOut := filepath.Join(dir, "abs-out")
	if err := ExtractTarGzFile(absArchive, absOut, 1<<20); err != nil {
		t.Fatalf("ExtractTarGzFile with skipped abs symlink: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(absOut, "escape")); !os.IsNotExist(err) {
		t.Errorf("expected absolute symlink to be skipped, got err=%v", err)
	}
	if data, err := os.ReadFile(filepath.Join(absOut, "ok.txt")); err != nil || string(data) != "hi" {
		t.Errorf("expected sibling file extracted: data=%q err=%v", data, err)
	}

	// Missing file and invalid gzip return errors.
	if err := ExtractTarGzFile(filepath.Join(dir, "nope.tar.gz"), out, 1<<20); err == nil {
		t.Error("expected error for missing archive")
	}
	badGz := filepath.Join(dir, "bad.tar.gz")
	_ = os.WriteFile(badGz, []byte("not-gzip"), 0600)
	if err := ExtractTarGzFile(badGz, out, 1<<20); err == nil {
		t.Error("expected error for invalid gzip")
	}

	// Symlink loop is rejected.
	var loopTar bytes.Buffer
	ltw := tar.NewWriter(&loopTar)
	_ = ltw.WriteHeader(&tar.Header{Name: "a", Typeflag: tar.TypeSymlink, Linkname: "b"})
	_ = ltw.WriteHeader(&tar.Header{Name: "b", Typeflag: tar.TypeSymlink, Linkname: "a"})
	_ = ltw.WriteHeader(&tar.Header{Name: "a/file.txt", Typeflag: tar.TypeReg, Mode: 0644, Size: 1})
	_, _ = ltw.Write([]byte("x"))
	_ = ltw.Close()
	if err := ExtractTarStream(&loopTar, filepath.Join(dir, "loop")); err == nil {
		t.Error("expected error for symlink loop")
	}
}

func TestExtractTarGzFile_RejectsBackslash(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "backslash.tar.gz")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{Name: `a\b.txt`, Typeflag: tar.TypeReg, Mode: 0644, Size: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if err := ExtractTarGzFile(archive, filepath.Join(dir, "out"), 1<<20); err == nil {
		t.Fatal("expected ExtractTarGzFile to reject backslash filename")
	}
}

func TestApplyOverlay_MobbinPluginOptionalTree(t *testing.T) {
	t.Run("installs mobbin-plugin tree with UID 1000 readable perms when present", func(t *testing.T) {
		harness, caFile := setupTestHarness(t, false, true)
		mobbinRoot := filepath.Join(harness, "mobbin-plugin")
		for _, skill := range []string{"best-practices", "search", "redesign-screen", "plain-writing"} {
			skillDir := filepath.Join(mobbinRoot, "skills", skill)
			if err := os.MkdirAll(skillDir, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# "+skill+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(mobbinRoot, "plugin.json"), []byte(`{"name":"mobbin"}`+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mobbinRoot, "mcp_config.json"), []byte(`{"mcpServers":{"mobbin":{"serverUrl":"https://api.mobbin.com/mcp"}}}`+"\n"), 0600); err != nil {
			t.Fatal(err)
		}

		stageRoot := filepath.Join(t.TempDir(), "stage-mobbin")
		if err := os.MkdirAll(stageRoot, 0755); err != nil {
			t.Fatal(err)
		}
		if err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: harness, CABundlePath: caFile}); err != nil {
			t.Fatalf("ApplyOverlay: %v", err)
		}

		dstRoot := filepath.Join(stageRoot, "usr/share/hatchery/mobbin-plugin")
		rootInfo, err := os.Stat(dstRoot)
		if err != nil {
			t.Fatalf("stat mobbin-plugin root: %v", err)
		}
		if rootInfo.Mode().Perm() != 0755 {
			t.Errorf("mobbin-plugin root perm = %04o, want 0755", rootInfo.Mode().Perm())
		}

		for _, rel := range []string{
			"plugin.json",
			"mcp_config.json",
			"skills/best-practices/SKILL.md",
			"skills/search/SKILL.md",
			"skills/redesign-screen/SKILL.md",
			"skills/plain-writing/SKILL.md",
		} {
			full := filepath.Join(dstRoot, filepath.FromSlash(rel))
			info, err := os.Stat(full)
			if err != nil {
				t.Fatalf("stat %s: %v", rel, err)
			}
			if info.Mode().Perm() != 0644 {
				t.Errorf("%s perm = %04o, want 0644", rel, info.Mode().Perm())
			}
		}
		// Coexists cleanly with openspec-skills.
		if _, err := os.Stat(filepath.Join(stageRoot, "usr/share/hatchery/openspec-skills/openspec-propose/SKILL.md")); err != nil {
			t.Fatalf("openspec-skills missing alongside mobbin-plugin: %v", err)
		}
	})

	t.Run("clean no-op when mobbin-plugin absent", func(t *testing.T) {
		harness, caFile := setupTestHarness(t, false, false)
		stageRoot := filepath.Join(t.TempDir(), "stage-no-mobbin")
		if err := os.MkdirAll(stageRoot, 0755); err != nil {
			t.Fatal(err)
		}
		if err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: harness, CABundlePath: caFile}); err != nil {
			t.Fatalf("ApplyOverlay without mobbin-plugin: %v", err)
		}
		if _, err := os.Stat(filepath.Join(stageRoot, "usr/share/hatchery/mobbin-plugin")); !os.IsNotExist(err) {
			t.Fatalf("expected mobbin-plugin to be absent, got err=%v", err)
		}
	})

	t.Run("rejects non-directory mobbin-plugin in harness", func(t *testing.T) {
		harness, caFile := setupTestHarness(t, false, false)
		if err := os.WriteFile(filepath.Join(harness, "mobbin-plugin"), []byte("not-a-dir"), 0644); err != nil {
			t.Fatal(err)
		}
		stageRoot := filepath.Join(t.TempDir(), "stage-bad-mobbin")
		if err := os.MkdirAll(stageRoot, 0755); err != nil {
			t.Fatal(err)
		}
		err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: harness, CABundlePath: caFile})
		if err == nil || !strings.Contains(err.Error(), "mobbin-plugin in harness directory must be a directory") {
			t.Fatalf("expected directory error for mobbin-plugin file, got %v", err)
		}
	})
}

func TestApplyOverlay_OptionalMockupHarness(t *testing.T) {
	t.Run("installs hatchery-mockup and mockup-kit when present", func(t *testing.T) {
		harness, caFile := setupTestHarness(t, false, false)
		if err := os.WriteFile(filepath.Join(harness, "hatchery-mockup"), []byte("bin-mockup"), 0755); err != nil {
			t.Fatal(err)
		}
		kitDir := filepath.Join(harness, "mockup-kit", "nested")
		if err := os.MkdirAll(kitDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(harness, "mockup-kit", "iphone-frame.css"), []byte(":root{}\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(kitDir, "sf-icons.svg"), []byte("<svg/>\n"), 0644); err != nil {
			t.Fatal(err)
		}

		stageRoot := filepath.Join(t.TempDir(), "stage")
		if err := os.MkdirAll(stageRoot, 0755); err != nil {
			t.Fatal(err)
		}
		if err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: harness, CABundlePath: caFile}); err != nil {
			t.Fatalf("ApplyOverlay: %v", err)
		}

		binPath := filepath.Join(stageRoot, "usr/bin/hatchery-mockup")
		binInfo, err := os.Stat(binPath)
		if err != nil {
			t.Fatalf("stat hatchery-mockup: %v", err)
		}
		if binInfo.Mode().Perm() != 0755 {
			t.Errorf("hatchery-mockup perm = %04o, want 0755", binInfo.Mode().Perm())
		}
		gotBin, _ := os.ReadFile(binPath)
		if string(gotBin) != "bin-mockup" {
			t.Errorf("hatchery-mockup content = %q, want %q", gotBin, "bin-mockup")
		}

		cssPath := filepath.Join(stageRoot, "usr/share/hatchery/mockup-kit/iphone-frame.css")
		cssInfo, err := os.Stat(cssPath)
		if err != nil {
			t.Fatalf("stat iphone-frame.css: %v", err)
		}
		if cssInfo.Mode().Perm() != 0644 {
			t.Errorf("iphone-frame.css perm = %04o, want 0644", cssInfo.Mode().Perm())
		}

		nestedDirInfo, err := os.Stat(filepath.Join(stageRoot, "usr/share/hatchery/mockup-kit/nested"))
		if err != nil {
			t.Fatalf("stat nested dir: %v", err)
		}
		if nestedDirInfo.Mode().Perm() != 0755 {
			t.Errorf("nested dir perm = %04o, want 0755", nestedDirInfo.Mode().Perm())
		}

		svgPath := filepath.Join(stageRoot, "usr/share/hatchery/mockup-kit/nested/sf-icons.svg")
		svgInfo, err := os.Stat(svgPath)
		if err != nil {
			t.Fatalf("stat sf-icons.svg: %v", err)
		}
		if svgInfo.Mode().Perm() != 0644 {
			t.Errorf("sf-icons.svg perm = %04o, want 0644", svgInfo.Mode().Perm())
		}
	})

	t.Run("skips cleanly when absent", func(t *testing.T) {
		harness, caFile := setupTestHarness(t, false, false)
		stageRoot := filepath.Join(t.TempDir(), "stage")
		if err := os.MkdirAll(stageRoot, 0755); err != nil {
			t.Fatal(err)
		}
		if err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: harness, CABundlePath: caFile}); err != nil {
			t.Fatalf("ApplyOverlay: %v", err)
		}
		if _, err := os.Stat(filepath.Join(stageRoot, "usr/bin/hatchery-mockup")); !os.IsNotExist(err) {
			t.Errorf("expected hatchery-mockup absent, got err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(stageRoot, "usr/share/hatchery/mockup-kit")); !os.IsNotExist(err) {
			t.Errorf("expected mockup-kit absent, got err=%v", err)
		}
	})

	t.Run("rejects invalid file types fail-closed", func(t *testing.T) {
		harness, caFile := setupTestHarness(t, false, false)
		if err := os.MkdirAll(filepath.Join(harness, "hatchery-mockup"), 0755); err != nil {
			t.Fatal(err)
		}
		stageRoot := filepath.Join(t.TempDir(), "stage-bad-bin")
		if err := os.MkdirAll(stageRoot, 0755); err != nil {
			t.Fatal(err)
		}
		if err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: harness, CABundlePath: caFile}); err == nil {
			t.Fatal("expected error when hatchery-mockup is a directory")
		}

		harness2, caFile2 := setupTestHarness(t, false, false)
		if err := os.WriteFile(filepath.Join(harness2, "mockup-kit"), []byte("not-a-dir"), 0644); err != nil {
			t.Fatal(err)
		}
		stageRoot2 := filepath.Join(t.TempDir(), "stage-bad-kit")
		if err := os.MkdirAll(stageRoot2, 0755); err != nil {
			t.Fatal(err)
		}
		if err := ApplyOverlay(stageRoot2, OverlayConfig{HarnessDir: harness2, CABundlePath: caFile2}); err == nil {
			t.Fatal("expected error when mockup-kit is a regular file")
		}
	})
}

func TestApplyOverlay_OptionalShellcheck(t *testing.T) {
	t.Run("installs usr/bin/shellcheck when present", func(t *testing.T) {
		harness, caFile := setupTestHarness(t, false, false)
		if err := os.WriteFile(filepath.Join(harness, "shellcheck"), []byte("bin-shellcheck"), 0755); err != nil {
			t.Fatal(err)
		}
		stageRoot := filepath.Join(t.TempDir(), "stage")
		if err := os.MkdirAll(stageRoot, 0755); err != nil {
			t.Fatal(err)
		}
		if err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: harness, CABundlePath: caFile}); err != nil {
			t.Fatalf("ApplyOverlay: %v", err)
		}
		binPath := filepath.Join(stageRoot, "usr/bin/shellcheck")
		info, err := os.Stat(binPath)
		if err != nil {
			t.Fatalf("stat shellcheck: %v", err)
		}
		if info.Mode().Perm() != 0755 {
			t.Errorf("shellcheck perm = %04o, want 0755", info.Mode().Perm())
		}
		got, err := os.ReadFile(binPath)
		if err != nil {
			t.Fatalf("read shellcheck: %v", err)
		}
		if string(got) != "bin-shellcheck" {
			t.Errorf("shellcheck content = %q, want %q", got, "bin-shellcheck")
		}
	})

	t.Run("skips cleanly when absent", func(t *testing.T) {
		harness, caFile := setupTestHarness(t, false, false)
		stageRoot := filepath.Join(t.TempDir(), "stage")
		if err := os.MkdirAll(stageRoot, 0755); err != nil {
			t.Fatal(err)
		}
		if err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: harness, CABundlePath: caFile}); err != nil {
			t.Fatalf("ApplyOverlay: %v", err)
		}
		if _, err := os.Stat(filepath.Join(stageRoot, "usr/bin/shellcheck")); !os.IsNotExist(err) {
			t.Errorf("expected shellcheck absent, got err=%v", err)
		}
	})

	t.Run("rejects non-regular file fail-closed", func(t *testing.T) {
		harness, caFile := setupTestHarness(t, false, false)
		if err := os.MkdirAll(filepath.Join(harness, "shellcheck"), 0755); err != nil {
			t.Fatal(err)
		}
		stageRoot := filepath.Join(t.TempDir(), "stage-bad-sc")
		if err := os.MkdirAll(stageRoot, 0755); err != nil {
			t.Fatal(err)
		}
		err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: harness, CABundlePath: caFile})
		if err == nil || !strings.Contains(err.Error(), "shellcheck in harness directory must be a regular file") {
			t.Fatalf("expected regular-file error for shellcheck dir, got %v", err)
		}
	})
}

func TestApplyOverlay_OptionalCLITools(t *testing.T) {
	for _, tool := range []string{"rg", "jq"} {
		t.Run(tool+"/installs when present", func(t *testing.T) {
			harness, caFile := setupTestHarness(t, false, false)
			want := "bin-" + tool
			if err := os.WriteFile(filepath.Join(harness, tool), []byte(want), 0755); err != nil {
				t.Fatal(err)
			}
			stageRoot := filepath.Join(t.TempDir(), "stage")
			if err := os.MkdirAll(stageRoot, 0755); err != nil {
				t.Fatal(err)
			}
			if err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: harness, CABundlePath: caFile}); err != nil {
				t.Fatalf("ApplyOverlay: %v", err)
			}
			binPath := filepath.Join(stageRoot, "usr/bin", tool)
			info, err := os.Stat(binPath)
			if err != nil {
				t.Fatalf("stat %s: %v", tool, err)
			}
			if info.Mode().Perm() != 0755 {
				t.Errorf("%s perm = %04o, want 0755", tool, info.Mode().Perm())
			}
			got, err := os.ReadFile(binPath)
			if err != nil {
				t.Fatalf("read %s: %v", tool, err)
			}
			if string(got) != want {
				t.Errorf("%s content = %q, want %q", tool, got, want)
			}
		})

		t.Run(tool+"/preserves existing container binary", func(t *testing.T) {
			harness, caFile := setupTestHarness(t, false, false)
			if err := os.WriteFile(filepath.Join(harness, tool), []byte("harness-"+tool), 0755); err != nil {
				t.Fatal(err)
			}
			stageRoot := filepath.Join(t.TempDir(), "stage-existing")
			if err := os.MkdirAll(filepath.Join(stageRoot, "usr/bin"), 0755); err != nil {
				t.Fatal(err)
			}
			existing := filepath.Join(stageRoot, "usr/bin", tool)
			if err := os.WriteFile(existing, []byte("distro-"+tool), 0755); err != nil {
				t.Fatal(err)
			}
			if err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: harness, CABundlePath: caFile}); err != nil {
				t.Fatalf("ApplyOverlay: %v", err)
			}
			got, err := os.ReadFile(existing)
			if err != nil {
				t.Fatalf("read %s: %v", tool, err)
			}
			if string(got) != "distro-"+tool {
				t.Errorf("%s content = %q, want distro binary preserved", tool, got)
			}
		})

		t.Run(tool+"/skips cleanly when absent", func(t *testing.T) {
			harness, caFile := setupTestHarness(t, false, false)
			stageRoot := filepath.Join(t.TempDir(), "stage-absent")
			if err := os.MkdirAll(stageRoot, 0755); err != nil {
				t.Fatal(err)
			}
			if err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: harness, CABundlePath: caFile}); err != nil {
				t.Fatalf("ApplyOverlay: %v", err)
			}
			if _, err := os.Stat(filepath.Join(stageRoot, "usr/bin", tool)); !os.IsNotExist(err) {
				t.Errorf("expected %s absent, got err=%v", tool, err)
			}
		})

		t.Run(tool+"/rejects non-regular file fail-closed", func(t *testing.T) {
			harness, caFile := setupTestHarness(t, false, false)
			if err := os.MkdirAll(filepath.Join(harness, tool), 0755); err != nil {
				t.Fatal(err)
			}
			stageRoot := filepath.Join(t.TempDir(), "stage-bad")
			if err := os.MkdirAll(stageRoot, 0755); err != nil {
				t.Fatal(err)
			}
			err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: harness, CABundlePath: caFile})
			if err == nil || !strings.Contains(err.Error(), tool+" in harness directory must be a regular file") {
				t.Fatalf("expected regular-file error for %s dir, got %v", tool, err)
			}
		})
	}
}

func TestApplyOverlay_OptionalCodeGraph(t *testing.T) {
	t.Run("installs tree preserving exec mode and usr/bin/codegraph symlink", func(t *testing.T) {
		harness, caFile := setupTestHarness(t, false, false)
		cgBin := filepath.Join(harness, "codegraph", "bin")
		cgLib := filepath.Join(harness, "codegraph", "lib")
		if err := os.MkdirAll(cgBin, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cgLib, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cgBin, "codegraph"), []byte("#!/bin/sh\necho cg\n"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(harness, "codegraph", "node"), []byte("elf-node"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cgLib, "package.json"), []byte(`{"version":"1.6.7"}`), 0644); err != nil {
			t.Fatal(err)
		}

		stageRoot := filepath.Join(t.TempDir(), "stage-cg")
		if err := os.MkdirAll(stageRoot, 0755); err != nil {
			t.Fatal(err)
		}
		if err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: harness, CABundlePath: caFile}); err != nil {
			t.Fatalf("ApplyOverlay: %v", err)
		}

		linkTarget, err := os.Readlink(filepath.Join(stageRoot, "usr/bin/codegraph"))
		if err != nil {
			t.Fatalf("readlink usr/bin/codegraph: %v", err)
		}
		if linkTarget != "../share/hatchery/codegraph/bin/codegraph" {
			t.Errorf("symlink target = %q, want ../share/hatchery/codegraph/bin/codegraph", linkTarget)
		}
		for _, tc := range []struct {
			rel  string
			perm os.FileMode
		}{
			{"usr/share/hatchery/codegraph/bin/codegraph", 0755},
			{"usr/share/hatchery/codegraph/node", 0755},
			{"usr/share/hatchery/codegraph/lib/package.json", 0644},
		} {
			fi, err := os.Stat(filepath.Join(stageRoot, filepath.FromSlash(tc.rel)))
			if err != nil {
				t.Fatalf("stat %s: %v", tc.rel, err)
			}
			if fi.Mode().Perm() != tc.perm {
				t.Errorf("%s perm = %04o, want %04o", tc.rel, fi.Mode().Perm(), tc.perm)
			}
		}
	})

	t.Run("rejects non-directory or missing launcher fail-closed", func(t *testing.T) {
		harness, caFile := setupTestHarness(t, false, false)
		if err := os.WriteFile(filepath.Join(harness, "codegraph"), []byte("not-a-dir"), 0755); err != nil {
			t.Fatal(err)
		}
		stageRoot := filepath.Join(t.TempDir(), "stage-cg-bad")
		if err := os.MkdirAll(stageRoot, 0755); err != nil {
			t.Fatal(err)
		}
		if err := ApplyOverlay(stageRoot, OverlayConfig{HarnessDir: harness, CABundlePath: caFile}); err == nil {
			t.Fatal("expected error for non-directory codegraph")
		}
	})
}
