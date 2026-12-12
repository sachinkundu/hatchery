//go:build linux

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hatchery/internal/microvm"
	"hatchery/internal/rootfs"
)

type stubRootfsRunner struct {
	buildCalls int
}

func (r *stubRootfsRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	if name == "docker" && len(args) > 0 {
		switch args[0] {
		case "build":
			r.buildCalls++
			return []byte("ok\n"), nil
		case "image":
			return []byte(`["PATH=/usr/local/go/bin:/usr/bin"]`), nil
		case "create":
			return []byte("ctr-123\n"), nil
		}
	}
	return nil, nil
}

func (r *stubRootfsRunner) RunToWriter(_ context.Context, stdout io.Writer, _ string, _ ...string) error {
	tw := tar.NewWriter(stdout)
	_ = tw.WriteHeader(&tar.Header{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0755})
	_ = tw.WriteHeader(&tar.Header{Name: "etc/passwd", Typeflag: tar.TypeReg, Mode: 0644, Size: 30})
	_, _ = tw.Write([]byte("root:x:0:0:root:/root:/bin/sh\n"))
	return tw.Close()
}

func writeTestWorkspaceTarGz(t *testing.T, jobID string, files map[string]string) {
	t.Helper()
	jobDir := filepath.Join(jobsDir, jobID)
	if err := os.MkdirAll(jobDir, 0700); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(jobDir, "workspace.tar.gz")
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for name, content := range files {
		hdr := &tar.Header{
			Name:     name,
			Typeflag: tar.TypeReg,
			Mode:     0644,
			Size:     int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
}

func setupRunnerHarnessAndCA(t *testing.T) (string, string) {
	t.Helper()
	hDir := harnessPath()
	if err := os.MkdirAll(hDir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, bin := range []string{"init", "agy", "opencode", "openspec", "termshot"} {
		if err := os.WriteFile(filepath.Join(hDir, bin), []byte("bin-"+bin), 0755); err != nil {
			t.Fatal(err)
		}
	}
	caFile := filepath.Join(stateDir, "ca-certificates.crt")
	if err := os.WriteFile(caFile, []byte("test-ca\n"), 0644); err != nil {
		t.Fatal(err)
	}
	return hDir, caFile
}

func TestEnsureImageEndpoint(t *testing.T) {
	setupRunnerDirs(t)
	hDir, caFile := setupRunnerHarnessAndCA(t)

	runner := &stubRootfsRunner{}
	srv := &jobServer{
		checkSpaceFn: func() error { return nil },
		slots: [runnerSlotCapacity]*activeSlot{
			0: {slot: 0, jobID: testJobID1, tenantEnv: microvm.TenantEnvProd, image: "active-running-0123456789abcdef.ext4"},
			2: {slot: 2, jobID: testJobID2, tenantEnv: microvm.TenantEnvStaging, image: "active-staging-fedcba9876543210.ext4"},
		},
		imageBuilder: &rootfs.Builder{
			ImagesDir:    imagesPath(),
			HarnessDir:   hDir,
			CABundlePath: caFile,
			Runner:       runner,
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /images/ensure", srv.ensureImage)

	// Verify activeImageMap reflects all active VM slot images plus pinned images.
	active := srv.activeImageMap()
	for _, wantPinned := range []string{
		"active-running-0123456789abcdef.ext4",
		"active-staging-fedcba9876543210.ext4",
		pinnedIOSPlanningImage,
	} {
		if _, ok := active[wantPinned]; !ok {
			t.Fatalf("activeImageMap missing %q: %+v", wantPinned, active)
		}
	}

	// 1. Explicit Dockerfile builds on miss, then hits cache on second call.
	writeTestWorkspaceTarGz(t, testJobID1, map[string]string{
		"deploy/ci.Dockerfile": "FROM golang:1.26-bookworm\n",
	})
	body := `{"job_id":"` + testJobID1 + `","repo":"sachin/hatchery","dockerfile":"deploy/ci.Dockerfile"}`
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/images/ensure", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("explicit dockerfile status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var resp1 ensureImageResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp1); err != nil {
		t.Fatal(err)
	}
	if !microvm.ValidImageName(resp1.Image) || !strings.HasPrefix(resp1.Image, "sachin-hatchery-") || resp1.CacheHit {
		t.Fatalf("unexpected first response: %+v", resp1)
	}
	if runner.buildCalls != 1 {
		t.Fatalf("buildCalls = %d, want 1", runner.buildCalls)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/images/ensure", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("cache hit status = %d, want 200", rec.Code)
	}
	var resp2 ensureImageResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp2); err != nil {
		t.Fatal(err)
	}
	if resp2.Image != resp1.Image || !resp2.CacheHit {
		t.Fatalf("expected cache hit with same image: got %+v vs %+v", resp2, resp1)
	}
	if runner.buildCalls != 1 {
		t.Fatalf("expected no extra docker build on cache hit, got %d", runner.buildCalls)
	}

	// 2. Auto-detect .hatchery/Dockerfile when dockerfile is empty.
	writeTestWorkspaceTarGz(t, testJobID2, map[string]string{
		".hatchery/Dockerfile": "FROM debian:bookworm-slim\n",
	})
	autoBody := `{"job_id":"` + testJobID2 + `","repo":"sachin/demo"}`
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/images/ensure", strings.NewReader(autoBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("auto-detect status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var respAuto ensureImageResponse
	if err := json.NewDecoder(rec.Body).Decode(&respAuto); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(respAuto.Image, "sachin-demo-") || !microvm.ValidImageName(respAuto.Image) {
		t.Fatalf("unexpected auto-detect response: %+v", respAuto)
	}

	// 3. Omitted dockerfile with no .hatchery/Dockerfile returns 200 {"image":"","cache_hit":false}.
	writeTestWorkspaceTarGz(t, testJobIDDone, map[string]string{
		"README.md": "hello\n",
	})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/images/ensure", strings.NewReader(`{"job_id":"`+testJobIDDone+`","repo":"sachin/hatchery"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("missing default dockerfile status = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var respEmpty ensureImageResponse
	if err := json.NewDecoder(rec.Body).Decode(&respEmpty); err != nil {
		t.Fatal(err)
	}
	if respEmpty.Image != "" || respEmpty.CacheHit {
		t.Fatalf("expected empty image response, got %+v", respEmpty)
	}

	// Explicit missing dockerfile fails closed with 400 (prevents silent fallback to minimal rootfs).
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/images/ensure", strings.NewReader(`{"job_id":"`+testJobIDDone+`","repo":"sachin/hatchery","dockerfile":"deploy/missing.Dockerfile"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing explicit dockerfile status = %d (%s), want 400", rec.Code, rec.Body.String())
	}

	// Insufficient storage returns 507.
	srvLowDisk := &jobServer{checkSpaceFn: func() error { return errDiskSpace }}
	rec = httptest.NewRecorder()
	srvLowDisk.ensureImage(rec, httptest.NewRequest(http.MethodPost, "/images/ensure", strings.NewReader(`{"job_id":"`+testJobID1+`","repo":"sachin/hatchery"}`)))
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("low disk status = %d, want 507", rec.Code)
	}

	// 4. Path traversal and malformed requests rejected with 400.
	badRequests := []string{
		`{"job_id":"` + testJobID1 + `","repo":"sachin/hatchery","dockerfile":"../etc/passwd"}`,
		`{"job_id":"` + testJobID1 + `","repo":"sachin/hatchery","dockerfile":"/etc/passwd"}`,
		`{"job_id":"` + testJobID1 + `","repo":"sachin/hatchery","dockerfile":"a\\b"}`,
		`{"job_id":"bad-id","repo":"sachin/hatchery"}`,
		`{"job_id":"` + testJobID1 + `","repo":""}`,
		`{"job_id":"` + testJobID1 + `","repo":"sachin/hatchery","unknown":true}`,
	}
	for _, payload := range badRequests {
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/images/ensure", strings.NewReader(payload)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("payload %s -> status %d, want 400", payload, rec.Code)
		}
	}

	// 5. Missing workspace.tar.gz returns 404.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/images/ensure", strings.NewReader(`{"job_id":"`+testJobIDOrphan+`","repo":"sachin/hatchery"}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing archive status = %d, want 404", rec.Code)
	}
}

func TestRunBuildImageCLI(t *testing.T) {
	setupRunnerDirs(t)
	hDir, caFile := setupRunnerHarnessAndCA(t)

	ctxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ctxDir, "Dockerfile"), []byte("FROM scratch\n"), 0644); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	runner := &stubRootfsRunner{}
	args := []string{
		"--build-image",
		"--context", ctxDir,
		"--dockerfile", "Dockerfile",
		"--repo", "sachin/hatchery",
		"--harness-dir", hDir,
		"--images-dir", imagesPath(),
		"--ca-bundle", caFile,
		"--build-arg", "GO_VERSION=1.26",
	}
	if !hasBuildImageFlag(args) {
		t.Fatal("hasBuildImageFlag returned false")
	}
	enoughSpace := func(string) (uint64, error) { return 64 << 30, nil }
	if err := runBuildImageCLI(context.Background(), args, &stdout, runner, enoughSpace); err != nil {
		t.Fatalf("runBuildImageCLI: %v", err)
	}
	var res rootfs.BuildResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("decode CLI output %q: %v", stdout.String(), err)
	}
	if !microvm.ValidImageName(res.Image) || res.CacheHit {
		t.Fatalf("unexpected CLI result: %+v", res)
	}

	// Verify low disk space fails closed before invoking a new build.
	lowSpace := func(string) (uint64, error) { return 4 << 30, nil }
	if err := os.WriteFile(filepath.Join(ctxDir, "Dockerfile"), []byte("FROM scratch\nLABEL v=2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := runBuildImageCLI(context.Background(), args, &bytes.Buffer{}, runner, lowSpace); !errors.Is(err, rootfs.ErrInsufficientSpace) {
		t.Fatalf("low-space runBuildImageCLI err = %v, want rootfs.ErrInsufficientSpace", err)
	}
}

func TestActiveImageMapPinsIOSPlanningImageFromLRU(t *testing.T) {
	setupRunnerDirs(t)
	hDir, caFile := setupRunnerHarnessAndCA(t)

	srv := &jobServer{}
	idleActive := srv.activeImageMap()
	if _, ok := idleActive[pinnedIOSPlanningImage]; !ok {
		t.Fatalf("idle activeImageMap missing %s: %+v", pinnedIOSPlanningImage, idleActive)
	}

	srv.slots[1] = &activeSlot{slot: 1, jobID: testJobID1, tenantEnv: microvm.TenantEnvProd, image: "active-running-0123456789abcdef.ext4"}
	busyActive := srv.activeImageMap()
	if _, ok := busyActive[pinnedIOSPlanningImage]; !ok {
		t.Fatalf("busy activeImageMap missing %s: %+v", pinnedIOSPlanningImage, busyActive)
	}
	if _, ok := busyActive["active-running-0123456789abcdef.ext4"]; !ok {
		t.Fatalf("busy activeImageMap missing running image: %+v", busyActive)
	}

	// Make ios-planning.ext4 the oldest cached image and verify LRU eviction skips it
	// while evicting older unpinned project images.
	imgDir := imagesPath()
	if err := os.MkdirAll(imgDir, 0700); err != nil {
		t.Fatal(err)
	}
	pinnedPath := filepath.Join(imgDir, pinnedIOSPlanningImage)
	evictPath := filepath.Join(imgDir, "old-project-0123456789abcdef.ext4")
	if err := os.WriteFile(pinnedPath, []byte("pinned-ios-planning"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(evictPath, []byte("evictable-project"), 0600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-24 * time.Hour)
	newerTime := time.Now().Add(-12 * time.Hour)
	if err := os.Chtimes(pinnedPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(evictPath, newerTime, newerTime); err != nil {
		t.Fatal(err)
	}

	freeSpaceFn := func(string) (uint64, error) {
		if _, err := os.Stat(evictPath); err == nil {
			return 1 << 30, nil // below TargetFreeBytes until unpinned image is evicted
		}
		return 64 << 30, nil
	}
	ctxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(ctxDir, "Dockerfile"), []byte("FROM scratch\n"), 0644); err != nil {
		t.Fatal(err)
	}
	builder := &rootfs.Builder{
		ImagesDir:       imgDir,
		HarnessDir:      hDir,
		CABundlePath:    caFile,
		TargetFreeBytes: 16 << 30,
		FreeSpaceFn:     freeSpaceFn,
		ActiveImages:    srv.activeImageMap,
		Runner:          &stubRootfsRunner{},
	}
	if _, err := builder.Ensure(context.Background(), rootfs.BuildRequest{
		ContextDir: ctxDir,
		Dockerfile: "Dockerfile",
		Repo:       "sachin/newapp",
	}); err != nil {
		t.Fatalf("builder.Ensure: %v", err)
	}

	if _, err := os.Stat(pinnedPath); err != nil {
		t.Fatalf("expected %s to be protected from LRU eviction: %v", pinnedIOSPlanningImage, err)
	}
	if _, err := os.Stat(evictPath); !os.IsNotExist(err) {
		t.Fatalf("expected unpinned image to be evicted, got err=%v", err)
	}

	// Even when free space remains permanently low, direct LRU pruning must never evict ios-planning.ext4.
	alwaysLow := func(string) (uint64, error) { return 1 << 30, nil }
	if _, err := rootfs.PruneLRU(imgDir, 16<<30, alwaysLow, srv.activeImageMap()); err != nil {
		t.Fatalf("PruneLRU: %v", err)
	}
	if _, err := os.Stat(pinnedPath); err != nil {
		t.Fatalf("expected %s to survive permanent low-space LRU pruning: %v", pinnedIOSPlanningImage, err)
	}
}
