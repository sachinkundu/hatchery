package feedback

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/feedback"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
)

const (
	feedbackDirPath                  = microvm.GuestScratchDir + "/" + microvm.ScratchSubpathFeedback
	feedbackBundlesSubdir            = "feedback-bundles"
	feedbackSubmissionJSONName       = "submission.json"
	feedbackCrashLogName             = "crash.log"
	feedbackScreenshotsSubdir        = "screenshots"
	maxFeedbackBundleBytes           = 80 << 20
	maxFeedbackInlineBundleBytes     = 2 << 20
	maxFeedbackUncompressedBytes     = 96 << 20
	maxFeedbackArchiveFiles          = 16
	crashStateTruncationNoticeSuffix = "\n...[truncated in workflow state; full crash log in " + microvm.GuestScratchDir + "/" + microvm.ScratchSubpathFeedback + "/crash.log]"
)

var (
	feedbackDirShellExpr  = workflowrt.ScratchShellPath(microvm.ScratchSubpathFeedback)
	feedbackPartShellExpr = workflowrt.ScratchShellPath(microvm.ScratchSubpathFeedback, ".bundle.b64.part")
)

type linearFileUploader interface {
	UploadFile(ctx context.Context, filename, contentType string, data []byte) (string, error)
}

type linearMarkerFinder interface {
	FindIssueWithMarker(ctx context.Context, projectName, marker string, since time.Time) (*linear.Issue, bool, error)
}

type linearCommentCreator interface {
	CreateComment(ctx context.Context, input linear.CommentInput) (linear.Comment, error)
}

type linearRelationCreator interface {
	CreateIssueRelation(ctx context.Context, issueID, relatedIssueID, relationType string) error
}

var (
	_ linearFileUploader    = (*linear.Client)(nil)
	_ linearMarkerFinder    = (*linear.Client)(nil)
	_ linearCommentCreator  = (*linear.Client)(nil)
	_ linearRelationCreator = (*linear.Client)(nil)
)

type feedbackArchiveManifest struct {
	hasCrashLog     bool
	crashLogPath    string
	screenshotPaths []string
}

type feedbackExistingIssueItem struct {
	Identifier  string   `json:"identifier"`
	Title       string   `json:"title"`
	State       string   `json:"state"`
	Labels      []string `json:"labels,omitempty"`
	Description string   `json:"description,omitempty"`
}

func BuildRuntimeFeedbackSources(
	projects map[string]linear.ProjectConfig,
	httpClient *http.Client,
) map[string]feedback.Source {
	sources := map[string]feedback.Source{
		feedback.SourceWebhook: feedback.NewGenericWebhookSource(httpClient),
	}
	for _, projectName := range slices.Sorted(maps.Keys(projects)) {
		cfg := projects[projectName]
		srcCfg, ok := cfg.Feedback.SourceConfig(feedback.SourceTestFlight)
		if !ok {
			continue
		}
		tfSrc, err := newTestFlightSourceFromCredentials(srcCfg, httpClient)
		if err != nil {
			log.Printf("testflight credentials not ready for project %s (%v); will retry on demand", projectName, err)
			continue
		}
		sources[feedbackProjectSourceKey(projectName, feedback.SourceTestFlight)] = tfSrc
	}
	return sources
}

func feedbackProjectSourceKey(project, source string) string {
	return strings.ToLower(strings.TrimSpace(project)) + "/" + strings.ToLower(strings.TrimSpace(source))
}

func resolveFeedbackSource(rt workflowrt.Runtime,
	canonicalProject, source string,
	srcCfg linear.FeedbackSourceConfig,
) (feedback.Source, error) {
	cleanSource := strings.ToLower(strings.TrimSpace(source))
	if adapter, ok := lookupInjectedFeedbackSource(rt.FeedbackSources, canonicalProject, cleanSource); ok {
		return adapter, nil
	}
	switch cleanSource {
	case feedback.SourceWebhook:
		return feedback.NewGenericWebhookSource(rt.FeedbackHTTPClient), nil
	case feedback.SourceTestFlight:
		return newTestFlightSourceFromCredentials(srcCfg, rt.FeedbackHTTPClient)
	default:
		return nil, fmt.Errorf("unsupported feedback source %q", source)
	}
}

func lookupInjectedFeedbackSource(
	sources map[string]feedback.Source,
	project, source string,
) (feedback.Source, bool) {
	if len(sources) == 0 {
		return nil, false
	}
	projKey := feedbackProjectSourceKey(project, source)
	for k, v := range sources {
		if v != nil && strings.EqualFold(strings.TrimSpace(k), projKey) {
			return v, true
		}
	}
	for k, v := range sources {
		if v != nil && strings.EqualFold(strings.TrimSpace(k), source) {
			return v, true
		}
	}
	return nil, false
}

func newTestFlightSourceFromCredentials(
	srcCfg linear.FeedbackSourceConfig,
	httpClient *http.Client,
) (*feedback.TestFlightSource, error) {
	issuerID := loadASCCredential(srcCfg.EffectiveIssuerIDCredential(), "ASC_ISSUER_ID")
	keyID := loadASCCredential(srcCfg.EffectiveKeyIDCredential(), "ASC_KEY_ID")
	privateKey := loadASCCredential(srcCfg.EffectivePrivateKeyCredential(), "ASC_PRIVATE_KEY_P8")
	if issuerID == "" || keyID == "" || privateKey == "" {
		return nil, fmt.Errorf(
			"missing App Store Connect credentials (%s, %s, %s)",
			srcCfg.EffectiveIssuerIDCredential(),
			srcCfg.EffectiveKeyIDCredential(),
			srcCfg.EffectivePrivateKeyCredential(),
		)
	}
	tokenSource, err := feedback.NewASCTokenSource(feedback.ASCAuthConfig{
		IssuerID:   issuerID,
		KeyID:      keyID,
		PrivateKey: privateKey,
	})
	if err != nil {
		return nil, err
	}
	return feedback.NewTestFlightSource(feedback.TestFlightConfig{
		BaseURL:         strings.TrimSpace(os.Getenv("HATCHERY_ASC_BASE_URL")),
		TokenSource:     tokenSource,
		HTTPClient:      httpClient,
		MediaHTTPClient: httpClient,
	})
}

func loadASCCredential(credName, envFallback string) string {
	if val := readCredentialDirValue(os.Getenv("CREDENTIALS_DIRECTORY"), credName); val != "" {
		return val
	}
	return strings.TrimSpace(os.Getenv(envFallback))
}

func readCredentialDirValue(rawDir, rawName string) string {
	credDir := strings.TrimSpace(rawDir)
	cleanCred := strings.TrimSpace(rawName)
	if credDir == "" || cleanCred == "" {
		return ""
	}
	f, err := os.OpenInRoot(credDir, cleanCred)
	if err != nil {
		return ""
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, 64<<10))
	_ = f.Close()
	if readErr != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func lookupFeedbackProject(
	registry map[string]linear.ProjectConfig,
	name string,
) (string, linear.ProjectConfig, bool) {
	if len(registry) == 0 {
		return "", linear.ProjectConfig{}, false
	}
	return workflowrt.LookupExploratoryProject(registry, slices.Sorted(maps.Keys(registry)), name)
}

func readFeedbackParentState(ctx hatchet.Context, parent *hatchet.Task) (feedbackFlowState, error) {
	var state feedbackFlowState
	if err := ctx.ParentOutput(parent, &state); err != nil {
		name := "parent"
		if parent != nil && parent.GetName() != "" {
			name = parent.GetName()
		}
		return feedbackFlowState{}, fmt.Errorf("read %s output: %w", name, err)
	}
	return state, nil
}

func normalizeFeedbackScreenshots(shots []feedback.ScreenshotAsset) []feedback.ScreenshotAsset {
	if len(shots) == 0 {
		return nil
	}
	out := make([]feedback.ScreenshotAsset, len(shots))
	used := make(map[string]struct{}, len(shots))
	for i, s := range shots {
		clean := sanitizeFeedbackAssetFilename(s.Filename, i)
		if _, collision := used[strings.ToLower(clean)]; collision {
			ext := path.Ext(clean)
			stem := strings.TrimSuffix(clean, ext)
			clean = fmt.Sprintf("%s-%d%s", stem, i+1, ext)
		}
		used[strings.ToLower(clean)] = struct{}{}
		s.Filename = clean
		if strings.TrimSpace(s.ContentType) == "" {
			s.ContentType = "image/png"
		}
		out[i] = s
	}
	return out
}

func sanitizeFeedbackAssetFilename(raw string, index int) string {
	base := path.Base(strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/"))
	ext := strings.ToLower(path.Ext(base))
	if !slices.Contains([]string{".png", ".jpg", ".jpeg", ".gif", ".webp"}, ext) {
		ext = ".png"
	}
	stem := strings.TrimSuffix(base, path.Ext(base))
	var b strings.Builder
	for _, r := range stem {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	cleanStem := strings.Trim(b.String(), "-._")
	if cleanStem == "" {
		cleanStem = fmt.Sprintf("screenshot-%d", index+1)
	}
	if len(cleanStem) > 64 {
		cleanStem = cleanStem[:64]
	}
	return cleanStem + ext
}

func uploadFeedbackScreenshotsToLinear(
	ctx context.Context,
	lin workflowrt.LinearClient,
	dryRun bool,
	shots []feedback.ScreenshotAsset,
) error {
	if dryRun || lin == nil || len(shots) == 0 {
		return nil
	}
	uploader, ok := lin.(linearFileUploader)
	if !ok {
		return nil
	}
	for i := range shots {
		if len(shots[i].Data) == 0 {
			continue
		}
		assetURL, err := uploader.UploadFile(ctx, shots[i].Filename, shots[i].ContentType, shots[i].Data)
		if err != nil {
			return fmt.Errorf("ingest-and-persist: upload screenshot %q to Linear: %w", shots[i].Filename, err)
		}
		shots[i].LinearAssetURL = strings.TrimSpace(assetURL)
	}
	return nil
}

func boundSubmissionForWorkflowState(sub feedback.Submission) feedback.Submission {
	bounded := sub
	bounded.CrashLog = truncateValidUTF8Preview(sub.CrashLog, maxStateCrashLogPreviewBytes)
	if len(sub.Screenshots) > 0 {
		bounded.Screenshots = make([]feedback.ScreenshotAsset, len(sub.Screenshots))
		for i, s := range sub.Screenshots {
			s.Data = nil
			bounded.Screenshots[i] = s
		}
	}
	return bounded
}

func truncateValidUTF8Preview(raw string, maxBytes int) string {
	if maxBytes <= 0 || len(raw) <= maxBytes {
		return raw
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(raw[cut]) {
		cut--
	}
	return raw[:cut] + crashStateTruncationNoticeSuffix
}

func persistFeedbackBundle(trajectoryDir string, sub feedback.Submission, state *feedbackFlowState) error {
	rawTarGz, err := packFeedbackBundleBytes(sub)
	if err != nil {
		return fmt.Errorf("pack feedback bundle: %w", err)
	}
	if dir := strings.TrimSpace(trajectoryDir); dir != "" {
		key, saveErr := saveFeedbackBundleFile(dir, rawTarGz)
		if saveErr != nil {
			return fmt.Errorf("save feedback bundle: %w", saveErr)
		}
		state.FeedbackBundleKey = key
		state.FeedbackBundleB64 = ""
	} else {
		if int64(len(rawTarGz)) > maxFeedbackInlineBundleBytes {
			return fmt.Errorf("inline feedback bundle exceeds %d byte limit without trajectoryDir (%d bytes)", maxFeedbackInlineBundleBytes, len(rawTarGz))
		}
		state.FeedbackBundleKey = ""
		state.FeedbackBundleB64 = base64.StdEncoding.EncodeToString(rawTarGz)
	}
	state.HasFeedbackBundle = true
	return nil
}

func packFeedbackBundleBytes(sub feedback.Submission) ([]byte, error) {
	metaSub := sub
	metaSub.CrashLog = ""
	if len(sub.Screenshots) > 0 {
		metaSub.Screenshots = make([]feedback.ScreenshotAsset, len(sub.Screenshots))
		for i, s := range sub.Screenshots {
			s.Data = nil
			metaSub.Screenshots[i] = s
		}
	}
	metaJSON, err := json.MarshalIndent(metaSub, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal submission.json: %w", err)
	}
	metaJSON = append(metaJSON, '\n')

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	gz.ModTime = time.Unix(0, 0).UTC()
	gz.OS = 255
	tw := tar.NewWriter(gz)

	if err := workflowrt.WriteCleanTarRegularFile(tw, feedbackSubmissionJSONName, metaJSON); err != nil {
		_ = tw.Close()
		_ = gz.Close()
		return nil, err
	}
	if strings.TrimSpace(sub.CrashLog) != "" {
		if err := workflowrt.WriteCleanTarRegularFile(tw, feedbackCrashLogName, []byte(sub.CrashLog)); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return nil, err
		}
	}
	for _, shot := range sub.Screenshots {
		if len(shot.Data) == 0 {
			continue
		}
		if !workflowrt.IsSafeFlatArchiveFilename(shot.Filename) {
			_ = tw.Close()
			_ = gz.Close()
			return nil, fmt.Errorf("unsafe feedback screenshot filename %q", shot.Filename)
		}
		entryName := feedbackScreenshotsSubdir + "/" + shot.Filename
		if err := workflowrt.WriteCleanTarRegularFile(tw, entryName, shot.Data); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return nil, fmt.Errorf("close feedback tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("close feedback gzip: %w", err)
	}
	if int64(buf.Len()) > maxFeedbackBundleBytes {
		return nil, fmt.Errorf("feedback bundle exceeds %d byte limit (%d bytes)", maxFeedbackBundleBytes, buf.Len())
	}
	return buf.Bytes(), nil
}

func saveFeedbackBundleFile(trajectoryDir string, rawTarGz []byte) (string, error) {
	cleanDir := strings.TrimSpace(trajectoryDir)
	if cleanDir == "" {
		return "", errors.New("trajectory directory is empty")
	}
	if len(rawTarGz) == 0 {
		return "", errors.New("feedback bundle is empty")
	}
	if int64(len(rawTarGz)) > maxFeedbackBundleBytes {
		return "", fmt.Errorf("feedback bundle exceeds %d byte limit (%d bytes)", maxFeedbackBundleBytes, len(rawTarGz))
	}

	sum := sha256.Sum256(rawTarGz)
	key := hex.EncodeToString(sum[:])

	bundleDir := filepath.Join(cleanDir, feedbackBundlesSubdir)
	if err := os.MkdirAll(bundleDir, 0o700); err != nil {
		return "", fmt.Errorf("create feedback bundle directory %q: %w", bundleDir, err)
	}
	tmp, err := os.CreateTemp(bundleDir, ".feedback-bundle-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp feedback bundle file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	_, writeErr := tmp.Write(rawTarGz)
	chmodErr := tmp.Chmod(0o600)
	closeErr := tmp.Close()
	if joinErr := errors.Join(writeErr, chmodErr, closeErr); joinErr != nil {
		return "", fmt.Errorf("write temp feedback bundle file: %w", joinErr)
	}

	target := filepath.Join(bundleDir, key+".tar.gz")
	if err := os.Rename(tmpPath, target); err != nil {
		return "", fmt.Errorf("commit feedback bundle %q: %w", target, err)
	}
	cleanup = false
	return key, nil
}

func loadFeedbackBundleB64(trajectoryDir string, state feedbackFlowState) (string, error) {
	key := strings.TrimSpace(state.FeedbackBundleKey)
	if key == "" {
		return strings.TrimSpace(state.FeedbackBundleB64), nil
	}
	if !workflowrt.IsValidApprovedDesignBundleKey(key) {
		return "", fmt.Errorf("invalid feedback bundle key %q", key)
	}
	cleanDir := strings.TrimSpace(trajectoryDir)
	if cleanDir == "" {
		return "", errors.New("trajectory directory is not configured for feedback bundle")
	}

	bundleDir := filepath.Join(cleanDir, feedbackBundlesSubdir)
	f, err := os.OpenInRoot(bundleDir, key+".tar.gz")
	if err != nil {
		return "", fmt.Errorf("open feedback bundle %s: %w", key, err)
	}
	defer func() { _ = f.Close() }()

	rawBytes, err := io.ReadAll(io.LimitReader(f, maxFeedbackBundleBytes+1))
	if err != nil {
		return "", fmt.Errorf("read feedback bundle %s: %w", key, err)
	}
	if int64(len(rawBytes)) > maxFeedbackBundleBytes {
		return "", fmt.Errorf("feedback bundle %s exceeds %d byte limit", key, maxFeedbackBundleBytes)
	}
	sum := sha256.Sum256(rawBytes)
	if gotKey := hex.EncodeToString(sum[:]); gotKey != key {
		return "", fmt.Errorf("feedback bundle %s SHA-256 mismatch (got %s)", key, gotKey)
	}
	return base64.StdEncoding.EncodeToString(rawBytes), nil
}

func validateAndInspectFeedbackArchive(rawB64 string) (feedbackArchiveManifest, error) {
	rawBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(rawB64))
	if err != nil {
		return feedbackArchiveManifest{}, fmt.Errorf("decode feedback bundle base64: %w", err)
	}
	if len(rawBytes) == 0 {
		return feedbackArchiveManifest{}, errors.New("feedback bundle is empty")
	}
	gz, err := gzip.NewReader(bytes.NewReader(rawBytes))
	if err != nil {
		return feedbackArchiveManifest{}, fmt.Errorf("open feedback bundle gzip: %w", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	var (
		manifest      feedbackArchiveManifest
		hasSubmission bool
		fileCount     int
		totalBytes    int64
	)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return feedbackArchiveManifest{}, fmt.Errorf("read feedback bundle tar: %w", err)
		}
		if err := classifyFeedbackTarHeader(hdr, &manifest, &hasSubmission); err != nil {
			return feedbackArchiveManifest{}, err
		}
		fileCount++
		if fileCount > maxFeedbackArchiveFiles {
			return feedbackArchiveManifest{}, fmt.Errorf("feedback archive exceeds %d file limit", maxFeedbackArchiveFiles)
		}
		n, copyErr := io.Copy(io.Discard, io.LimitReader(tr, maxFeedbackUncompressedBytes-totalBytes+1))
		if copyErr != nil {
			return feedbackArchiveManifest{}, fmt.Errorf("read feedback archive entry %q: %w", hdr.Name, copyErr)
		}
		totalBytes += n
		if totalBytes > maxFeedbackUncompressedBytes {
			return feedbackArchiveManifest{}, fmt.Errorf("feedback archive exceeds %d uncompressed byte limit", maxFeedbackUncompressedBytes)
		}
	}
	if !hasSubmission {
		return feedbackArchiveManifest{}, errors.New("feedback archive missing submission.json")
	}
	return manifest, nil
}

func classifyFeedbackTarHeader(
	hdr *tar.Header,
	manifest *feedbackArchiveManifest,
	hasSubmission *bool,
) error {
	if hdr.Typeflag != tar.TypeReg {
		return fmt.Errorf("feedback archive contains non-regular entry %q", hdr.Name)
	}
	switch {
	case hdr.Name == feedbackSubmissionJSONName:
		*hasSubmission = true
		return nil
	case hdr.Name == feedbackCrashLogName:
		manifest.hasCrashLog = true
		manifest.crashLogPath = feedbackDirPath + "/" + feedbackCrashLogName
		return nil
	case strings.HasPrefix(hdr.Name, feedbackScreenshotsSubdir+"/"):
		base := strings.TrimPrefix(hdr.Name, feedbackScreenshotsSubdir+"/")
		if !workflowrt.IsSafeFlatArchiveFilename(base) {
			return fmt.Errorf("feedback archive contains unsafe screenshot entry %q", hdr.Name)
		}
		manifest.screenshotPaths = append(manifest.screenshotPaths, feedbackDirPath+"/"+hdr.Name)
		return nil
	default:
		return fmt.Errorf("feedback archive contains unexpected entry %q", hdr.Name)
	}
}

func materializeFeedbackBundleInFirecracker(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	workspaceJobID, rootfsImage string,
	state *feedbackFlowState,
) (feedbackArchiveManifest, string, error) {
	if !state.HasFeedbackBundle ||
		(strings.TrimSpace(state.FeedbackBundleKey) == "" && strings.TrimSpace(state.FeedbackBundleB64) == "") {
		return feedbackArchiveManifest{}, workspaceJobID, nil
	}
	rawB64, err := loadFeedbackBundleB64(rt.TrajectoryDir, *state)
	if err != nil {
		return feedbackArchiveManifest{}, workspaceJobID, fmt.Errorf("load feedback bundle: %w", err)
	}
	manifest, err := validateAndInspectFeedbackArchive(rawB64)
	if err != nil {
		return feedbackArchiveManifest{}, workspaceJobID, fmt.Errorf("validate feedback bundle: %w", err)
	}

	nextID, err := runMaterializeFeedbackSteps(ctx, rt, rawB64, workspaceJobID, rootfsImage)
	if err != nil {
		return feedbackArchiveManifest{}, workspaceJobID, err
	}
	state.FeedbackBundleB64 = ""
	state.Trace = append(state.Trace, "triage:materialized")
	return manifest, nextID, nil
}

func runMaterializeFeedbackSteps(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	rawB64, workspaceJobID, rootfsImage string,
) (string, error) {
	curID := workspaceJobID
	if len(rawB64) <= workflowrt.MaxMaterializeDesignChunkB64Bytes {
		res, err := rt.Sandbox.RunStep(ctx, "feedback-materialize", 1, microvm.Request{
			Command:     buildMaterializeFeedbackCommand(rawB64),
			ResumeFrom:  curID,
			Image:       rootfsImage,
			Credentials: nil,
		})
		if err != nil {
			return curID, fmt.Errorf("feedback-materialize: %w", err)
		}
		if res.ID != "" {
			curID = res.ID
		}
		return curID, nil
	}

	chunks := workflowrt.SplitMaterializeDesignChunks(rawB64, workflowrt.MaxMaterializeDesignChunkB64Bytes)
	for i := range chunks {
		res, err := rt.Sandbox.RunStep(ctx, "feedback-materialize", i+1, microvm.Request{
			Command:     buildMaterializeFeedbackChunkCommand(chunks, i),
			ResumeFrom:  curID,
			Image:       rootfsImage,
			Credentials: nil,
		})
		if err != nil {
			return curID, fmt.Errorf("feedback-materialize chunk %d/%d: %w", i+1, len(chunks), err)
		}
		if res.ID != "" {
			curID = res.ID
		}
	}
	return curID, nil
}

func buildMaterializeFeedbackCommand(rawB64 string) string {
	lines := []string{
		"set -eu",
		`: ` + workflowrt.ScratchShellPath(),
		`pre_status=$(git status --porcelain)`,
		`tmp_tar="${TMPDIR:-/tmp}/hatchery-feedback-$$.tar.gz"`,
		`trap 'rm -f "$tmp_tar"' EXIT`,
		fmt.Sprintf(`rm -rf %s && mkdir -p %s`, feedbackDirShellExpr, feedbackDirShellExpr),
		`base64 -d <<'HATCHERY_FEEDBACK_EOF' > "$tmp_tar"`,
		strings.TrimSpace(rawB64),
		`HATCHERY_FEEDBACK_EOF`,
		fmt.Sprintf(`tar -xzf "$tmp_tar" -C %s`, feedbackDirShellExpr),
		`post_status=$(git status --porcelain)`,
		`if [ "$pre_status" != "$post_status" ]; then echo "feedback materialization modified tracked git status" >&2; exit 1; fi`,
	}
	return strings.Join(lines, "\n")
}

func buildMaterializeFeedbackChunkCommand(chunks []string, idx int) string {
	switch idx {
	case 0:
		return strings.Join([]string{
			"set -eu",
			`pre_status=$(git status --porcelain)`,
			fmt.Sprintf(`rm -rf %s && mkdir -p %s`, feedbackDirShellExpr, feedbackDirShellExpr),
			fmt.Sprintf(`cat <<'HATCHERY_FEEDBACK_EOF' > %s`, feedbackPartShellExpr),
			chunks[idx],
			`HATCHERY_FEEDBACK_EOF`,
			`post_status=$(git status --porcelain)`,
			`if [ "$pre_status" != "$post_status" ]; then echo "feedback materialization modified tracked git status" >&2; exit 1; fi`,
		}, "\n")
	case len(chunks) - 1:
		return strings.Join([]string{
			"set -eu",
			`: ` + workflowrt.ScratchShellPath(),
			`pre_status=$(git status --porcelain)`,
			`tmp_tar="${TMPDIR:-/tmp}/hatchery-feedback-$$.tar.gz"`,
			fmt.Sprintf(`part_file=%s`, feedbackPartShellExpr),
			`trap 'rm -f "$tmp_tar" "$part_file"' EXIT`,
			fmt.Sprintf(`cat <<'HATCHERY_FEEDBACK_EOF' >> %s`, feedbackPartShellExpr),
			chunks[idx],
			`HATCHERY_FEEDBACK_EOF`,
			fmt.Sprintf(`tr -d '\r\n' < %s | base64 -d > "$tmp_tar"`, feedbackPartShellExpr),
			fmt.Sprintf(`rm -f %s`, feedbackPartShellExpr),
			fmt.Sprintf(`tar -xzf "$tmp_tar" -C %s`, feedbackDirShellExpr),
			`post_status=$(git status --porcelain)`,
			`if [ "$pre_status" != "$post_status" ]; then echo "feedback materialization modified tracked git status" >&2; exit 1; fi`,
		}, "\n")
	default:
		return strings.Join([]string{
			"set -eu",
			fmt.Sprintf(`cat <<'HATCHERY_FEEDBACK_EOF' >> %s`, feedbackPartShellExpr),
			chunks[idx],
			`HATCHERY_FEEDBACK_EOF`,
		}, "\n")
	}
}

func resolveFeedbackFirecrackerCloneURL(projectName string, cfg linear.ProjectConfig) (string, error) {
	if vmRemote := strings.TrimSpace(cfg.VMGitRemote); vmRemote != "" {
		return vmRemote, nil
	}
	if remote := strings.TrimSpace(cfg.GitRemote); remote != "" {
		return remote, nil
	}
	return "", fmt.Errorf("project %q requires vm_git_remote or git_remote", projectName)
}

func buildFeedbackCheckoutCommand(cloneURL, baseBranch string) string {
	branch := cmp.Or(strings.TrimSpace(baseBranch), "main")
	lines := []string{
		"set -eu",
		fmt.Sprintf("git clone --branch %s %s .", workflowrt.ShellQuote(branch), workflowrt.ShellQuote(cloneURL)),
		"git fetch --tags origin >/dev/null 2>&1 || true",
		`printf 'HEAD_SHA=%s\n' "$(git rev-parse HEAD)"`,
		`printf 'HEAD_COMMIT_COUNT=%s\n' "$(git rev-list --count HEAD)"`,
	}
	return strings.Join(lines, "\n")
}

func parseHeadCommitCount(stdout string) int {
	for line := range strings.SplitSeq(stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		raw, ok := strings.CutPrefix(trimmed, "HEAD_COMMIT_COUNT=")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

func feedbackTriageIssueStates() []string {
	states := make([]string, 0, 2+len(workflowrt.ExploratoryDedupStates))
	states = append(states, "Backlog", "Triage")
	for _, st := range workflowrt.ExploratoryDedupStates {
		if !slices.ContainsFunc(states, func(existing string) bool {
			return strings.EqualFold(existing, st)
		}) {
			states = append(states, st)
		}
	}
	return states
}

func fetchFeedbackExistingIssues(
	ctx context.Context,
	rt workflowrt.Runtime,
	projectName string,
) ([]linear.Issue, string, error) {
	if rt.Linear == nil {
		return nil, "[]", nil
	}
	since := rt.Now().Add(-feedbackDedupWindow)
	issues, err := rt.Linear.ListProjectIssues(ctx, linear.ListProjectIssuesFilter{
		ProjectName:           projectName,
		StateNames:            feedbackTriageIssueStates(),
		IncludeCompletedSince: &since,
		Limit:                 100,
	})
	if err != nil {
		return nil, "", fmt.Errorf("list existing issues for %s: %w", projectName, err)
	}
	return issues, formatFeedbackExistingIssuesJSON(issues), nil
}

func formatFeedbackExistingIssuesJSON(issues []linear.Issue) string {
	if len(issues) == 0 {
		return "[]"
	}
	items := make([]feedbackExistingIssueItem, 0, len(issues))
	totalBytes := 2 // "[]"
	for _, iss := range issues {
		var labels []string
		for _, lbl := range iss.Labels {
			if name := strings.TrimSpace(lbl.Name); name != "" {
				labels = append(labels, name)
			}
		}
		item := feedbackExistingIssueItem{
			Identifier:  cmp.Or(strings.TrimSpace(iss.Identifier), strings.TrimSpace(iss.ID)),
			Title:       strings.TrimSpace(iss.Title),
			State:       strings.TrimSpace(iss.State.Name),
			Labels:      labels,
			Description: workflowrt.TruncateText(strings.TrimSpace(iss.Description), 360),
		}
		encoded, err := json.Marshal(item)
		if err != nil {
			continue
		}
		sep := 0
		if len(items) > 0 {
			sep = 1
		}
		if totalBytes+sep+len(encoded) > workflowrt.MaxExistingIssuesJSONBytes {
			break
		}
		totalBytes += sep + len(encoded)
		items = append(items, item)
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func buildFeedbackTriagerPromptData(
	state feedbackFlowState,
	cfg linear.ProjectConfig,
	manifest feedbackArchiveManifest,
	existingJSON string,
) prompts.FeedbackTriagerData {
	hasCrash := manifest.hasCrashLog || strings.TrimSpace(state.Submission.CrashLog) != ""
	crashPath := manifest.crashLogPath
	if hasCrash && crashPath == "" {
		crashPath = feedbackDirPath + "/" + feedbackCrashLogName
	}
	return prompts.FeedbackTriagerData{
		Project:            state.Project,
		Repo:               state.Repo,
		BaseBranch:         state.BaseBranch,
		HeadSHA:            state.HeadSHA,
		HeadCommitCount:    state.HeadCommitCount,
		Source:             state.Source,
		SubmissionID:       state.SubmissionID,
		Kind:               state.Kind,
		SubmittedAt:        state.Submission.SubmittedAt,
		AppVersion:         state.Submission.AppVersion,
		BuildNumber:        state.Submission.BuildNumber,
		DeviceModel:        state.Submission.DeviceModel,
		OSVersion:          state.Submission.OSVersion,
		Locale:             state.Submission.Locale,
		TesterComment:      state.Submission.Comment,
		HasCrashLog:        hasCrash,
		CrashLogPath:       crashPath,
		ScreenshotPaths:    slices.Clone(manifest.screenshotPaths),
		DesignSystemPath:   cfg.UIDesign.DesignSystemPath,
		ScreensPath:        cfg.UIDesign.ScreensPath,
		ExistingIssuesJSON: existingJSON,
	}
}

func parseAgyFeedbackTriageVerdict(out workflowrt.AgyJSONOutput) (feedbackTriageVerdict, error) {
	trimmed := strings.TrimSpace(string(out.StructuredOutput))
	if trimmed != "" && trimmed != "null" {
		if verdict, err := parseFeedbackTriageVerdict(trimmed); err == nil {
			return verdict, nil
		}
	}
	return parseFeedbackTriageVerdict(out.Response)
}

func parseFeedbackTriageVerdict(raw string) (feedbackTriageVerdict, error) {
	cleaned := workflowrt.StripJSONFences(raw)
	if cleaned == "" {
		return feedbackTriageVerdict{}, errors.New("empty feedback triage verdict response")
	}
	verdict, err := workflowrt.UnmarshalJSONWithLineFallback[feedbackTriageVerdict](cleaned, func(v feedbackTriageVerdict) bool {
		return strings.TrimSpace(v.Disposition) != ""
	})
	if err != nil {
		return feedbackTriageVerdict{}, fmt.Errorf("parse feedback triage verdict JSON: %w", err)
	}
	verdict = normalizeFeedbackTriageVerdict(verdict)
	if !isValidFeedbackDisposition(verdict.Disposition) {
		return feedbackTriageVerdict{}, fmt.Errorf("invalid feedback triage disposition %q", verdict.Disposition)
	}
	if !isValidFeedbackSeverity(verdict.Severity) {
		return feedbackTriageVerdict{}, fmt.Errorf("invalid feedback triage severity %q", verdict.Severity)
	}
	if verdict.Summary == "" {
		return feedbackTriageVerdict{}, errors.New("feedback triage verdict missing summary")
	}
	return verdict, nil
}

func normalizeFeedbackTriageVerdict(v feedbackTriageVerdict) feedbackTriageVerdict {
	v.Disposition = strings.ToLower(strings.TrimSpace(v.Disposition))
	v.Category = normalizeFeedbackCategory(v.Category)
	v.MatchedIssueID = strings.TrimSpace(v.MatchedIssueID)
	v.Title = strings.TrimSpace(v.Title)
	v.Severity = cmp.Or(strings.ToLower(strings.TrimSpace(v.Severity)), "medium")
	v.Summary = strings.TrimSpace(v.Summary)
	v.VisualFindings = strings.TrimSpace(v.VisualFindings)
	v.CrashAnalysis = strings.TrimSpace(v.CrashAnalysis)
	v.ReproSteps = strings.TrimSpace(v.ReproSteps)
	v.Expected = strings.TrimSpace(v.Expected)
	v.Actual = strings.TrimSpace(v.Actual)
	v.UserProblem = strings.TrimSpace(v.UserProblem)
	v.Evidence = strings.TrimSpace(v.Evidence)
	v.FixedInRef = strings.TrimSpace(v.FixedInRef)
	v.RecommendedDemoMode = normalizeFeedbackDemoMode(v.RecommendedDemoMode)
	v.RecommendedDemoReason = strings.TrimSpace(v.RecommendedDemoReason)

	var files []string
	for _, f := range v.SuspectedFiles {
		if clean := strings.TrimSpace(f); clean != "" && !slices.Contains(files, clean) {
			files = append(files, clean)
		}
	}
	v.SuspectedFiles = files
	return v
}

func isValidFeedbackDisposition(disp string) bool {
	switch disp {
	case feedbackDispositionNewBug,
		feedbackDispositionNewFeature,
		feedbackDispositionNewImprovement,
		feedbackDispositionDuplicate,
		feedbackDispositionAlreadyFixed,
		feedbackDispositionNonActionable:
		return true
	default:
		return false
	}
}

func isValidFeedbackSeverity(sev string) bool {
	switch sev {
	case "critical", "high", "medium", "low":
		return true
	default:
		return false
	}
}

func normalizeFeedbackCategory(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "bug":
		return "bug"
	case "feature":
		return "feature"
	case "improvement":
		return "improvement"
	default:
		return ""
	}
}

func normalizeFeedbackDemoMode(raw string) string {
	switch workflowrt.NormalizeDemoMode(raw) {
	case workflowrt.DemoModeNone:
		return workflowrt.DemoModeNone
	case workflowrt.DemoModeSnapshot:
		return workflowrt.DemoModeSnapshot
	case workflowrt.DemoModeMotion:
		return workflowrt.DemoModeMotion
	default:
		return ""
	}
}

func applyValidatedTriageVerdict(
	state *feedbackFlowState,
	verdict feedbackTriageVerdict,
	existingIssues []linear.Issue,
) {
	if verdict.MatchedIssueID != "" {
		if matched, ok := matchExistingLinearIssue(existingIssues, verdict.MatchedIssueID); ok {
			verdict.MatchedIssueID = cmp.Or(strings.TrimSpace(matched.Identifier), strings.TrimSpace(matched.ID))
		} else {
			verdict.MatchedIssueID = ""
		}
	}
	if verdict.Disposition == feedbackDispositionDuplicate && verdict.MatchedIssueID == "" {
		verdict.Disposition = fallbackDispositionForUnmatchedDuplicate(state.Kind, verdict)
		state.Trace = append(state.Trace, "triage:unmatched-duplicate-degraded")
	}

	state.Verdict = verdict
	state.Disposition = verdict.Disposition
	state.MatchedIssueID = verdict.MatchedIssueID
	state.Summary = verdict.Summary
	state.Title = verdict.Title
	if state.Title == "" && (isNewIssueDisposition(state.Disposition) || state.Disposition == feedbackDispositionDuplicate) {
		state.Title = synthesizeFeedbackFallbackTitle(*state)
		state.Verdict.Title = state.Title
	}
	state.Trace = append(state.Trace, "triage:"+state.Disposition)
}

func matchExistingLinearIssue(issues []linear.Issue, rawID string) (linear.Issue, bool) {
	target := strings.TrimSpace(rawID)
	if target == "" {
		return linear.Issue{}, false
	}
	for _, iss := range issues {
		if strings.EqualFold(strings.TrimSpace(iss.Identifier), target) ||
			strings.EqualFold(strings.TrimSpace(iss.ID), target) {
			return iss, true
		}
	}
	return linear.Issue{}, false
}

func fallbackDispositionForUnmatchedDuplicate(kind string, v feedbackTriageVerdict) string {
	switch v.Category {
	case "bug":
		return feedbackDispositionNewBug
	case "feature":
		return feedbackDispositionNewFeature
	case "improvement":
		return feedbackDispositionNewImprovement
	}
	if strings.EqualFold(strings.TrimSpace(kind), feedback.KindCrash) ||
		v.CrashAnalysis != "" ||
		v.ReproSteps != "" ||
		v.Actual != "" {
		return feedbackDispositionNewBug
	}
	if v.UserProblem != "" {
		return feedbackDispositionNewImprovement
	}
	return feedbackDispositionNewBug
}

func resolveDuplicateFeedbackDisposition(kind string, v feedbackTriageVerdict, matched linear.Issue) string {
	switch v.Category {
	case "bug":
		return feedbackDispositionNewBug
	case "feature":
		return feedbackDispositionNewFeature
	case "improvement":
		return feedbackDispositionNewImprovement
	}
	if strings.EqualFold(strings.TrimSpace(kind), feedback.KindCrash) ||
		v.CrashAnalysis != "" ||
		v.ReproSteps != "" ||
		v.Actual != "" {
		return feedbackDispositionNewBug
	}
	if v.UserProblem != "" {
		return feedbackDispositionNewImprovement
	}
	switch {
	case matched.HasLabel("Bug"):
		return feedbackDispositionNewBug
	case matched.HasLabel("Improvement"):
		return feedbackDispositionNewImprovement
	case matched.HasLabel("Feature"):
		return feedbackDispositionNewFeature
	default:
		return feedbackDispositionNewBug
	}
}

func isNewIssueDisposition(disp string) bool {
	return disp == feedbackDispositionNewBug ||
		disp == feedbackDispositionNewFeature ||
		disp == feedbackDispositionNewImprovement
}

func synthesizeFeedbackFallbackTitle(state feedbackFlowState) string {
	summaryLine, _, _ := strings.Cut(strings.TrimSpace(state.Summary), "\n")
	if summaryLine != "" {
		return workflowrt.TruncateText(summaryLine, 96)
	}
	return fmt.Sprintf("User feedback (%s %s)", state.Source, state.SubmissionID)
}

func validateFeedbackIntakeGuardrail(projectName, intakeState string, triggerStates []string) error {
	cleanIntake := strings.TrimSpace(intakeState)
	if cleanIntake == "" {
		return fmt.Errorf("project %q feedback.intake_state must not be empty", projectName)
	}
	if strings.EqualFold(cleanIntake, "Todo") || strings.EqualFold(cleanIntake, "Ready") {
		return fmt.Errorf("project %q feedback.intake_state %q violates non-executing intake guardrail (Todo/Ready forbidden)", projectName, cleanIntake)
	}
	for _, st := range triggerStates {
		if strings.EqualFold(cleanIntake, strings.TrimSpace(st)) {
			return fmt.Errorf("project %q feedback.intake_state %q overlaps trigger_states", projectName, cleanIntake)
		}
	}
	return nil
}

func resolveMatchedLinearIssue(ctx context.Context, lin workflowrt.LinearClient, matchedID string) (linear.Issue, bool, error) {
	target := strings.TrimSpace(matchedID)
	if lin == nil || target == "" {
		return linear.Issue{}, false, nil
	}
	iss, err := lin.GetIssue(ctx, target)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not found") {
			return linear.Issue{}, false, nil
		}
		return linear.Issue{}, false, err
	}
	if strings.TrimSpace(iss.ID) == "" && strings.TrimSpace(iss.Identifier) == "" {
		return linear.Issue{}, false, nil
	}
	return iss, true, nil
}

func buildFeedbackIssueLabels(cfg linear.FeedbackConfig, disposition string) []string {
	var out []string
	appendUnique := func(raw string) {
		clean := strings.TrimSpace(raw)
		if clean == "" {
			return
		}
		if !slices.ContainsFunc(out, func(existing string) bool {
			return strings.EqualFold(existing, clean)
		}) {
			out = append(out, clean)
		}
	}
	for _, lbl := range cfg.EffectiveIntakeLabels() {
		appendUnique(lbl)
	}
	switch disposition {
	case feedbackDispositionNewBug:
		appendUnique("Bug")
	case feedbackDispositionNewFeature:
		appendUnique("Feature")
	case feedbackDispositionNewImprovement:
		appendUnique("Improvement")
	}
	return out
}

func createFeedbackIntakeIssue(
	ctx context.Context,
	lin workflowrt.LinearClient,
	cfg linear.ProjectConfig,
	intakeState, marker string,
	state *feedbackFlowState,
) error {
	if lin == nil {
		return errors.New("record-triage: linear client is not configured")
	}
	target, err := lin.ResolveProjectTarget(ctx, state.Project)
	if err != nil {
		return fmt.Errorf("record-triage: resolve Linear project %q: %w", state.Project, err)
	}
	title := cmp.Or(strings.TrimSpace(state.Title), synthesizeFeedbackFallbackTitle(*state))
	body := formatFeedbackIssueBody(*state, intakeState, marker)
	labels := buildFeedbackIssueLabels(cfg.Feedback, state.Disposition)

	created, err := lin.CreateIssue(ctx, linear.CreateIssueInput{
		TeamID:      target.TeamID,
		ProjectID:   target.ProjectID,
		Title:       title,
		Description: body,
		StateName:   intakeState,
		LabelNames:  labels,
		Assignee:    strings.TrimSpace(cfg.Feedback.Assignee),
		Priority:    workflowrt.MapBugSeverityToLinearPriority(state.Verdict.Severity),
	})
	if err != nil {
		return fmt.Errorf("record-triage: create Linear intake issue: %w", err)
	}
	state.Title = cmp.Or(strings.TrimSpace(created.Title), title)
	state.IssueID = cmp.Or(strings.TrimSpace(created.Identifier), strings.TrimSpace(created.ID))
	state.IssueURL = strings.TrimSpace(created.URL)
	state.Trace = append(state.Trace, "record:created:"+state.IssueID)
	return nil
}

func createLinkedFeedbackIntakeIssue(
	ctx context.Context,
	lin workflowrt.LinearClient,
	cfg linear.ProjectConfig,
	intakeState string,
	matched linear.Issue,
	marker string,
	state *feedbackFlowState,
) error {
	if lin == nil {
		return errors.New("record-triage: linear client is not configured")
	}
	target, err := lin.ResolveProjectTarget(ctx, state.Project)
	if err != nil {
		return fmt.Errorf("record-triage: resolve Linear project %q: %w", state.Project, err)
	}
	effectiveDisp := resolveDuplicateFeedbackDisposition(state.Kind, state.Verdict, matched)
	title := cmp.Or(strings.TrimSpace(state.Title), synthesizeFeedbackFallbackTitle(*state))
	body := formatLinkedFeedbackIssueBody(*state, intakeState, matched, effectiveDisp, marker)
	labels := buildFeedbackIssueLabels(cfg.Feedback, effectiveDisp)

	created, err := lin.CreateIssue(ctx, linear.CreateIssueInput{
		TeamID:      target.TeamID,
		ProjectID:   target.ProjectID,
		Title:       title,
		Description: body,
		StateName:   intakeState,
		LabelNames:  labels,
		Assignee:    strings.TrimSpace(cfg.Feedback.Assignee),
		Priority:    workflowrt.MapBugSeverityToLinearPriority(state.Verdict.Severity),
	})
	if err != nil {
		return fmt.Errorf("record-triage: create linked Linear intake issue: %w", err)
	}

	createdID := cmp.Or(strings.TrimSpace(created.ID), strings.TrimSpace(created.Identifier))
	matchedID := cmp.Or(strings.TrimSpace(matched.ID), strings.TrimSpace(matched.Identifier))
	matchedIdent := cmp.Or(strings.TrimSpace(matched.Identifier), matchedID)
	relCreator, ok := lin.(linearRelationCreator)
	if !ok {
		return errors.New("record-triage: linear relation client is not configured")
	}
	if err := relCreator.CreateIssueRelation(ctx, createdID, matchedID, linear.RelationRelated); err != nil {
		return fmt.Errorf("record-triage: link %s to %s: %w", cmp.Or(created.Identifier, createdID), matchedIdent, err)
	}

	state.Title = cmp.Or(strings.TrimSpace(created.Title), title)
	state.IssueID = cmp.Or(strings.TrimSpace(created.Identifier), createdID)
	state.IssueURL = strings.TrimSpace(created.URL)
	state.MatchedIssueID = matchedIdent
	state.Trace = append(state.Trace, "record:created:"+state.IssueID, "record:linked:"+matchedIdent)
	return nil
}

func postFeedbackAlreadyFixedComment(
	ctx context.Context,
	lin workflowrt.LinearClient,
	matched linear.Issue,
	marker string,
	state *feedbackFlowState,
) error {
	commenter, ok := lin.(linearCommentCreator)
	if lin == nil || !ok {
		return errors.New("record-triage: linear comment client is not configured")
	}
	targetID := cmp.Or(strings.TrimSpace(matched.ID), strings.TrimSpace(matched.Identifier))
	body := formatFeedbackAlreadyFixedComment(*state, marker)
	if _, err := commenter.CreateComment(ctx, linear.CommentInput{
		IssueID:      targetID,
		Body:         body,
		CreateAsUser: feedbackTriagePersona,
	}); err != nil {
		return fmt.Errorf("record-triage: post already-fixed comment on %s: %w", cmp.Or(matched.Identifier, targetID), err)
	}
	state.IssueID = cmp.Or(strings.TrimSpace(matched.Identifier), targetID)
	state.IssueURL = strings.TrimSpace(matched.URL)
	state.Trace = append(state.Trace, "record:already-fixed-comment:"+state.IssueID)
	return nil
}

func formatFeedbackTargetFlow(disposition string) string {
	switch disposition {
	case feedbackDispositionNewBug:
		return "bug-flow"
	case feedbackDispositionNewImprovement:
		return "fast-track dev-flow"
	default:
		return "dev-flow"
	}
}

func writeFeedbackDemoModeBullet(b *strings.Builder, v feedbackTriageVerdict) {
	if v.RecommendedDemoMode == "" {
		return
	}
	if v.RecommendedDemoReason != "" {
		fmt.Fprintf(b, "- **Recommended Demo Mode:** `%s` — %s\n", v.RecommendedDemoMode, v.RecommendedDemoReason)
		return
	}
	fmt.Fprintf(b, "- **Recommended Demo Mode:** `%s`\n", v.RecommendedDemoMode)
}

func writeFeedbackDemoModeMarker(b *strings.Builder, v feedbackTriageVerdict) {
	if v.RecommendedDemoMode == "" {
		return
	}
	fmt.Fprintf(b, "\n<!-- hatchery:demo-mode:%s -->", v.RecommendedDemoMode)
}

func formatFeedbackIssueBody(state feedbackFlowState, intakeState, marker string) string {
	var b strings.Builder
	targetFlow := formatFeedbackTargetFlow(state.Disposition)
	fmt.Fprintf(&b, "> [!NOTE]\n> **Triaged User Feedback (`%s`):** Review below and move to **Todo** to trigger **%s**.\n\n",
		intakeState, targetFlow)

	writeFeedbackTesterQuote(&b, state.Submission.Comment)
	fmt.Fprintf(&b, "### Agent Triage Summary\n\n- **Disposition:** `%s`\n- **Severity:** `%s`\n",
		state.Disposition, cmp.Or(state.Verdict.Severity, "medium"))
	writeFeedbackDemoModeBullet(&b, state.Verdict)
	fmt.Fprintf(&b, "\n%s\n\n", state.Verdict.Summary)

	writeFeedbackAnalysisSections(&b, state.Disposition, state.Verdict)
	writeFeedbackSuspectedFiles(&b, state.Verdict.SuspectedFiles)
	writeFeedbackScreenshotsSection(&b, state.Submission.Screenshots)
	writeFeedbackCrashLogDetails(&b, state.Submission.CrashLog)
	writeFeedbackTraceabilityTable(&b, state)
	b.WriteString("\n")
	b.WriteString(marker)
	writeFeedbackDemoModeMarker(&b, state.Verdict)
	return strings.TrimSpace(b.String())
}

func formatLinkedFeedbackIssueBody(
	state feedbackFlowState,
	intakeState string,
	matched linear.Issue,
	effectiveDisp, marker string,
) string {
	var b strings.Builder
	targetFlow := formatFeedbackTargetFlow(effectiveDisp)
	matchedIdent := cmp.Or(strings.TrimSpace(matched.Identifier), strings.TrimSpace(matched.ID))
	matchedRef := formatMatchedIssueMarkdownRef(matched)

	fmt.Fprintf(&b, "> [!NOTE]\n> **Triaged User Feedback (`%s`) — Linked to %s:** Filed as a dedicated feedback issue so follow-ups and tester context stay trackable. Close once **%s** covers it, or move directly to **Todo** to trigger **%s** independently.\n\n",
		intakeState, matchedRef, matchedIdent, targetFlow)

	writeFeedbackTesterQuote(&b, state.Submission.Comment)
	fmt.Fprintf(&b, "### Agent Triage Summary\n\n- **Disposition:** `%s` (related to %s)\n- **Severity:** `%s`\n",
		state.Disposition, matchedRef, cmp.Or(state.Verdict.Severity, "medium"))
	writeFeedbackDemoModeBullet(&b, state.Verdict)
	fmt.Fprintf(&b, "\n%s\n\n", state.Verdict.Summary)

	writeFeedbackAnalysisSections(&b, effectiveDisp, state.Verdict)
	writeFeedbackSuspectedFiles(&b, state.Verdict.SuspectedFiles)
	writeFeedbackScreenshotsSection(&b, state.Submission.Screenshots)
	writeFeedbackCrashLogDetails(&b, state.Submission.CrashLog)
	writeFeedbackTraceabilityTable(&b, state)
	b.WriteString("\n")
	b.WriteString(marker)
	writeFeedbackDemoModeMarker(&b, state.Verdict)
	return strings.TrimSpace(b.String())
}

func formatMatchedIssueMarkdownRef(matched linear.Issue) string {
	ident := cmp.Or(strings.TrimSpace(matched.Identifier), strings.TrimSpace(matched.ID))
	title := strings.TrimSpace(matched.Title)
	url := strings.TrimSpace(matched.URL)
	label := ident
	if title != "" {
		label = fmt.Sprintf("%s (%s)", ident, title)
	}
	if url != "" {
		return fmt.Sprintf("[%s](%s)", ident, url)
	}
	return "**" + label + "**"
}

func formatFeedbackAlreadyFixedComment(state feedbackFlowState, marker string) string {
	var b strings.Builder
	b.WriteString("## Already-Fixed User Feedback Report\n\n")
	versionLabel := formatFeedbackVersionBuild(state.Submission)
	if versionLabel == "" {
		versionLabel = "an earlier build"
	}
	fmt.Fprintf(&b, "External `%s` report `%s` on `%s` hit this already-fixed issue",
		state.Source, state.SubmissionID, versionLabel)
	if ref := strings.TrimSpace(state.Verdict.FixedInRef); ref != "" {
		fmt.Fprintf(&b, " (fixed in `%s`)", ref)
	}
	b.WriteString(".\n\n")
	if state.Verdict.Summary != "" {
		fmt.Fprintf(&b, "**Summary:** %s\n\n", state.Verdict.Summary)
	}
	writeFeedbackTraceabilityTable(&b, state)
	b.WriteString("\n")
	b.WriteString(marker)
	return strings.TrimSpace(b.String())
}

func writeFeedbackTesterQuote(b *strings.Builder, comment string) {
	b.WriteString("### Tester Report\n\n")
	trimmed := strings.TrimSpace(comment)
	if trimmed == "" {
		b.WriteString("_(No comment provided by tester.)_\n\n")
		return
	}
	for line := range strings.SplitSeq(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n") {
		b.WriteString("> ")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
}

func writeFeedbackAnalysisSections(b *strings.Builder, disposition string, v feedbackTriageVerdict) {
	if v.VisualFindings != "" {
		fmt.Fprintf(b, "### Visual Findings\n\n%s\n\n", v.VisualFindings)
	}
	if v.CrashAnalysis != "" {
		fmt.Fprintf(b, "### Crash Analysis\n\n%s\n\n", v.CrashAnalysis)
	}
	if disposition == feedbackDispositionNewBug || v.ReproSteps != "" || v.Expected != "" || v.Actual != "" {
		writeFeedbackReproSection(b, v)
	}
	if v.UserProblem != "" || v.Evidence != "" {
		b.WriteString("### User Problem & Evidence\n\n")
		if v.UserProblem != "" {
			fmt.Fprintf(b, "**User Problem:** %s\n\n", v.UserProblem)
		}
		if v.Evidence != "" {
			fmt.Fprintf(b, "**Evidence:** %s\n\n", v.Evidence)
		}
	}
}

func writeFeedbackReproSection(b *strings.Builder, v feedbackTriageVerdict) {
	if v.ReproSteps == "" && v.Expected == "" && v.Actual == "" {
		return
	}
	b.WriteString("### Reproduction Steps\n\n")
	if v.ReproSteps != "" {
		b.WriteString(v.ReproSteps)
		b.WriteString("\n\n")
	}
	if v.Expected != "" {
		fmt.Fprintf(b, "- **Expected:** %s\n", v.Expected)
	}
	if v.Actual != "" {
		fmt.Fprintf(b, "- **Actual:** %s\n", v.Actual)
	}
	if v.Expected != "" || v.Actual != "" {
		b.WriteByte('\n')
	}
}

func writeFeedbackSuspectedFiles(b *strings.Builder, files []string) {
	if len(files) == 0 {
		return
	}
	b.WriteString("### Suspected Files\n\n")
	for _, f := range files {
		fmt.Fprintf(b, "- `%s`\n", f)
	}
	b.WriteByte('\n')
}

func writeFeedbackScreenshotsSection(b *strings.Builder, shots []feedback.ScreenshotAsset) {
	var urls []string
	for _, s := range shots {
		if u := strings.TrimSpace(s.LinearAssetURL); u != "" {
			urls = append(urls, u)
		}
	}
	if len(urls) == 0 {
		return
	}
	b.WriteString("### Attached Screenshots\n\n")
	for i, u := range urls {
		fmt.Fprintf(b, "![Screenshot %d](%s)\n\n", i+1, u)
	}
}

func writeFeedbackCrashLogDetails(b *strings.Builder, crashLog string) {
	trimmed := strings.TrimSpace(crashLog)
	if trimmed == "" {
		return
	}
	safeLogText := strings.ReplaceAll(trimmed, "~~~~", "~~~ ~")
	safeLogText = strings.ReplaceAll(safeLogText, "</details>", "< /details>")
	b.WriteString("<details><summary>Crash Log Excerpt</summary>\n\n~~~~text\n")
	b.WriteString(safeLogText)
	b.WriteString("\n~~~~\n</details>\n\n")
}

func writeFeedbackTraceabilityTable(b *strings.Builder, state feedbackFlowState) {
	b.WriteString("### Traceability\n\n")
	b.WriteString("| Field | Value |\n| --- | --- |\n")
	fmt.Fprintf(b, "| Source | `%s` (`%s`) |\n", escapeMarkdownTableCell(state.Source), escapeMarkdownTableCell(state.Kind))
	fmt.Fprintf(b, "| External Submission ID | `%s` |\n", escapeMarkdownTableCell(state.SubmissionID))
	if vb := formatFeedbackVersionBuild(state.Submission); vb != "" {
		fmt.Fprintf(b, "| App Version / Build | `%s` |\n", escapeMarkdownTableCell(vb))
	}
	if env := formatFeedbackClientEnv(state.Submission); env != "" {
		fmt.Fprintf(b, "| Device / OS / Locale | %s |\n", escapeMarkdownTableCell(env))
	}
	if tester := formatFeedbackTesterIdentity(state.Submission); tester != "" {
		fmt.Fprintf(b, "| Tester | %s |\n", escapeMarkdownTableCell(tester))
	}
	fmt.Fprintf(b, "| Triaged Against | %s |\n", formatFeedbackTriagedRef(state.BaseBranch, state.HeadSHA, state.HeadCommitCount))
}

func formatFeedbackVersionBuild(sub feedback.Submission) string {
	ver := strings.TrimSpace(sub.AppVersion)
	build := strings.TrimSpace(sub.BuildNumber)
	switch {
	case ver != "" && build != "":
		return fmt.Sprintf("%s (%s)", ver, build)
	case ver != "":
		return ver
	case build != "":
		return "build " + build
	default:
		return ""
	}
}

func formatFeedbackClientEnv(sub feedback.Submission) string {
	var parts []string
	for _, p := range []string{sub.DeviceModel, sub.OSVersion, sub.Locale} {
		if clean := strings.TrimSpace(p); clean != "" {
			parts = append(parts, clean)
		}
	}
	return strings.Join(parts, " / ")
}

func formatFeedbackTesterIdentity(sub feedback.Submission) string {
	name := strings.TrimSpace(sub.TesterName)
	email := strings.TrimSpace(sub.TesterEmail)
	switch {
	case name != "" && email != "":
		return fmt.Sprintf("%s <%s>", name, email)
	case name != "":
		return name
	default:
		return email
	}
}

func formatFeedbackTriagedRef(baseBranch, headSHA string, commitCount int) string {
	branch := cmp.Or(strings.TrimSpace(baseBranch), "main")
	shortSHA := strings.TrimSpace(headSHA)
	if len(shortSHA) > 12 {
		shortSHA = shortSHA[:12]
	}
	switch {
	case shortSHA != "" && commitCount > 0:
		return fmt.Sprintf("`%s` @ `%s` (%d commits)", branch, shortSHA, commitCount)
	case shortSHA != "":
		return fmt.Sprintf("`%s` @ `%s`", branch, shortSHA)
	default:
		return fmt.Sprintf("`%s`", branch)
	}
}

func escapeMarkdownTableCell(raw string) string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(raw), "\r\n", " ")
	cleaned = strings.ReplaceAll(cleaned, "\n", " ")
	return strings.ReplaceAll(cleaned, "|", `\|`)
}

func shouldNotifyFeedbackDisposition(disp string) bool {
	return isNewIssueDisposition(disp) || disp == feedbackDispositionDuplicate
}

func maybeNotifyFeedbackWebhook(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	webhookURL string,
	state *feedbackFlowState,
) {
	if strings.TrimSpace(webhookURL) == "" || !shouldNotifyFeedbackDisposition(state.Disposition) {
		return
	}
	err := feedback.PostWebhookNotification(workflowrt.SafeStdContext(ctx), rt.FeedbackHTTPClient, webhookURL, feedback.NotificationPayload{
		Project:      state.Project,
		Source:       state.Source,
		SubmissionID: state.SubmissionID,
		Disposition:  state.Disposition,
		IssueID:      state.IssueID,
		IssueURL:     state.IssueURL,
		Title:        state.Title,
		Severity:     state.Verdict.Severity,
		AppVersion:   state.Submission.AppVersion,
		BuildNumber:  state.Submission.BuildNumber,
	})
	if err != nil {
		workflowrt.SafeLog(ctx, fmt.Sprintf("[feedback] notify webhook failed (non-fatal): %v", err))
		state.Trace = append(state.Trace, "record:notify-error")
		return
	}
	state.Trace = append(state.Trace, "record:notified")
}

func postFeedbackTriagedScore(ctx hatchet.Context, rt workflowrt.Runtime, state feedbackFlowState) {
	if rt.Langfuse == nil {
		return
	}
	fallbackSession := fmt.Sprintf("%s:%s:%s:%s", feedback.WorkflowName, state.Project, state.Source, state.SubmissionID)
	sessionID := cmp.Or(workflowrt.SafeWorkflowRunID(ctx, ""), fallbackSession)
	traceID := workflowrt.TraceIDFromContext(workflowrt.SafeStdContext(ctx))
	comment := fmt.Sprintf("project=%s source=%s disposition=%s issue=%s",
		state.Project, state.Source, state.Disposition, state.IssueID)
	rt.PostScoreNonFatal(ctx, traceID, sessionID, feedbackScoreTriaged, 1.0, comment)
}
