package rootfs

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hatchery/internal/microvm"
)

type recordedCmd struct {
	name string
	args []string
}

type mockRunner struct {
	mu          sync.Mutex
	calls       []recordedCmd
	envJSON     string
	exportTarFn func(w io.Writer) error
	onBuild     func(args []string) error
	onMkfs      func(args []string, stageRoot, outFile string) error
}

func (m *mockRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	m.mu.Lock()
	m.calls = append(m.calls, recordedCmd{name: name, args: append([]string(nil), args...)})
	m.mu.Unlock()

	if name == "docker" && len(args) > 0 {
		switch args[0] {
		case "build", "buildx":
			if m.onBuild != nil {
				if err := m.onBuild(args); err != nil {
					return nil, err
				}
			}
			return []byte("built\n"), nil
		case "image":
			if m.envJSON == "" {
				return []byte(`["PATH=/opt/tool/bin:/usr/bin","GOTOOLCHAIN=local"]`), nil
			}
			return []byte(m.envJSON), nil
		case "create":
			return []byte("container-abc123\n"), nil
		case "rm", "rmi":
			return nil, nil
		}
	}
	if name == "mkfs.ext4" && len(args) >= 7 {
		stageRoot := args[5]
		outFile := args[6]
		if m.onMkfs != nil {
			if err := m.onMkfs(args, stageRoot, outFile); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	return nil, nil
}

func (m *mockRunner) RunToWriter(_ context.Context, stdout io.Writer, name string, args ...string) error {
	m.mu.Lock()
	m.calls = append(m.calls, recordedCmd{name: name, args: append([]string(nil), args...)})
	m.mu.Unlock()

	if m.exportTarFn != nil {
		return m.exportTarFn(stdout)
	}
	return writeMinimalContainerTar(stdout)
}

func (m *mockRunner) count(name, subcmd string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, c := range m.calls {
		if c.name == name && (subcmd == "" || (len(c.args) > 0 && c.args[0] == subcmd)) {
			n++
		}
	}
	return n
}

func writeMinimalContainerTar(w io.Writer) error {
	tw := tar.NewWriter(w)
	items := []struct {
		hdr  tar.Header
		body string
	}{
		{hdr: tar.Header{Name: "usr/", Typeflag: tar.TypeDir, Mode: 0755}},
		{hdr: tar.Header{Name: "usr/bin/", Typeflag: tar.TypeDir, Mode: 0755}},
		{hdr: tar.Header{Name: "bin", Typeflag: tar.TypeSymlink, Linkname: "usr/bin"}},
		{hdr: tar.Header{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0755}},
		{hdr: tar.Header{Name: "etc/passwd", Typeflag: tar.TypeReg, Mode: 0644, Size: 32}, body: "root:x:0:0:root:/root:/bin/bash\n"},
		{hdr: tar.Header{Name: "etc/group", Typeflag: tar.TypeReg, Mode: 0644, Size: 10}, body: "root:x:0:\n"},
		{hdr: tar.Header{Name: "etc/resolv.conf", Typeflag: tar.TypeSymlink, Linkname: "/run/missing-resolv"}},
	}
	for _, it := range items {
		if err := tw.WriteHeader(&it.hdr); err != nil {
			return err
		}
		if it.body != "" {
			if _, err := tw.Write([]byte(it.body)); err != nil {
				return err
			}
		}
	}
	return tw.Close()
}

func TestSanitizeRepoSlugAndValidImageName(t *testing.T) {
	cases := []struct {
		repo string
		want string
	}{
		{"sachin/hatchery", "sachin-hatchery"},
		{"Sachin/My..Repo!", "sachin-my-repo"},
		{"___foo___", "foo"},
		{"...", "project"},
		{"", "project"},
		{strings.Repeat("a", 150) + "/repo", strings.Repeat("a", maxSlugLen)},
	}
	for _, tc := range cases {
		got := SanitizeRepoSlug(tc.repo)
		if got != tc.want {
			t.Errorf("SanitizeRepoSlug(%q) = %q, want %q", tc.repo, got, tc.want)
		}
		img := got + "-0123456789abcdef.ext4"
		if !microvm.ValidImageName(img) {
			t.Errorf("image name %q from repo %q failed microvm.ValidImageName", img, tc.repo)
		}
	}
}

func TestValidateDockerfilePath(t *testing.T) {
	valid := []string{"Dockerfile", "deploy/ci.Dockerfile", ".hatchery/Dockerfile", "./deploy/ci.Dockerfile"}
	for _, p := range valid {
		if _, err := ValidateDockerfilePath(p); err != nil {
			t.Errorf("ValidateDockerfilePath(%q) unexpected err: %v", p, err)
		}
	}
	invalid := []string{"", ".", "/etc/passwd", "../Dockerfile", "a/../Dockerfile", `deploy\ci.Dockerfile`, "a\x00b"}
	for _, p := range invalid {
		if _, err := ValidateDockerfilePath(p); err == nil {
			t.Errorf("ValidateDockerfilePath(%q) expected error, got nil", p)
		}
	}
}

func TestComputeImageName_Determinism(t *testing.T) {
	if SchemaVersion != "hatchery-rootfs-v2" {
		t.Fatalf("SchemaVersion = %q, want hatchery-rootfs-v2", SchemaVersion)
	}
	harness, caFile := setupTestHarness(t, true, true)
	ctxDir := t.TempDir()
	dfRel := "deploy/ci.Dockerfile"
	if err := os.MkdirAll(filepath.Join(ctxDir, "deploy"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctxDir, "go.mod"), []byte("module example\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctxDir, "ignored.txt"), []byte("v1"), 0644); err != nil {
		t.Fatal(err)
	}
	dockerfile := strings.Join([]string{
		"FROM golang:1.26-bookworm AS base",
		"COPY --from=node /usr/local/bin/node /usr/local/bin/node",
		"ADD https://example.com/archive.tar.gz /tmp/",
		"COPY go.mod /work/go.mod",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(ctxDir, dfRel), []byte(dockerfile), 0644); err != nil {
		t.Fatal(err)
	}

	builder := &Builder{
		ImagesDir:    t.TempDir(),
		HarnessDir:   harness,
		CABundlePath: caFile,
	}
	req := BuildRequest{
		ContextDir: ctxDir,
		Dockerfile: dfRel,
		Repo:       "sachin/hatchery",
		BuildArgs:  map[string]string{"FOO": "bar"},
	}

	name1, err := builder.ComputeImageName(req)
	if err != nil {
		t.Fatalf("ComputeImageName 1: %v", err)
	}
	if !strings.HasPrefix(name1, "sachin-hatchery-") || !microvm.ValidImageName(name1) {
		t.Fatalf("unexpected image name: %q", name1)
	}

	// Unchanged inputs + modifying unreferenced file -> identical hash.
	if err := os.WriteFile(filepath.Join(ctxDir, "ignored.txt"), []byte("v2"), 0644); err != nil {
		t.Fatal(err)
	}
	name2, err := builder.ComputeImageName(req)
	if err != nil || name2 != name1 {
		t.Fatalf("expected identical hash: got %q vs %q (err=%v)", name2, name1, err)
	}

	// Changing local COPY file -> new hash.
	if err := os.WriteFile(filepath.Join(ctxDir, "go.mod"), []byte("module example-v2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	nameCopyChanged, err := builder.ComputeImageName(req)
	if err != nil || nameCopyChanged == name1 {
		t.Fatalf("expected new hash after COPY file change: got %q (err=%v)", nameCopyChanged, err)
	}

	// Changing BuildArgs -> new hash.
	reqArg := req
	reqArg.BuildArgs = map[string]string{"FOO": "baz"}
	nameArgChanged, err := builder.ComputeImageName(reqArg)
	if err != nil || nameArgChanged == nameCopyChanged {
		t.Fatalf("expected new hash after BuildArgs change: got %q (err=%v)", nameArgChanged, err)
	}

	// Changing Dockerfile -> new hash.
	if err := os.WriteFile(filepath.Join(ctxDir, dfRel), []byte(dockerfile+"RUN true\n"), 0644); err != nil {
		t.Fatal(err)
	}
	nameDFChanged, err := builder.ComputeImageName(req)
	if err != nil || nameDFChanged == nameCopyChanged {
		t.Fatalf("expected new hash after Dockerfile change: got %q (err=%v)", nameDFChanged, err)
	}

	// Changing harness binary -> new hash.
	if err := os.WriteFile(filepath.Join(harness, "agy"), []byte("bin-agy-v2"), 0755); err != nil {
		t.Fatal(err)
	}
	nameHarnessChanged, err := builder.ComputeImageName(req)
	if err != nil || nameHarnessChanged == nameDFChanged {
		t.Fatalf("expected new hash after harness change: got %q (err=%v)", nameHarnessChanged, err)
	}

	// Changing opencode binary -> new hash.
	if err := os.WriteFile(filepath.Join(harness, "opencode"), []byte("bin-opencode-v2"), 0755); err != nil {
		t.Fatal(err)
	}
	nameOpenCodeChanged, err := builder.ComputeImageName(req)
	if err != nil || nameOpenCodeChanged == nameHarnessChanged {
		t.Fatalf("expected new hash after opencode change: got %q (err=%v)", nameOpenCodeChanged, err)
	}
}

func TestBuilderEnsure_CacheHitShortCircuit(t *testing.T) {
	harness, caFile := setupTestHarness(t, false, false)
	imagesDir := t.TempDir()
	ctxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ctxDir, "Dockerfile"), []byte("FROM scratch\n"), 0644); err != nil {
		t.Fatal(err)
	}

	runner := &mockRunner{}
	builder := &Builder{
		ImagesDir:    imagesDir,
		HarnessDir:   harness,
		CABundlePath: caFile,
		Runner:       runner,
	}
	req := BuildRequest{ContextDir: ctxDir, Dockerfile: "Dockerfile", Repo: "sachin/hatchery"}
	imgName, err := builder.ComputeImageName(req)
	if err != nil {
		t.Fatal(err)
	}

	// Pre-populate cached image with old mtime.
	finalPath := filepath.Join(imagesDir, imgName)
	if err := os.WriteFile(finalPath, []byte("cached-ext4"), 0444); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(finalPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	res, err := builder.Ensure(context.Background(), req)
	if err != nil {
		t.Fatalf("Ensure cache hit: %v", err)
	}
	if !res.CacheHit || res.Image != imgName || res.Path != finalPath {
		t.Fatalf("unexpected cache-hit result: %+v", res)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("expected zero command calls on cache hit, got %d: %+v", len(runner.calls), runner.calls)
	}
	info, err := os.Stat(finalPath)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().After(oldTime) {
		t.Errorf("expected cache hit to refresh mtime: old=%v new=%v", oldTime, info.ModTime())
	}
}

func TestBuilderEnsure_MissOverlayPackAndSingleFlight(t *testing.T) {
	harness, caFile := setupTestHarness(t, true, true)
	imagesDir := t.TempDir()
	ctxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ctxDir, "Dockerfile"), []byte("FROM golang:1.26-bookworm\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Plant an old unused cached image and an active image to verify LRU pruning.
	oldUnused := filepath.Join(imagesDir, "old-unused-0123456789abcdef.ext4")
	activeImg := "active-vm-0123456789abcdef.ext4"
	activePath := filepath.Join(imagesDir, activeImg)
	for _, p := range []string{oldUnused, activePath} {
		if err := os.WriteFile(p, []byte("old"), 0444); err != nil {
			t.Fatal(err)
		}
		ts := time.Now().Add(-3 * time.Hour)
		_ = os.Chtimes(p, ts, ts)
	}

	buildStarted := make(chan struct{})
	releaseBuild := make(chan struct{})
	var inspectedStage bool
	var gotBuildArgs []string
	runner := &mockRunner{
		onBuild: func(args []string) error {
			gotBuildArgs = append([]string(nil), args...)
			close(buildStarted)
			<-releaseBuild
			return nil
		},
		onMkfs: func(args []string, stageRoot, outFile string) error {
			// Verify -N <inodes> flag is passed with at least minImageInodes.
			nIdx := slices.Index(args, "-N")
			if nIdx < 0 || nIdx+1 >= len(args) {
				return errors.New("mkfs.ext4 missing -N inode flag")
			}
			inodes, err := strconv.ParseInt(args[nIdx+1], 10, 64)
			if err != nil || inodes < minImageInodes {
				return errors.New("mkfs.ext4 inode count below minimum")
			}
			// Verify temp ext4 file was pre-truncated to >= 512 MiB.
			info, err := os.Stat(outFile)
			if err != nil {
				return err
			}
			if info.Size() < 512<<20 {
				return errors.New("ext4 file smaller than 512 MiB")
			}
			// Verify overlay contents in stageRoot.
			for _, rel := range []string{
				"init",
				"usr/bin/agy",
				"usr/bin/opencode",
				"usr/bin/openspec",
				"usr/bin/termshot",
				"usr/bin/busybox",
				"usr/share/hatchery/openspec-skills/openspec-propose/SKILL.md",
				"etc/hatchery/image.env",
				"etc/resolv.conf",
				"etc/ssl/certs/ca-certificates.crt",
			} {
				if _, err := os.Stat(filepath.Join(stageRoot, filepath.FromSlash(rel))); err != nil {
					return err
				}
			}
			inspectedStage = true
			return nil
		},
	}

	builder := &Builder{
		ImagesDir:       imagesDir,
		HarnessDir:      harness,
		CABundlePath:    caFile,
		DockerBuilder:   "hatchery-builder",
		TargetFreeBytes: 16 << 30,
		FreeSpaceFn: func(string) (uint64, error) {
			if _, err := os.Stat(oldUnused); errors.Is(err, os.ErrNotExist) {
				return 20 << 30, nil
			}
			return 10 << 30, nil
		},
		ActiveImages: func() map[string]struct{} {
			return map[string]struct{}{activeImg: {}}
		},
		Runner: runner,
	}
	req := BuildRequest{
		ContextDir: ctxDir,
		Dockerfile: "Dockerfile",
		Repo:       "sachin/hatchery",
		BuildArgs:  map[string]string{"VERSION": "1.0"},
	}

	type outcome struct {
		res BuildResult
		err error
	}
	ch1 := make(chan outcome, 1)
	ch2 := make(chan outcome, 1)
	go func() {
		r, err := builder.Ensure(context.Background(), req)
		ch1 <- outcome{r, err}
	}()
	<-buildStarted
	go func() {
		r, err := builder.Ensure(context.Background(), req)
		ch2 <- outcome{r, err}
	}()
	// Give second goroutine time to block on the single-flight lock.
	time.Sleep(30 * time.Millisecond)
	close(releaseBuild)

	o1, o2 := <-ch1, <-ch2
	if o1.err != nil || o2.err != nil {
		t.Fatalf("Ensure errors: o1=%v o2=%v", o1.err, o2.err)
	}
	if o1.res.Image != o2.res.Image {
		t.Fatalf("mismatched images: %q vs %q", o1.res.Image, o2.res.Image)
	}
	if o1.res.CacheHit == o2.res.CacheHit {
		t.Fatalf("expected one miss and one hit, got o1=%v o2=%v", o1.res.CacheHit, o2.res.CacheHit)
	}
	if !inspectedStage {
		t.Fatal("mkfs.ext4 stage inspection did not run")
	}
	if !slices.Contains(gotBuildArgs, "buildx") || !slices.Contains(gotBuildArgs, "--builder") || !slices.Contains(gotBuildArgs, "hatchery-builder") || !slices.Contains(gotBuildArgs, "--load") {
		t.Fatalf("expected buildx --builder hatchery-builder --load in args, got %v", gotBuildArgs)
	}
	if runner.count("docker", "buildx") != 1 || runner.count("mkfs.ext4", "") != 1 {
		t.Fatalf("expected single docker buildx and mkfs.ext4, calls=%+v", runner.calls)
	}
	if runner.count("docker", "rm") != 1 || runner.count("docker", "rmi") != 1 {
		t.Fatalf("expected cleanup docker rm + rmi, calls=%+v", runner.calls)
	}

	// Verify final image mode is 0444 and no leftover temp files exist.
	info, err := os.Stat(o1.res.Path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0444 {
		t.Errorf("final image perm = %04o, want 0444", info.Mode().Perm())
	}
	if _, err := os.Stat(oldUnused); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected oldUnused to be pruned, err=%v", err)
	}
	if _, err := os.Stat(activePath); err != nil {
		t.Errorf("expected active VM image to be preserved, err=%v", err)
	}
	entries, _ := os.ReadDir(imagesDir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Errorf("leftover temp entry in imagesDir: %s", e.Name())
		}
	}
}

func TestBuilderEnsure_CleansTempFileOnMkfsError(t *testing.T) {
	harness, caFile := setupTestHarness(t, false, false)
	imagesDir := t.TempDir()
	ctxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ctxDir, "Dockerfile"), []byte("FROM scratch\n"), 0644); err != nil {
		t.Fatal(err)
	}

	runner := &mockRunner{
		onMkfs: func(_ []string, _, _ string) error {
			return errors.New("mkfs failed")
		},
	}
	builder := &Builder{
		ImagesDir:    imagesDir,
		HarnessDir:   harness,
		CABundlePath: caFile,
		Runner:       runner,
	}
	_, err := builder.Ensure(context.Background(), BuildRequest{
		ContextDir: ctxDir,
		Dockerfile: "Dockerfile",
		Repo:       "sachin/hatchery",
	})
	if err == nil {
		t.Fatal("expected error when mkfs fails")
	}
	entries, _ := os.ReadDir(imagesDir)
	if len(entries) != 0 {
		t.Fatalf("expected clean imagesDir after error, found %d entries", len(entries))
	}
}

func TestDockerfileCopyParsingAndHashing(t *testing.T) {
	harness, caFile := setupTestHarness(t, false, false)
	ctxDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ctxDir, "src", "pkg"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ctxDir, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctxDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctxDir, "src", "pkg", "a.go"), []byte("package pkg\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctxDir, "space file.txt"), []byte("sp"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.go", filepath.Join(ctxDir, "src", "pkg", "link.go")); err != nil {
		t.Fatal(err)
	}

	df := strings.Join([]string{
		"# escape=`",
		"FROM golang:1.26-bookworm",
		"ARG SUBDIR=src",
		"COPY --chmod=0644 `",
		"  $SUBDIR/**/*.go `",
		"  /app/",
		`COPY ["space file.txt", "/app/space file.txt"]`,
		"COPY <<EOF /etc/heredoc.txt",
		"COPY ignored_inside_heredoc /dst",
		"EOF",
		"COPY . /workspace",
		"COPY missing-pattern-*.xyz /tmp/",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(ctxDir, "Dockerfile"), []byte(df), 0644); err != nil {
		t.Fatal(err)
	}

	builder := &Builder{ImagesDir: t.TempDir(), HarnessDir: harness, CABundlePath: caFile}
	req := BuildRequest{ContextDir: ctxDir, Dockerfile: "Dockerfile", Repo: "sachin/hatchery"}
	img1, err := builder.ComputeImageName(req)
	if err != nil {
		t.Fatalf("ComputeImageName: %v", err)
	}

	// Mutating .git/HEAD must NOT invalidate COPY . hash.
	if err := os.WriteFile(filepath.Join(ctxDir, ".git", "HEAD"), []byte("ref: refs/heads/other\n"), 0644); err != nil {
		t.Fatal(err)
	}
	img2, err := builder.ComputeImageName(req)
	if err != nil || img2 != img1 {
		t.Fatalf("expected .git change to not alter hash: %q vs %q (err=%v)", img2, img1, err)
	}

	// Mutating src/pkg/a.go MUST change hash.
	if err := os.WriteFile(filepath.Join(ctxDir, "src", "pkg", "a.go"), []byte("package pkg // v2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	img3, err := builder.ComputeImageName(req)
	if err != nil || img3 == img1 {
		t.Fatalf("expected src/pkg/a.go change to alter hash: %q (err=%v)", img3, err)
	}

	// COPY escaping context directory fails closed.
	if err := os.WriteFile(filepath.Join(ctxDir, "Bad.Dockerfile"), []byte("FROM scratch\nCOPY ../secret /dst\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := builder.ComputeImageName(BuildRequest{
		ContextDir: ctxDir, Dockerfile: "Bad.Dockerfile", Repo: "sachin/hatchery",
	}); err == nil {
		t.Error("expected error for COPY ../secret")
	}

	// Regression (F3): symlink pointing outside context must NOT be traversed during hashing.
	outsideDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(outsideDir, "host-secret.txt"), []byte("secret"), 0644)
	_ = os.Symlink(outsideDir, filepath.Join(ctxDir, "escape-link"))
	_ = os.WriteFile(filepath.Join(ctxDir, "SymlinkEscape.Dockerfile"), []byte("FROM scratch\nCOPY escape-link/host-secret.txt /dst\n"), 0644)
	if _, err := builder.ComputeImageName(BuildRequest{
		ContextDir: ctxDir, Dockerfile: "SymlinkEscape.Dockerfile", Repo: "sachin/hatchery",
	}); err == nil {
		t.Error("expected error for COPY traversing symlink outside build context")
	}

	// Regression (F4): bash here-string <<< must NOT trigger heredoc mode; ENV, ${VAR:-default}, and RUN --mount=type=bind must hash inputs.
	hsCtx := t.TempDir()
	_ = os.MkdirAll(filepath.Join(hsCtx, "cfg"), 0755)
	_ = os.WriteFile(filepath.Join(hsCtx, "go.mod"), []byte("module a\n"), 0644)
	_ = os.WriteFile(filepath.Join(hsCtx, "cfg", "app.yaml"), []byte("v: 1\n"), 0644)
	_ = os.WriteFile(filepath.Join(hsCtx, "bind.txt"), []byte("b1\n"), 0644)
	hsDF := strings.Join([]string{
		"FROM golang:1.26-bookworm",
		`ENV CFG_DIR=cfg`,
		`RUN grep a <<< "$CFG_DIR"`,
		`COPY ${CFG_DIR:-other}/app.yaml /etc/app.yaml`,
		`COPY go.mod /src/go.mod`,
		`RUN --mount=type=bind,source=bind.txt,target=/tmp/bind.txt cat /tmp/bind.txt`,
	}, "\n") + "\n"
	_ = os.WriteFile(filepath.Join(hsCtx, "Dockerfile"), []byte(hsDF), 0644)

	hsReq := BuildRequest{ContextDir: hsCtx, Dockerfile: "Dockerfile", Repo: "sachin/hatchery"}
	hs1, err := builder.ComputeImageName(hsReq)
	if err != nil {
		t.Fatalf("here-string dockerfile hash: %v", err)
	}
	_ = os.WriteFile(filepath.Join(hsCtx, "go.mod"), []byte("module b\n"), 0644)
	hs2, err := builder.ComputeImageName(hsReq)
	if err != nil || hs2 == hs1 {
		t.Fatalf("expected go.mod after <<< here-string to invalidate cache key: %q vs %q (err=%v)", hs2, hs1, err)
	}
	_ = os.WriteFile(filepath.Join(hsCtx, "cfg", "app.yaml"), []byte("v: 2\n"), 0644)
	hs3, err := builder.ComputeImageName(hsReq)
	if err != nil || hs3 == hs2 {
		t.Fatalf("expected ENV/${VAR:-default} COPY source to invalidate cache key: %q vs %q (err=%v)", hs3, hs2, err)
	}
	_ = os.WriteFile(filepath.Join(hsCtx, "bind.txt"), []byte("b2\n"), 0644)
	hs4, err := builder.ComputeImageName(hsReq)
	if err != nil || hs4 == hs3 {
		t.Fatalf("expected RUN --mount=type=bind source to invalidate cache key: %q vs %q (err=%v)", hs4, hs3, err)
	}
}

func TestExecRunnerAndBuilderErrorPaths(t *testing.T) {
	er := ExecRunner{}
	out, err := er.Run(context.Background(), "/bin/sh", "-c", "printf hello")
	if err != nil || string(out) != "hello" {
		t.Fatalf("ExecRunner.Run: out=%q err=%v", out, err)
	}
	if _, err := er.Run(context.Background(), "/bin/sh", "-c", "echo boom >&2; exit 2"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected stderr in error, got: %v", err)
	}

	harness, caFile := setupTestHarness(t, false, false)
	ctxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ctxDir, "Dockerfile"), []byte("FROM scratch\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Validation errors.
	b := &Builder{ImagesDir: t.TempDir(), HarnessDir: harness, CABundlePath: caFile, Runner: &mockRunner{envJSON: "null"}}
	if _, err := b.Ensure(context.Background(), BuildRequest{ContextDir: ctxDir, Dockerfile: "Dockerfile"}); err == nil {
		t.Error("expected error for empty repo")
	}
	if _, err := (&Builder{HarnessDir: harness}).Ensure(context.Background(), BuildRequest{
		ContextDir: ctxDir, Dockerfile: "Dockerfile", Repo: "sachin/hatchery",
	}); err == nil {
		t.Error("expected error for empty ImagesDir")
	}

	// Symlinked Dockerfile escaping contextDir must fail closed.
	outside := filepath.Join(t.TempDir(), "Outside.Dockerfile")
	_ = os.WriteFile(outside, []byte("FROM scratch\n"), 0644)
	_ = os.Symlink(outside, filepath.Join(ctxDir, "Link.Dockerfile"))
	if _, err := b.ComputeImageName(BuildRequest{
		ContextDir: ctxDir, Dockerfile: "Link.Dockerfile", Repo: "sachin/hatchery",
	}); err == nil {
		t.Error("expected error for symlinked Dockerfile escaping context")
	}

	// Canceled context fails before building.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.Ensure(canceled, BuildRequest{
		ContextDir: ctxDir, Dockerfile: "Dockerfile", Repo: "sachin/hatchery",
	}); !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}

	// Null docker inspect Env succeeds cleanly.
	res, err := b.Ensure(context.Background(), BuildRequest{
		ContextDir: ctxDir, Dockerfile: "Dockerfile", Repo: "sachin/hatchery",
	})
	if err != nil || res.CacheHit {
		t.Fatalf("null env build: res=%+v err=%v", res, err)
	}

	// Bad docker inspect JSON fails.
	bBadEnv := &Builder{ImagesDir: t.TempDir(), HarnessDir: harness, CABundlePath: caFile, Runner: &mockRunner{envJSON: "not-json"}}
	if _, err := bBadEnv.Ensure(context.Background(), BuildRequest{
		ContextDir: ctxDir, Dockerfile: "Dockerfile", Repo: "sachin/hatchery",
	}); err == nil {
		t.Error("expected error for invalid inspect JSON")
	}

	// Regression (F5): insufficient space after pruning fails fast with ErrInsufficientSpace and zero docker calls.
	noSpaceRunner := &mockRunner{}
	bNoSpace := &Builder{
		ImagesDir:       t.TempDir(),
		HarnessDir:      harness,
		CABundlePath:    caFile,
		TargetFreeBytes: 16 << 30,
		FreeSpaceFn:     func(string) (uint64, error) { return 4 << 30, nil },
		Runner:          noSpaceRunner,
	}
	if _, err := bNoSpace.Ensure(context.Background(), BuildRequest{
		ContextDir: ctxDir, Dockerfile: "Dockerfile", Repo: "sachin/hatchery",
	}); !errors.Is(err, ErrInsufficientSpace) {
		t.Fatalf("expected ErrInsufficientSpace, got %v", err)
	}
	if len(noSpaceRunner.calls) != 0 {
		t.Fatalf("expected zero docker calls when disk space is insufficient, got %+v", noSpaceRunner.calls)
	}
}

func TestBuilder_ComputeImageName_InvalidatesOnOptionalCLITools(t *testing.T) {
	harness, caFile := setupTestHarness(t, false, false)
	ctxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ctxDir, "Dockerfile"), []byte("FROM scratch\n"), 0644); err != nil {
		t.Fatal(err)
	}
	b := &Builder{ImagesDir: t.TempDir(), HarnessDir: harness, CABundlePath: caFile}
	req := BuildRequest{ContextDir: ctxDir, Dockerfile: "Dockerfile", Repo: "sachin/hatchery"}

	base, err := b.ComputeImageName(req)
	if err != nil {
		t.Fatalf("ComputeImageName base: %v", err)
	}
	prev := base
	for _, tool := range []string{"shellcheck", "rg", "jq"} {
		if err := os.WriteFile(filepath.Join(harness, tool), []byte("v1-"+tool), 0755); err != nil {
			t.Fatal(err)
		}
		next, err := b.ComputeImageName(req)
		if err != nil {
			t.Fatalf("ComputeImageName after adding %s: %v", tool, err)
		}
		if next == prev {
			t.Errorf("image name did not change after adding optional harness binary %s (%s)", tool, next)
		}
		prev = next
	}

	if err := os.MkdirAll(filepath.Join(harness, "codegraph", "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(harness, "codegraph", "bin", "codegraph"), []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	nextCG, err := b.ComputeImageName(req)
	if err != nil {
		t.Fatalf("ComputeImageName after adding codegraph: %v", err)
	}
	if nextCG == prev {
		t.Errorf("image name did not change after adding codegraph harness dir (%s)", nextCG)
	}
}
