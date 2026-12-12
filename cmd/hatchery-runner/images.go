//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"hatchery/internal/microvm"
	"hatchery/internal/rootfs"
)

const (
	ensureImageWriteTimeout  = 20 * time.Minute
	maxWorkspaceExtractBytes = 1 << 30
	defaultProjectDockerfile = ".hatchery/Dockerfile"
	pinnedIOSPlanningImage   = "ios-planning.ext4"
)

type ensureImageRequest struct {
	JobID      string            `json:"job_id"`
	Repo       string            `json:"repo"`
	Dockerfile string            `json:"dockerfile,omitempty"`
	BuildArgs  map[string]string `json:"build_args,omitempty"`
}

type ensureImageResponse struct {
	Image    string `json:"image"`
	CacheHit bool   `json:"cache_hit"`
}

func pinnedImagesMap() map[string]struct{} {
	return map[string]struct{}{
		pinnedIOSPlanningImage: {},
	}
}

func (s *jobServer) activeImageMap() map[string]struct{} {
	pinned := pinnedImagesMap()
	s.mu.Lock()
	for _, lease := range s.slots {
		if lease != nil && lease.image != "" {
			pinned[lease.image] = struct{}{}
		}
	}
	s.mu.Unlock()
	return pinned
}

func (s *jobServer) rootfsBuilder() *rootfs.Builder {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.imageBuilder == nil {
		s.imageBuilder = &rootfs.Builder{
			ImagesDir:       imagesPath(),
			HarnessDir:      harnessPath(),
			DockerBuilder:   strings.TrimSpace(os.Getenv("HATCHERY_DOCKER_BUILDER")),
			TargetFreeBytes: minimumFreeBytes + (4 << 30),
			FreeSpaceFn:     rootfs.FreeSpace,
			ActiveImages:    s.activeImageMap,
		}
	}
	return s.imageBuilder
}

func (s *jobServer) ensureImage(w http.ResponseWriter, r *http.Request) {
	req, cleanDF, ok := decodeEnsureImageRequest(w, r)
	if !ok {
		return
	}

	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(ensureImageWriteTimeout))

	if err := s.checkEnsurePrerequisites(req.JobID); err != nil {
		writeEnsurePrecheckError(w, err)
		return
	}

	archivePath := filepath.Join(jobsDir, req.JobID, "workspace.tar.gz")
	if err := os.MkdirAll(imagesPath(), 0700); err != nil {
		log.Printf("ensure image mkdir images dir: %v", err)
		http.Error(w, "could not prepare image storage", http.StatusInternalServerError)
		return
	}

	ctxDir, err := os.MkdirTemp(imagesPath(), ".ctx-")
	if err != nil {
		log.Printf("ensure image mkdir temp context: %v", err)
		http.Error(w, "could not prepare build context", http.StatusInternalServerError)
		return
	}
	builder := s.rootfsBuilder()
	untrackCtx := builder.TrackTemp(ctxDir)
	defer func() {
		_ = os.RemoveAll(ctxDir)
		untrackCtx()
	}()

	if err := rootfs.ExtractTarGzFile(archivePath, ctxDir, maxWorkspaceExtractBytes); err != nil {
		log.Printf("ensure image extract workspace %s: %v", req.JobID, err)
		http.Error(w, "could not extract workspace archive", http.StatusBadRequest)
		return
	}

	dockerfileRel, found, err := resolveWorkspaceDockerfile(ctxDir, cleanDF)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !found {
		writeEnsureImageResponse(w, ensureImageResponse{Image: "", CacheHit: false})
		return
	}

	res, err := builder.Ensure(r.Context(), rootfs.BuildRequest{
		ContextDir: ctxDir,
		Dockerfile: dockerfileRel,
		Repo:       req.Repo,
		BuildArgs:  req.BuildArgs,
	})
	if err != nil {
		if errors.Is(err, rootfs.ErrInsufficientSpace) {
			http.Error(w, err.Error(), http.StatusInsufficientStorage)
			return
		}
		log.Printf("ensure image %s (%s): %v", req.Repo, dockerfileRel, err)
		http.Error(w, fmt.Sprintf("could not build rootfs image: %v", err), http.StatusInternalServerError)
		return
	}
	writeEnsureImageResponse(w, ensureImageResponse{Image: res.Image, CacheHit: res.CacheHit})
}

var errJobRunning = errors.New("workspace archive is still being written by a running job")

func (s *jobServer) checkEnsurePrerequisites(jobID string) error {
	s.mu.Lock()
	activeCount, _, _ := s.inspectSlotsLocked()
	s.mu.Unlock()
	if err := s.checkSpaceForActiveCount(activeCount); err != nil {
		return err
	}
	if result, err := s.lookup(jobID); err == nil && result.State == "running" {
		return errJobRunning
	}
	archivePath := filepath.Join(jobsDir, jobID, "workspace.tar.gz")
	info, err := os.Lstat(archivePath)
	if err != nil || !info.Mode().IsRegular() {
		return errWorkspace
	}
	return nil
}

func writeEnsurePrecheckError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errDiskSpace):
		http.Error(w, err.Error(), http.StatusInsufficientStorage)
	case errors.Is(err, errJobRunning):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, errWorkspace):
		http.Error(w, "workspace archive not found", http.StatusNotFound)
	default:
		log.Printf("ensure image precheck: %v", err)
		http.Error(w, "could not validate build prerequisites", http.StatusInternalServerError)
	}
}

func decodeEnsureImageRequest(w http.ResponseWriter, r *http.Request) (ensureImageRequest, string, bool) {
	body := http.MaxBytesReader(w, r.Body, microvm.MaxRequestBytes)
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()

	var req ensureImageRequest
	if err := decoder.Decode(&req); err != nil {
		http.Error(w, "invalid ensure-image request", http.StatusBadRequest)
		return ensureImageRequest{}, "", false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		http.Error(w, "expected a single ensure-image request", http.StatusBadRequest)
		return ensureImageRequest{}, "", false
	}
	if !microvm.ValidJobID(req.JobID) {
		http.Error(w, "invalid job ID", http.StatusBadRequest)
		return ensureImageRequest{}, "", false
	}
	if strings.TrimSpace(req.Repo) == "" {
		http.Error(w, "repo is required", http.StatusBadRequest)
		return ensureImageRequest{}, "", false
	}

	var cleanDF string
	if req.Dockerfile != "" {
		var err error
		cleanDF, err = rootfs.ValidateDockerfilePath(req.Dockerfile)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return ensureImageRequest{}, "", false
		}
	}
	return req, cleanDF, true
}

func resolveWorkspaceDockerfile(ctxDir, explicitDF string) (string, bool, error) {
	candidate := explicitDF
	if candidate == "" {
		candidate = defaultProjectDockerfile
	}
	evalCtx, err := filepath.EvalSymlinks(ctxDir)
	if err != nil {
		return "", false, fmt.Errorf("resolve build context: %w", err)
	}
	dfPath := filepath.Join(ctxDir, filepath.FromSlash(candidate))
	if _, err := os.Lstat(dfPath); errors.Is(err, os.ErrNotExist) {
		if explicitDF != "" {
			return "", false, fmt.Errorf("configured dockerfile %q not found in workspace", explicitDF)
		}
		return "", false, nil
	}
	evalDF, err := filepath.EvalSymlinks(dfPath)
	if errors.Is(err, os.ErrNotExist) {
		if explicitDF != "" {
			return "", false, fmt.Errorf("configured dockerfile %q not found in workspace", explicitDF)
		}
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("resolve dockerfile %q: %w", candidate, err)
	}
	if evalDF != evalCtx && !strings.HasPrefix(evalDF, evalCtx+string(filepath.Separator)) {
		return "", false, fmt.Errorf("dockerfile %q escapes workspace", candidate)
	}
	info, err := os.Stat(evalDF)
	if err != nil {
		return "", false, fmt.Errorf("stat dockerfile %q: %w", candidate, err)
	}
	if !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("dockerfile %q is not a regular file", candidate)
	}
	return candidate, true, nil
}

func writeEnsureImageResponse(w http.ResponseWriter, resp ensureImageResponse) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Printf("write ensure-image response: %v", err)
	}
}

type buildArgList map[string]string

func (b *buildArgList) String() string { return fmt.Sprintf("%v", map[string]string(*b)) }

func (b *buildArgList) Set(val string) error {
	k, v, ok := strings.Cut(val, "=")
	if !ok || strings.TrimSpace(k) == "" {
		return fmt.Errorf("invalid --build-arg %q (expected KEY=VALUE)", val)
	}
	if *b == nil {
		*b = make(map[string]string)
	}
	(*b)[k] = v
	return nil
}

func runBuildImageCLI(ctx context.Context, args []string, stdout io.Writer, runner rootfs.CommandRunner, freeSpaceFn func(string) (uint64, error)) error {
	fs := flag.NewFlagSet("hatchery-runner --build-image", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		buildFlag     bool
		contextDir    string
		dockerfile    string
		repo          string
		harness       string
		images        string
		caBundle      string
		dnsServer     string
		dockerBuilder string
		buildArgs     buildArgList
	)
	fs.BoolVar(&buildFlag, "build-image", false, "build or warm a cached project rootfs image")
	fs.StringVar(&contextDir, "context", ".", "build context directory")
	fs.StringVar(&dockerfile, "dockerfile", defaultProjectDockerfile, "relative path to Dockerfile inside context")
	fs.StringVar(&repo, "repo", "", "repository name (e.g. sachin/hatchery)")
	fs.StringVar(&harness, "harness-dir", harnessPath(), "directory containing Hatchery guest harness binaries")
	fs.StringVar(&images, "images-dir", imagesPath(), "directory storing cached ext4 rootfs images")
	fs.StringVar(&caBundle, "ca-bundle", rootfs.DefaultCABundlePath, "host CA bundle path")
	fs.StringVar(&dnsServer, "dns-server", rootfs.DefaultDNSServer, "guest DNS resolver IP")
	fs.StringVar(&dockerBuilder, "docker-builder", strings.TrimSpace(os.Getenv("HATCHERY_DOCKER_BUILDER")), "optional Buildx builder name for isolated docker buildx build --load")
	fs.Var(&buildArgs, "build-arg", "Docker build argument (KEY=VALUE, repeatable)")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if !buildFlag {
		return errors.New("expected --build-image flag")
	}

	if freeSpaceFn == nil {
		freeSpaceFn = rootfs.FreeSpace
	}
	builder := &rootfs.Builder{
		ImagesDir:       images,
		HarnessDir:      harness,
		CABundlePath:    caBundle,
		DNSServer:       dnsServer,
		DockerBuilder:   dockerBuilder,
		TargetFreeBytes: minimumFreeBytes + (4 << 30),
		FreeSpaceFn:     freeSpaceFn,
		ActiveImages:    pinnedImagesMap,
		Runner:          runner,
	}
	res, err := builder.Ensure(ctx, rootfs.BuildRequest{
		ContextDir: contextDir,
		Dockerfile: dockerfile,
		Repo:       repo,
		BuildArgs:  buildArgs,
	})
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(res)
}
