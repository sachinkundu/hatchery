package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/microvm"
	"hatchery/internal/prompts"
)

func handleApplyChange(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
	if state, skipped, err := skipDevFlowStageIfNeeded(ctx, raw, parent, "apply-change"); err != nil || skipped {
		return state, err
	}
	in := raw.withDefaults()
	state, err := readParentState(ctx, parent)
	if err != nil {
		return devFlowState{}, err
	}
	state.ensureOpenSpecDefaults()
	state.SkipLinear = state.SkipLinear || in.SkipLinear

	codeRT, err := rt.withCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("apply-change: %w", err)
	}
	codeRT.emitPhaseTransition(ctx, state.IssueID, "build", "running", "Implementing change", "apply-change", "")
	if !slices.Contains(state.Trace, "linear:In Progress") {
		if err := codeRT.moveLinear(ctx, state.IssueID, "In Progress", "", ""); err != nil {
			return state, fmt.Errorf("apply-change: move issue to In Progress: %w", err)
		}
		state.Trace = append(state.Trace, "linear:In Progress")
	}

	if err := ensureCodeWorkspace(ctx, codeRT, in, &state); err != nil {
		return state, err
	}
	pendingBundles, err := stageApplyChangeBundles(ctx, codeRT, &state)
	if err != nil {
		return state, err
	}
	if err := runSingleImplementCycleWithBundles(ctx, codeRT, in, &state, "", pendingBundles); err != nil {
		return state, err
	}
	if err := pushImplementationPatch(ctx, codeRT, &state); err != nil {
		return state, err
	}
	if err := refreshProjectRootfsImage(ctx, codeRT, &state); err != nil {
		return state, fmt.Errorf("apply-change: %w", err)
	}
	return state, nil
}

func stageApplyChangeBundles(ctx hatchet.DurableContext, codeRT devFlowRuntime, state *devFlowState) ([]microvm.StreamBundle, error) {
	var pendingBundles []microvm.StreamBundle
	if state.usesMacOSCodeRunner() {
		linearBundle, staged, err := materializeOrStageLinearContextBundle(ctx, codeRT, state, true, linearContextMacOSMaterialized, "", true)
		if err != nil {
			return nil, err
		}
		if staged {
			pendingBundles = append(pendingBundles, linearBundle)
		}
	}
	designBundle, staged, err := materializeOrStageApprovedDesignBundle(ctx, codeRT, state, true)
	if err != nil {
		return nil, err
	}
	if staged {
		pendingBundles = append(pendingBundles, designBundle)
	}
	return pendingBundles, nil
}

func runSingleImplementCycle(
	ctx hatchet.DurableContext,
	codeRT devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	feedback string,
) error {
	return runSingleImplementCycleWithBundles(ctx, codeRT, in, state, feedback, nil)
}

func runSingleImplementCycleWithBundles(
	ctx hatchet.DurableContext,
	codeRT devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	feedback string,
	streamBundles []microvm.StreamBundle,
) error {
	state.ImplCycles++
	implPrompt, err := codeRT.renderPrompt(prompts.Implementer, state.implementerPromptData(feedback))
	if err != nil {
		return err
	}
	implRes, implOut, err := runAgyStepWithAuthEscalation(ctx, codeRT, in, state, agyStepSpec{
		Stage:         "implement",
		Cycle:         state.ImplCycles,
		Model:         in.Models.Implementer,
		Mode:          agyModeAuto,
		PromptName:    prompts.Implementer,
		Prompt:        implPrompt,
		ResumeFrom:    state.codeWorkspaceID(),
		RestoreState:  "In Progress",
		StreamBundles: streamBundles,
	})
	if err != nil {
		return err
	}
	state.recordCodeWorkspaceResult(implRes)
	state.Diff = strings.TrimSpace(implOut.Response)
	state.Trace = append(state.Trace, fmt.Sprintf("implement:%d", state.ImplCycles))
	return nil
}

func pushImplementationPatch(ctx hatchet.Context, codeRT devFlowRuntime, state *devFlowState) error {
	cycle := max(state.ImplCycles, 1)
	pushCmd := buildPushPRCommand(state.Branch, state.IssueID, state.Title)
	pushRes, err := codeRT.sandbox.RunStep(ctx, "push-pr", cycle, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.codeWorkspaceID(),
		Image:       state.effectiveRootfsImage(),
		Credentials: []string{state.gitCredential()},
	})
	if err != nil {
		return fmt.Errorf("push-pr: push commits to %s: %w", state.Branch, err)
	}
	state.recordCodeWorkspaceResult(pushRes)
	if sha := parseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	if files := parseChangedFiles(pushRes.Stdout); len(files) > 0 {
		state.LastChangedFiles = append(state.LastChangedFiles, files...)
	}
	state.Trace = append(state.Trace, "implement:push")
	return nil
}

const (
	// maxMaterializeDesignChunkB64Bytes caps each materialize-approved-design
	// RunStep payload safely below Linux's per-argv MAX_ARG_STRLEN (128 KiB),
	// macOS ARG_MAX (1 MiB), microvm.MaxRequestBytes (2 MiB), and Hatchet gRPC
	// (4 MiB), because both hatchery-guest (/bin/sh -c) and hatchery-macos
	// (/bin/zsh -lc) pass req.Command as a single argv element.
	maxMaterializeDesignChunkB64Bytes = 96 << 10
	approvedDesignBundlesSubdir       = "design-bundles"
)

func isValidApprovedDesignBundleKey(key string) bool {
	if len(key) != 64 {
		return false
	}
	for i := range len(key) {
		c := key[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func saveApprovedDesignBundleFile(trajectoryDir string, rawTarGz []byte) (string, error) {
	cleanDir := strings.TrimSpace(trajectoryDir)
	if cleanDir == "" {
		return "", errors.New("trajectory directory is empty")
	}
	if len(rawTarGz) == 0 {
		return "", errors.New("approved design bundle is empty")
	}
	if int64(len(rawTarGz)) > maxApprovedDesignBundleBytes {
		return "", fmt.Errorf("approved design bundle exceeds %d byte limit (%d bytes)", maxApprovedDesignBundleBytes, len(rawTarGz))
	}

	sum := sha256.Sum256(rawTarGz)
	key := hex.EncodeToString(sum[:])

	bundleDir := filepath.Join(cleanDir, approvedDesignBundlesSubdir)
	if err := os.MkdirAll(bundleDir, 0o700); err != nil {
		return "", fmt.Errorf("create approved design bundle directory %q: %w", bundleDir, err)
	}

	tmp, err := os.CreateTemp(bundleDir, ".design-bundle-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp approved design bundle file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("chmod temp approved design bundle file: %w", err)
	}
	if _, err := tmp.Write(rawTarGz); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write temp approved design bundle file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temp approved design bundle file: %w", err)
	}

	target := filepath.Join(bundleDir, key+".tar.gz")
	if err := os.Rename(tmpPath, target); err != nil {
		return "", fmt.Errorf("commit approved design bundle %q: %w", target, err)
	}
	cleanup = false
	return key, nil
}

func loadApprovedDesignBundleB64(trajectoryDir string, state devFlowState) (string, error) {
	key := strings.TrimSpace(state.ApprovedDesignBundleKey)
	if key == "" {
		return strings.TrimSpace(state.ApprovedDesignBundleB64), nil
	}
	if !isValidApprovedDesignBundleKey(key) {
		return "", fmt.Errorf("invalid approved design bundle key %q", key)
	}
	cleanDir := strings.TrimSpace(trajectoryDir)
	if cleanDir == "" {
		return "", errors.New("trajectory directory is not configured for approved design bundle")
	}

	bundleDir := filepath.Join(cleanDir, approvedDesignBundlesSubdir)
	f, err := os.OpenInRoot(bundleDir, key+".tar.gz")
	if err != nil {
		return "", fmt.Errorf("open approved design bundle %s: %w", key, err)
	}
	defer func() { _ = f.Close() }()

	rawBytes, err := io.ReadAll(io.LimitReader(f, maxApprovedDesignBundleBytes+1))
	if err != nil {
		return "", fmt.Errorf("read approved design bundle %s: %w", key, err)
	}
	if int64(len(rawBytes)) > maxApprovedDesignBundleBytes {
		return "", fmt.Errorf("approved design bundle %s exceeds %d byte limit", key, maxApprovedDesignBundleBytes)
	}
	sum := sha256.Sum256(rawBytes)
	if gotKey := hex.EncodeToString(sum[:]); gotKey != key {
		return "", fmt.Errorf("approved design bundle %s SHA-256 mismatch (got %s)", key, gotKey)
	}
	return base64.StdEncoding.EncodeToString(rawBytes), nil
}

func materializeApprovedDesignBundle(ctx hatchet.Context, codeRT devFlowRuntime, state *devFlowState) error {
	_, _, err := materializeOrStageApprovedDesignBundle(ctx, codeRT, state, false)
	return err
}

func materializeOrStageApprovedDesignBundle(
	ctx hatchet.Context,
	codeRT devFlowRuntime,
	state *devFlowState,
	deferToNextStep bool,
) (microvm.StreamBundle, bool, error) {
	if !state.HasApprovedDesignMockups ||
		slices.Contains(state.Trace, "design:approved-materialized") ||
		(strings.TrimSpace(state.ApprovedDesignBundleKey) == "" && strings.TrimSpace(state.ApprovedDesignBundleB64) == "") {
		return microvm.StreamBundle{}, false, nil
	}
	if codeRT.sandbox == nil {
		return microvm.StreamBundle{}, false, errors.New("materialize-approved-design: sandbox runner is not configured")
	}
	rawB64, err := loadApprovedDesignBundleB64(codeRT.trajectoryDir, *state)
	if err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-approved-design: %w", err)
	}
	if err := validateApprovedDesignArchive(rawB64, designWalkthroughFile); err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-approved-design: %w", err)
	}
	bundle, err := unpackVisualBundle(rawB64, designWalkthroughFile)
	if err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-approved-design: unpack approved design bundle: %w", err)
	}
	if strings.TrimSpace(bundle.DemoMarkdown) == "" {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-approved-design: approved design bundle missing non-empty %s", designWalkthroughFile)
	}

	if pub, ok := codeRT.sandbox.(macStreamBundlePublisher); ok && pub.SupportsStreamBundles(state.codeWorkspaceID()) {
		return materializeApprovedDesignViaStream(ctx, codeRT, pub, state, bundle, deferToNextStep)
	}

	cleanB64, err := packCleanVisualBundle(bundle, designWalkthroughFile)
	if err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-approved-design: re-pack approved design bundle: %w", err)
	}
	if err := runMaterializeApprovedDesignSteps(ctx, codeRT, state, cleanB64); err != nil {
		return microvm.StreamBundle{}, false, err
	}
	state.Trace = append(state.Trace, "design:approved-materialized")
	state.ApprovedDesignBundleB64 = ""
	return microvm.StreamBundle{}, false, nil
}

func materializeApprovedDesignViaStream(
	ctx hatchet.Context,
	codeRT devFlowRuntime,
	pub macStreamBundlePublisher,
	state *devFlowState,
	bundle demoBundle,
	deferToNextStep bool,
) (microvm.StreamBundle, bool, error) {
	cleanTarGz, err := packCleanVisualBundleBytes(bundle, designWalkthroughFile)
	if err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-approved-design: re-pack approved design bundle: %w", err)
	}
	streamBundle, err := pub.PublishStreamBundle(
		ctx,
		microvm.StreamBundleKindDesign,
		microvm.StreamBundleTargetDesign,
		cleanTarGz,
		maxApprovedDesignBundleBytes,
	)
	if err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-approved-design: %w", err)
	}
	if deferToNextStep {
		state.Trace = append(state.Trace, "design:approved-materialized")
		state.ApprovedDesignBundleB64 = ""
		return streamBundle, true, nil
	}
	res, err := codeRT.sandbox.RunStep(ctx, "materialize-approved-design", 1, microvm.Request{
		Command:       ":",
		ResumeFrom:    state.codeWorkspaceID(),
		Image:         state.effectiveRootfsImage(),
		StreamBundles: []microvm.StreamBundle{streamBundle},
	})
	if err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-approved-design: %w", err)
	}
	state.recordCodeWorkspaceResult(res)
	state.Trace = append(state.Trace, "design:approved-materialized")
	state.ApprovedDesignBundleB64 = ""
	return microvm.StreamBundle{}, false, nil
}

func runMaterializeApprovedDesignSteps(ctx hatchet.Context, codeRT devFlowRuntime, state *devFlowState, cleanB64 string) error {
	if len(cleanB64) <= maxMaterializeDesignChunkB64Bytes {
		res, err := codeRT.sandbox.RunStep(ctx, "materialize-approved-design", 1, microvm.Request{
			Command:    buildMaterializeApprovedDesignCommand(cleanB64),
			ResumeFrom: state.codeWorkspaceID(),
			Image:      state.effectiveRootfsImage(),
		})
		if err != nil {
			return fmt.Errorf("materialize-approved-design: %w", err)
		}
		state.recordCodeWorkspaceResult(res)
		return nil
	}

	chunks := splitMaterializeDesignChunks(cleanB64, maxMaterializeDesignChunkB64Bytes)
	for i := range chunks {
		res, err := codeRT.sandbox.RunStep(ctx, "materialize-approved-design", i+1, microvm.Request{
			Command:    materializeDesignChunkCommand(chunks, i),
			ResumeFrom: state.codeWorkspaceID(),
			Image:      state.effectiveRootfsImage(),
		})
		if err != nil {
			return fmt.Errorf("materialize-approved-design chunk %d/%d: %w", i+1, len(chunks), err)
		}
		state.recordCodeWorkspaceResult(res)
	}
	return nil
}

func splitMaterializeDesignChunks(data string, maxChunkBytes int) []string {
	if maxChunkBytes <= 0 || len(data) <= maxChunkBytes {
		return []string{data}
	}
	chunks := make([]string, 0, (len(data)+maxChunkBytes-1)/maxChunkBytes)
	for start := 0; start < len(data); start += maxChunkBytes {
		end := min(start+maxChunkBytes, len(data))
		chunks = append(chunks, data[start:end])
	}
	return chunks
}

func materializeDesignChunkCommand(chunks []string, idx int) string {
	switch idx {
	case 0:
		return buildMaterializeApprovedDesignChunkStartCommand(chunks[idx])
	case len(chunks) - 1:
		return buildMaterializeApprovedDesignChunkFinishCommand(chunks[idx])
	default:
		return buildMaterializeApprovedDesignChunkAppendCommand(chunks[idx])
	}
}

func packCleanVisualBundle(bundle demoBundle, markdownFile string) (string, error) {
	raw, err := packCleanVisualBundleBytes(bundle, markdownFile)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

func packCleanVisualBundleBytes(bundle demoBundle, markdownFile string) ([]byte, error) {
	if !isSafeFlatArchiveFilename(markdownFile) {
		return nil, fmt.Errorf("invalid visual bundle markdown filename %q", markdownFile)
	}
	md := strings.TrimSpace(bundle.DemoMarkdown)
	if md == "" {
		return nil, fmt.Errorf("visual bundle missing non-empty %s", markdownFile)
	}
	if len(bundle.Assets) > maxDemoAssets {
		return nil, fmt.Errorf("visual bundle has %d assets (max %d)", len(bundle.Assets), maxDemoAssets)
	}

	mdBytes := []byte(md + "\n")
	assets, totalPayloadBytes, err := validateAndSortBundleAssets(bundle.Assets, int64(len(mdBytes)))
	if err != nil {
		return nil, err
	}
	if totalPayloadBytes > maxApprovedDesignBundleBytes {
		return nil, fmt.Errorf("visual bundle payload exceeds %d byte limit (%d bytes)", maxApprovedDesignBundleBytes, totalPayloadBytes)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	gz.ModTime = time.Unix(0, 0).UTC()
	gz.OS = 255
	tw := tar.NewWriter(gz)

	if err := writeCleanTarRegularFile(tw, markdownFile, mdBytes); err != nil {
		return nil, err
	}
	for _, asset := range assets {
		if err := writeCleanTarRegularFile(tw, "assets/"+asset.Name, asset.Data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("close visual bundle tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("close visual bundle gzip: %w", err)
	}
	if int64(buf.Len()) > maxApprovedDesignBundleBytes {
		return nil, fmt.Errorf("visual bundle archive exceeds %d byte limit (%d bytes)", maxApprovedDesignBundleBytes, buf.Len())
	}
	return buf.Bytes(), nil
}

func validateAndSortBundleAssets(raw []forge.AttachmentInput, initialBytes int64) ([]forge.AttachmentInput, int64, error) {
	assets := make([]forge.AttachmentInput, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	totalBytes := initialBytes
	for _, asset := range raw {
		if !isSafeFlatArchiveFilename(asset.Name) {
			return nil, 0, fmt.Errorf("invalid visual bundle asset filename %q", asset.Name)
		}
		if !isSupportedDemoMediaExt(asset.Name) {
			return nil, 0, fmt.Errorf("unsupported visual bundle asset extension %q", asset.Name)
		}
		if _, dup := seen[asset.Name]; dup {
			return nil, 0, fmt.Errorf("duplicate visual bundle asset %q", asset.Name)
		}
		if len(asset.Data) == 0 {
			return nil, 0, fmt.Errorf("empty visual bundle asset %q", asset.Name)
		}
		seen[asset.Name] = struct{}{}
		totalBytes += int64(len(asset.Data))
		assets = append(assets, asset)
	}
	slices.SortFunc(assets, func(a, b forge.AttachmentInput) int {
		return strings.Compare(a.Name, b.Name)
	})
	return assets, totalBytes, nil
}

func writeCleanTarRegularFile(tw *tar.Writer, name string, data []byte) error {
	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name,
		Mode:     0o644,
		Size:     int64(len(data)),
		ModTime:  time.Unix(0, 0).UTC(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("write visual bundle header %q: %w", name, err)
	}
	if _, err := tw.Write(data); err != nil {
		return fmt.Errorf("write visual bundle body %q: %w", name, err)
	}
	return nil
}

func validateApprovedDesignArchive(b64, markdownFile string) error {
	if !isSafeFlatArchiveFilename(markdownFile) {
		return fmt.Errorf("invalid markdown filename %q", markdownFile)
	}
	rawArchive, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return fmt.Errorf("decode approved design bundle base64: %w", err)
	}
	if int64(len(rawArchive)) > maxApprovedDesignBundleBytes {
		return fmt.Errorf("approved design bundle exceeds %d byte limit (%d bytes)", maxApprovedDesignBundleBytes, len(rawArchive))
	}
	gz, err := gzip.NewReader(bytes.NewReader(rawArchive))
	if err != nil {
		return fmt.Errorf("open approved design bundle gzip: %w", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(io.LimitReader(gz, maxDemoBundleBytes+1))
	var totalBytes int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read approved design bundle tar: %w", err)
		}
		if err := validateApprovedDesignTarHeader(hdr, markdownFile); err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if err := drainApprovedDesignEntry(tr, hdr, &totalBytes); err != nil {
			return err
		}
	}
	return nil
}

func drainApprovedDesignEntry(tr *tar.Reader, hdr *tar.Header, totalBytes *int64) error {
	if hdr.Size < 0 || hdr.Size > maxApprovedDesignBundleBytes {
		return fmt.Errorf("approved design entry %q exceeds %d byte limit", hdr.Name, maxApprovedDesignBundleBytes)
	}
	n, err := io.Copy(io.Discard, io.LimitReader(tr, maxApprovedDesignBundleBytes+1))
	if err != nil {
		return fmt.Errorf("read approved design entry %q: %w", hdr.Name, err)
	}
	*totalBytes += n
	if *totalBytes > maxApprovedDesignBundleBytes {
		return fmt.Errorf("approved design bundle uncompressed payload exceeds %d byte limit", maxApprovedDesignBundleBytes)
	}
	return nil
}

func validateApprovedDesignTarHeader(hdr *tar.Header, markdownFile string) error {
	switch hdr.Typeflag {
	case tar.TypeSymlink, tar.TypeLink:
		return fmt.Errorf("approved design bundle contains forbidden link entry %q", hdr.Name)
	case tar.TypeDir:
		if !isAllowedApprovedDesignDir(hdr.Name) {
			return fmt.Errorf("approved design bundle contains invalid directory entry %q", hdr.Name)
		}
		return nil
	case tar.TypeReg:
		return validateApprovedDesignFilePath(hdr.Name, markdownFile)
	default:
		return fmt.Errorf("approved design bundle contains unsupported tar entry type %q for %q", hdr.Typeflag, hdr.Name)
	}
}

func isAllowedApprovedDesignDir(raw string) bool {
	if raw == "" || strings.HasPrefix(raw, "/") || strings.Contains(raw, `\`) || strings.Contains(raw, "..") {
		return false
	}
	trimmed := strings.TrimRight(strings.TrimPrefix(raw, "./"), "/")
	return trimmed == "" || trimmed == "." || trimmed == "assets"
}

func validateApprovedDesignFilePath(raw, markdownFile string) error {
	if raw == "" || strings.HasPrefix(raw, "/") || strings.Contains(raw, `\`) || strings.Contains(raw, "..") {
		return fmt.Errorf("approved design bundle contains invalid path %q", raw)
	}
	rel := strings.TrimPrefix(raw, "./")
	if rel == markdownFile {
		return nil
	}
	assetName, isAsset := strings.CutPrefix(rel, "assets/")
	if !isAsset || !isSafeFlatArchiveFilename(assetName) || !isSupportedDemoMediaExt(assetName) {
		return fmt.Errorf("approved design bundle contains invalid entry path %q", raw)
	}
	return nil
}

func isSafeFlatArchiveFilename(name string) bool {
	if name == "" || name != strings.TrimSpace(name) {
		return false
	}
	if name == "." || name == ".." || strings.HasPrefix(name, ".") {
		return false
	}
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}
