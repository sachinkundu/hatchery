package rootfs

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"hatchery/internal/microvm"
)

const (
	// SchemaVersion versions the content-addressed rootfs image schema.
	SchemaVersion = "hatchery-rootfs-v2"

	maxSlugLen       = 111 // 111 + 1 ('-') + 16 (hash16) == 128, matching microvm.ValidImageName
	minImageSizeMiB  = 512
	maxImageSizeMiB  = 16384
	minImageInodes   = 16384
	inodeTableBytes  = 256
	staleTempAge     = 2 * time.Hour
	cleanupTimeout   = 30 * time.Second
	maxStderrCapture = 8 << 10
)

// CommandRunner abstracts external command execution (docker, mkfs.ext4) for unit testing.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
	RunToWriter(ctx context.Context, stdout io.Writer, name string, args ...string) error
}

// ExecRunner executes commands on the local host via os/exec.
type ExecRunner struct{}

// Run executes name with args and returns stdout, wrapping bounded stderr on error.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	var stdout bytes.Buffer
	err := (ExecRunner{}).RunToWriter(ctx, &stdout, name, args...)
	if err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}

// RunToWriter streams stdout of name directly to stdout without buffering in memory.
func (ExecRunner) RunToWriter(ctx context.Context, stdout io.Writer, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // runner invokes configured docker/mkfs.ext4 binaries with validated args
	cmd.Stdout = stdout
	stderr := &boundedBuffer{limit: maxStderrCapture}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("%s %s: %w: %s", name, firstArg(args), err, msg)
		}
		return fmt.Errorf("%s %s: %w", name, firstArg(args), err)
	}
	return nil
}

func firstArg(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

type boundedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		b.buf.Write(p[:min(len(p), remaining)])
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string { return b.buf.String() }

// BuildRequest describes a content-addressed project rootfs build.
type BuildRequest struct {
	ContextDir string
	Dockerfile string
	Repo       string
	BuildArgs  map[string]string
}

// BuildResult reports the cached or newly built rootfs image filename and path.
type BuildResult struct {
	Image    string `json:"image"`
	Path     string `json:"path,omitempty"`
	CacheHit bool   `json:"cache_hit"`
}

type imageLock struct {
	mu   sync.Mutex
	refs int
}

// Builder constructs, overlays, packs, and caches per-project Firecracker rootfs images.
type Builder struct {
	ImagesDir       string
	HarnessDir      string
	CABundlePath    string
	DNSServer       string
	DockerBin       string
	DockerBuilder   string
	MkfsExt4Bin     string
	TargetFreeBytes uint64
	FreeSpaceFn     func(string) (uint64, error)
	ActiveImages    func() map[string]struct{}
	Runner          CommandRunner

	mu          sync.Mutex
	locks       map[string]*imageLock
	activeTemps map[string]struct{}
	pruneMu     sync.Mutex
}

// SanitizeRepoSlug converts a repository name (e.g., "sachin/hatchery") into a
// lowercase slug safe for inclusion in "<slug>-<hash16>.ext4".
func SanitizeRepoSlug(repo string) string {
	lower := strings.ToLower(strings.TrimSpace(repo))
	// Collapse any ".." sequences before character normalization so ValidImageName never sees "..".
	for strings.Contains(lower, "..") {
		lower = strings.ReplaceAll(lower, "..", "-")
	}
	var b strings.Builder
	b.Grow(min(len(lower), maxSlugLen))
	var prev byte

	for i := range len(lower) {
		ch := normalizeSlugChar(lower[i])
		if ch == '-' && prev == '-' {
			continue
		}
		b.WriteByte(ch)
		prev = ch
	}

	slug := trimSlugPunctuation(b.String())
	if len(slug) > maxSlugLen {
		slug = trimSlugPunctuation(slug[:maxSlugLen])
	}
	if slug == "" {
		return "project"
	}
	return slug
}

func normalizeSlugChar(c byte) byte {
	isValid := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
	if isValid {
		return c
	}
	return '-'
}

func trimSlugPunctuation(s string) string {
	return strings.Trim(s, "._-")
}

// ValidateDockerfilePath checks that dockerfile is a clean, relative,
// traversal-free path valid under fs.ValidPath.
func ValidateDockerfilePath(dockerfile string) (string, error) {
	if dockerfile == "" {
		return "", errors.New("dockerfile path is required")
	}
	if strings.HasPrefix(dockerfile, "/") || strings.ContainsAny(dockerfile, "\\\x00") {
		return "", fmt.Errorf("invalid relative dockerfile path %q", dockerfile)
	}
	for seg := range strings.SplitSeq(dockerfile, "/") {
		if seg == ".." {
			return "", fmt.Errorf("dockerfile path must not contain traversal: %q", dockerfile)
		}
	}
	clean := path.Clean(dockerfile)
	if clean == "." || clean == "" || !fs.ValidPath(clean) {
		return "", fmt.Errorf("invalid dockerfile path %q", dockerfile)
	}
	return clean, nil
}

// ComputeImageName deterministically computes "<repo-slug>-<hash16>.ext4" from
// the schema version, Dockerfile bytes, build args, Hatchery harness digests,
// and local COPY/ADD context files.
func (b *Builder) ComputeImageName(req BuildRequest) (string, error) {
	imageName, _, err := b.resolveAndHash(req)
	return imageName, err
}

func (b *Builder) resolveAndHash(req BuildRequest) (string, string, error) {
	if strings.TrimSpace(req.Repo) == "" {
		return "", "", errors.New("repository name is required")
	}
	if strings.TrimSpace(req.ContextDir) == "" {
		return "", "", errors.New("context directory is required")
	}
	if strings.TrimSpace(b.HarnessDir) == "" {
		return "", "", errors.New("harness directory is required")
	}
	cleanDF, err := ValidateDockerfilePath(req.Dockerfile)
	if err != nil {
		return "", "", err
	}

	dockerfileAbs, dockerfileBytes, err := readContextDockerfile(req.ContextDir, cleanDF)
	if err != nil {
		return "", "", err
	}

	h := sha256.New()
	writeHashField(h, "schema", SchemaVersion)
	writeHashField(h, "dockerfile", string(dockerfileBytes))
	hashBuildArgs(h, req.BuildArgs)
	if err := hashHarness(h, b.HarnessDir); err != nil {
		return "", "", err
	}
	sources := extractLocalCopySources(dockerfileBytes, req.BuildArgs)
	if err := hashLocalCopyRefs(h, req.ContextDir, sources); err != nil {
		return "", "", err
	}

	hash16 := hex.EncodeToString(h.Sum(nil))[:16]
	imageName := fmt.Sprintf("%s-%s.ext4", SanitizeRepoSlug(req.Repo), hash16)
	if !microvm.ValidImageName(imageName) {
		return "", "", fmt.Errorf("computed invalid image name %q", imageName)
	}
	return imageName, dockerfileAbs, nil
}

// Ensure returns a cached rootfs image immediately on cache hit, or builds,
// overlays, packs, and atomically publishes it on cache miss. Concurrent calls
// for the same image name are serialized via a per-image single-flight lock.
func (b *Builder) Ensure(ctx context.Context, req BuildRequest) (BuildResult, error) {
	if strings.TrimSpace(b.ImagesDir) == "" {
		return BuildResult{}, errors.New("images directory is required")
	}
	if err := os.MkdirAll(b.ImagesDir, 0755); err != nil { //nolint:gosec // images dir holds read-only 0444 rootfs images
		return BuildResult{}, fmt.Errorf("create images dir: %w", err)
	}

	imageName, dockerfileAbs, err := b.resolveAndHash(req)
	if err != nil {
		return BuildResult{}, err
	}

	unlock := b.lockImage(imageName)
	defer unlock()

	finalPath := filepath.Join(b.ImagesDir, imageName)
	if hit, err := checkCacheHit(finalPath); err != nil {
		return BuildResult{}, err
	} else if hit {
		return BuildResult{Image: imageName, Path: finalPath, CacheHit: true}, nil
	}

	if err := ctx.Err(); err != nil {
		return BuildResult{}, err
	}

	if err := b.pruneIfNeeded(); err != nil {
		return BuildResult{}, err
	}

	if err := b.buildImage(ctx, req, dockerfileAbs, imageName, finalPath); err != nil {
		return BuildResult{}, err
	}
	return BuildResult{Image: imageName, Path: finalPath, CacheHit: false}, nil
}

func checkCacheHit(finalPath string) (bool, error) {
	info, err := os.Lstat(finalPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat cached image %s: %w", filepath.Base(finalPath), err)
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return false, nil
	}
	now := time.Now()
	_ = os.Chtimes(finalPath, now, now)
	return true, nil
}

func (b *Builder) lockImage(imageName string) func() {
	b.mu.Lock()
	if b.locks == nil {
		b.locks = make(map[string]*imageLock)
	}
	entry, ok := b.locks[imageName]
	if !ok {
		entry = &imageLock{}
		b.locks[imageName] = entry
	}
	entry.refs++
	b.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		b.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(b.locks, imageName)
		}
		b.mu.Unlock()
	}
}

func (b *Builder) activeImageSet() map[string]struct{} {
	active := make(map[string]struct{})
	if b.ActiveImages != nil {
		for name := range b.ActiveImages() {
			if name != "" {
				active[name] = struct{}{}
			}
		}
	}
	b.mu.Lock()
	for name := range b.locks {
		active[name] = struct{}{}
	}
	b.mu.Unlock()
	return active
}

func (b *Builder) pruneIfNeeded() error {
	b.pruneMu.Lock()
	defer b.pruneMu.Unlock()
	_ = SweepStaleTempEntries(b.ImagesDir, staleTempAge, b.activeTempSet())
	if b.TargetFreeBytes == 0 || b.FreeSpaceFn == nil {
		return nil
	}
	if _, err := PruneLRU(b.ImagesDir, b.TargetFreeBytes, b.FreeSpaceFn, b.activeImageSet()); err != nil {
		return err
	}
	free, err := b.FreeSpaceFn(b.ImagesDir)
	if err != nil {
		return err
	}
	if free < b.TargetFreeBytes {
		return fmt.Errorf("%w: %d bytes free, need %d", ErrInsufficientSpace, free, b.TargetFreeBytes)
	}
	return nil
}

// TrackTemp registers a temporary directory or file basename under ImagesDir as
// active so SweepStaleTempEntries will not delete it while a build is in flight.
func (b *Builder) TrackTemp(path string) func() {
	name := filepath.Base(path)
	b.mu.Lock()
	if b.activeTemps == nil {
		b.activeTemps = make(map[string]struct{})
	}
	b.activeTemps[name] = struct{}{}
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		delete(b.activeTemps, name)
		b.mu.Unlock()
	}
}

func (b *Builder) activeTempSet() map[string]struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.activeTemps) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(b.activeTemps))
	for name := range b.activeTemps {
		out[name] = struct{}{}
	}
	return out
}

func (b *Builder) runner() CommandRunner {
	if b.Runner != nil {
		return b.Runner
	}
	return ExecRunner{}
}

func (b *Builder) dockerBin() string {
	if strings.TrimSpace(b.DockerBin) != "" {
		return b.DockerBin
	}
	return "docker"
}

func (b *Builder) mkfsBin() string {
	if strings.TrimSpace(b.MkfsExt4Bin) != "" {
		return b.MkfsExt4Bin
	}
	return "mkfs.ext4"
}

func (b *Builder) buildImage(
	ctx context.Context,
	req BuildRequest,
	dockerfileAbs, imageName, finalPath string,
) error {
	tempTag, err := randomTempTag(SanitizeRepoSlug(req.Repo))
	if err != nil {
		return err
	}
	if err := b.dockerBuild(ctx, dockerfileAbs, tempTag, req.BuildArgs, req.ContextDir); err != nil {
		return err
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		_, _ = b.runner().Run(cleanCtx, b.dockerBin(), "rmi", "-f", tempTag)
	}()

	imageEnv, err := b.dockerInspectEnv(ctx, tempTag)
	if err != nil {
		return err
	}

	stageParent, err := os.MkdirTemp(b.ImagesDir, ".stage-")
	if err != nil {
		return fmt.Errorf("create rootfs staging dir: %w", err)
	}
	untrackStage := b.TrackTemp(stageParent)
	defer func() {
		removeTree(stageParent)
		untrackStage()
	}()
	stageRoot := filepath.Join(stageParent, "root")

	if err := b.dockerExportToStage(ctx, tempTag, stageRoot); err != nil {
		return err
	}

	overlayCfg := OverlayConfig{
		HarnessDir:   b.HarnessDir,
		ImageEnv:     imageEnv,
		CABundlePath: b.CABundlePath,
		DNSServer:    b.DNSServer,
	}
	if err := ApplyOverlay(stageRoot, overlayCfg); err != nil {
		return fmt.Errorf("apply guest harness overlay: %w", err)
	}

	return b.packExt4(ctx, stageRoot, imageName, finalPath)
}

func (b *Builder) dockerBuild(
	ctx context.Context,
	dockerfileAbs, tempTag string,
	buildArgs map[string]string,
	contextDir string,
) error {
	var args []string
	if builderName := strings.TrimSpace(b.DockerBuilder); builderName != "" {
		args = []string{"buildx", "build", "--builder", builderName, "--load", "--file", dockerfileAbs, "--tag", tempTag}
	} else {
		args = []string{"build", "--file", dockerfileAbs, "--tag", tempTag}
	}
	keys := sortedKeys(buildArgs)
	for _, k := range keys {
		args = append(args, "--build-arg", k+"="+buildArgs[k])
	}
	args = append(args, contextDir)
	if _, err := b.runner().Run(ctx, b.dockerBin(), args...); err != nil {
		return fmt.Errorf("docker build: %w", err)
	}
	return nil
}

func (b *Builder) dockerInspectEnv(ctx context.Context, tempTag string) ([]string, error) {
	out, err := b.runner().Run(ctx, b.dockerBin(), "image", "inspect", "--format", "{{json .Config.Env}}", tempTag)
	if err != nil {
		return nil, fmt.Errorf("docker image inspect: %w", err)
	}
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var env []string
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, fmt.Errorf("decode docker image env: %w", err)
	}
	return env, nil
}

func (b *Builder) dockerExportToStage(ctx context.Context, tempTag, stageRoot string) error {
	out, err := b.runner().Run(ctx, b.dockerBin(), "create", tempTag, "/init")
	if err != nil {
		return fmt.Errorf("docker create: %w", err)
	}
	containerID := strings.TrimSpace(string(out))
	if containerID == "" {
		return errors.New("docker create returned empty container ID")
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		_, _ = b.runner().Run(cleanCtx, b.dockerBin(), "rm", "-f", containerID)
	}()

	pr, pw := io.Pipe()
	exportErrCh := make(chan error, 1)
	go func() {
		runErr := b.runner().RunToWriter(ctx, pw, b.dockerBin(), "export", containerID)
		_ = pw.CloseWithError(runErr)
		exportErrCh <- runErr
	}()

	extractErr := ExtractTarStream(pr, stageRoot)
	_ = pr.CloseWithError(extractErr)
	exportErr := <-exportErrCh

	if extractErr != nil {
		return fmt.Errorf("extract exported container: %w", extractErr)
	}
	if exportErr != nil {
		return fmt.Errorf("docker export: %w", exportErr)
	}
	return nil
}

// CalculateExt4SizeMiB computes a sparse ext4 image size in MiB for stageRoot:
// max(512, duMiB*135/100 + 256), capped at 16384 MiB.
func CalculateExt4SizeMiB(stageRoot string) (int64, error) {
	sizeMiB, _, err := calculateExt4Geometry(stageRoot)
	return sizeMiB, err
}

func calculateExt4Geometry(stageRoot string) (int64, int64, error) {
	var totalBytes int64
	var entryCount int64
	err := filepath.WalkDir(stageRoot, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entryCount++
		if info.Mode().IsRegular() {
			sz := max(info.Size(), 0)
			blocks := max(((sz+4095)/4096)*4096, 4096)
			totalBytes += blocks
			return nil
		}
		totalBytes += 4096
		return nil
	})
	if err != nil {
		return 0, 0, fmt.Errorf("measure staging rootfs: %w", err)
	}

	inodes := max(int64(minImageInodes), entryCount*125/100+4096)
	totalWithInodes := totalBytes + inodes*inodeTableBytes
	duMiB := (totalWithInodes + (1<<20 - 1)) >> 20
	sizeMiB := max(int64(minImageSizeMiB), duMiB*135/100+256)
	return min(sizeMiB, int64(maxImageSizeMiB)), inodes, nil
}

func (b *Builder) packExt4(ctx context.Context, stageRoot, imageName, finalPath string) error {
	sizeMiB, inodes, err := calculateExt4Geometry(stageRoot)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(b.ImagesDir, "."+imageName+".*.next")
	if err != nil {
		return fmt.Errorf("create temp ext4 file: %w", err)
	}
	nextPath := tmp.Name()
	untrackNext := b.TrackTemp(nextPath)
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(nextPath)
		}
		untrackNext()
	}()

	truncErr := tmp.Truncate(sizeMiB << 20)
	closeErr := tmp.Close()
	if err := errors.Join(truncErr, closeErr); err != nil {
		return fmt.Errorf("size temp ext4 image: %w", err)
	}

	if _, err := b.runner().Run(ctx, b.mkfsBin(), "-q", "-F", "-N", strconv.FormatInt(inodes, 10), "-d", stageRoot, nextPath); err != nil {
		return fmt.Errorf("mkfs.ext4: %w", err)
	}
	if err := os.Chmod(nextPath, 0444); err != nil { //nolint:gosec // cached rootfs images are intentionally read-only 0444 for jailed VMs
		return fmt.Errorf("chmod ext4 image: %w", err)
	}
	if err := os.Rename(nextPath, finalPath); err != nil {
		return fmt.Errorf("publish ext4 image: %w", err)
	}
	renamed = true
	return nil
}

func readContextDockerfile(contextDir, cleanDF string) (string, []byte, error) {
	evalCtx, err := filepath.EvalSymlinks(contextDir)
	if err != nil {
		return "", nil, fmt.Errorf("resolve context dir: %w", err)
	}
	dfPath := filepath.Join(contextDir, filepath.FromSlash(cleanDF))
	evalDF, err := filepath.EvalSymlinks(dfPath)
	if err != nil {
		return "", nil, fmt.Errorf("resolve dockerfile %q: %w", cleanDF, err)
	}
	if evalDF != evalCtx && !strings.HasPrefix(evalDF, evalCtx+string(filepath.Separator)) {
		return "", nil, fmt.Errorf("dockerfile %q escapes context directory", cleanDF)
	}
	info, err := os.Stat(evalDF)
	if err != nil {
		return "", nil, fmt.Errorf("stat dockerfile %q: %w", cleanDF, err)
	}
	if !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("dockerfile %q is not a regular file", cleanDF)
	}
	data, err := os.ReadFile(evalDF)
	if err != nil {
		return "", nil, fmt.Errorf("read dockerfile %q: %w", cleanDF, err)
	}
	return evalDF, data, nil
}

func hashBuildArgs(h hash.Hash, buildArgs map[string]string) {
	keys := sortedKeys(buildArgs)
	writeHashField(h, "build-args-count", fmt.Sprintf("%d", len(keys)))
	for _, k := range keys {
		writeHashField(h, "build-arg", k+"="+buildArgs[k])
	}
}

func hashHarness(h hash.Hash, harnessDir string) error {
	for _, spec := range requiredHarnessSpecs {
		full := filepath.Join(harnessDir, spec.srcName)
		info, err := os.Stat(full)
		if err != nil {
			return fmt.Errorf("stat required harness binary %q: %w", spec.srcName, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("harness binary %q is not a regular file", spec.srcName)
		}
		digest, err := sha256FileHex(full)
		if err != nil {
			return fmt.Errorf("hash harness binary %q: %w", spec.srcName, err)
		}
		writeHashField(h, "harness-"+spec.srcName, digest)
	}
	for _, name := range []string{"busybox", "shellcheck", "rg", "jq"} {
		if err := hashOptionalHarnessFile(h, harnessDir, name); err != nil {
			return err
		}
	}
	if err := hashOptionalCodeGraph(h, harnessDir); err != nil {
		return err
	}
	return hashOptionalSkills(h, harnessDir)
}

func hashOptionalCodeGraph(h hash.Hash, harnessDir string) error {
	cgDir := filepath.Join(harnessDir, "codegraph")
	info, err := os.Stat(cgDir)
	if errors.Is(err, os.ErrNotExist) {
		writeHashField(h, "harness-codegraph", "absent")
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat optional codegraph: %w", err)
	}
	if !info.IsDir() {
		return errors.New("harness codegraph must be a directory")
	}
	writeHashField(h, "harness-codegraph", "present")
	for _, rel := range []string{"bin/codegraph", "node", "lib/package.json"} {
		full := filepath.Join(cgDir, filepath.FromSlash(rel))
		fi, statErr := os.Stat(full)
		if errors.Is(statErr, os.ErrNotExist) {
			writeHashField(h, "codegraph-"+rel, "absent")
			continue
		}
		if statErr != nil {
			return fmt.Errorf("stat codegraph %s: %w", rel, statErr)
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("codegraph %s is not a regular file", rel)
		}
		digest, hashErr := sha256FileHex(full)
		if hashErr != nil {
			return fmt.Errorf("hash codegraph %s: %w", rel, hashErr)
		}
		writeHashField(h, "codegraph-"+rel, digest)
	}
	return nil
}

func hashOptionalHarnessFile(h hash.Hash, harnessDir, name string) error {
	full := filepath.Join(harnessDir, name)
	info, err := os.Stat(full)
	if errors.Is(err, os.ErrNotExist) {
		writeHashField(h, "harness-"+name, "absent")
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat optional %s: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("harness %s is not a regular file", name)
	}
	digest, err := sha256FileHex(full)
	if err != nil {
		return fmt.Errorf("hash optional %s: %w", name, err)
	}
	writeHashField(h, "harness-"+name, digest)
	return nil
}

func hashOptionalSkills(h hash.Hash, harnessDir string) error {
	skillsDir := filepath.Join(harnessDir, "openspec-skills")
	info, err := os.Stat(skillsDir)
	if errors.Is(err, os.ErrNotExist) {
		writeHashField(h, "openspec-skills", "absent")
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat openspec-skills: %w", err)
	}
	if !info.IsDir() {
		return errors.New("openspec-skills must be a directory")
	}

	var relPaths []string
	err = filepath.WalkDir(skillsDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(skillsDir, p)
		if err != nil {
			return err
		}
		relPaths = append(relPaths, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return fmt.Errorf("walk openspec-skills: %w", err)
	}
	slices.Sort(relPaths)
	writeHashField(h, "openspec-skills-count", fmt.Sprintf("%d", len(relPaths)))
	for _, rel := range relPaths {
		digest, err := sha256FileHex(filepath.Join(skillsDir, filepath.FromSlash(rel)))
		if err != nil {
			return fmt.Errorf("hash openspec skill %q: %w", rel, err)
		}
		writeHashField(h, "openspec-skill", rel+"="+digest)
	}
	return nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func randomTempTag(slug string) (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate temp tag: %w", err)
	}
	tagSlug := slug
	if len(tagSlug) > 48 {
		tagSlug = trimSlugPunctuation(tagSlug[:48])
	}
	if tagSlug == "" {
		tagSlug = "project"
	}
	return fmt.Sprintf("hatchery-rootfs-build:%s-%s", tagSlug, hex.EncodeToString(raw[:])), nil
}
