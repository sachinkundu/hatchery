package devflow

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
	"hatchery/internal/workflowrt"
)

func handleApplyChange(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	if state, skipped, err := skipDevFlowStageIfNeeded(ctx, raw, parent, "apply-change"); err != nil || skipped {
		return state, err
	}
	in := raw.WithDefaults()
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	state.EnsureOpenSpecDefaults()
	state.SkipLinear = state.SkipLinear || in.SkipLinear

	codeRT, err := rt.WithCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("apply-change: %w", err)
	}
	codeRT.EmitPhaseTransition(ctx, state.IssueID, "build", "running", "Implementing change", "apply-change", "")
	if !slices.Contains(state.Trace, "linear:In Progress") {
		if err := codeRT.MoveLinear(ctx, state.IssueID, "In Progress", "", ""); err != nil {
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
	maybeAutoDowngradeFastTrackDemoMode(ctx, in, &state)
	if err := workflowrt.RefreshProjectRootfsImage(ctx, codeRT, &state); err != nil {
		return state, fmt.Errorf("apply-change: %w", err)
	}
	return state, nil
}

func stageApplyChangeBundles(ctx hatchet.DurableContext, codeRT workflowrt.Runtime, state *workflowrt.DevFlowState) ([]microvm.StreamBundle, error) {
	var pendingBundles []microvm.StreamBundle
	if state.UsesMacOSCodeRunner() {
		linearBundle, staged, err := workflowrt.MaterializeOrStageLinearContextBundle(ctx, codeRT, state, true, workflowrt.LinearContextMacOSMaterialized, "", true)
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
	codeRT workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	feedback string,
) error {
	return runSingleImplementCycleWithBundles(ctx, codeRT, in, state, feedback, nil)
}

func runSingleImplementCycleWithBundles(
	ctx hatchet.DurableContext,
	codeRT workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	feedback string,
	streamBundles []microvm.StreamBundle,
) error {
	state.ImplCycles++
	implPrompt, err := codeRT.RenderPrompt(prompts.Implementer, state.ImplementerPromptData(feedback))
	if err != nil {
		return err
	}
	implRes, implOut, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, codeRT, in, state, workflowrt.AgyStepSpec{
		Stage:         "implement",
		Cycle:         state.ImplCycles,
		Model:         in.Models.Implementer,
		Mode:          workflowrt.AgyModeAuto,
		PromptName:    prompts.Implementer,
		Prompt:        implPrompt,
		ResumeFrom:    state.CodeWorkspaceID(),
		RestoreState:  "In Progress",
		StreamBundles: streamBundles,
	})
	if err != nil {
		return err
	}
	state.RecordCodeWorkspaceResult(implRes)
	state.Diff = strings.TrimSpace(implOut.Response)
	state.Trace = append(state.Trace, fmt.Sprintf("implement:%d", state.ImplCycles))
	return nil
}

func pushImplementationPatch(ctx hatchet.Context, codeRT workflowrt.Runtime, state *workflowrt.DevFlowState) error {
	cycle := max(state.ImplCycles, 1)
	pushCmd := workflowrt.BuildPushPRCommand(state.Branch, state.IssueID, state.Title)
	pushRes, err := codeRT.Sandbox.RunStep(ctx, "push-pr", cycle, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.CodeWorkspaceID(),
		Image:       state.EffectiveRootfsImage(),
		Credentials: []string{state.GitCredential()},
	})
	if err != nil {
		return fmt.Errorf("push-pr: push commits to %s: %w", state.Branch, err)
	}
	state.RecordCodeWorkspaceResult(pushRes)
	if sha := workflowrt.ParseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	if files := workflowrt.ParseChangedFiles(pushRes.Stdout); len(files) > 0 {
		state.LastChangedFiles = append(state.LastChangedFiles, files...)
	}
	state.Trace = append(state.Trace, "implement:push")
	return nil
}

const (
	// workflowrt.MaxMaterializeDesignChunkB64Bytes caps each materialize-approved-design
	// RunStep payload safely below Linux's per-argv MAX_ARG_STRLEN (128 KiB),
	// macOS ARG_MAX (1 MiB), microvm.MaxRequestBytes (2 MiB), and Hatchet gRPC
	// (4 MiB), because both hatchery-guest (/bin/sh -c) and hatchery-macos
	// (/bin/zsh -lc) pass req.Command as a single argv element.
	approvedDesignBundlesSubdir = "design-bundles"
)

func saveApprovedDesignBundleFile(trajectoryDir string, rawTarGz []byte) (string, error) {
	cleanDir := strings.TrimSpace(trajectoryDir)
	if cleanDir == "" {
		return "", errors.New("trajectory directory is empty")
	}
	if len(rawTarGz) == 0 {
		return "", errors.New("approved design bundle is empty")
	}
	if int64(len(rawTarGz)) > workflowrt.MaxApprovedDesignBundleBytes {
		return "", fmt.Errorf("approved design bundle exceeds %d byte limit (%d bytes)", workflowrt.MaxApprovedDesignBundleBytes, len(rawTarGz))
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

func loadApprovedDesignBundleB64(trajectoryDir string, state workflowrt.DevFlowState) (string, error) {
	key := strings.TrimSpace(state.ApprovedDesignBundleKey)
	if key == "" {
		return strings.TrimSpace(state.ApprovedDesignBundleB64), nil
	}
	if !workflowrt.IsValidApprovedDesignBundleKey(key) {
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

	rawBytes, err := io.ReadAll(io.LimitReader(f, workflowrt.MaxApprovedDesignBundleBytes+1))
	if err != nil {
		return "", fmt.Errorf("read approved design bundle %s: %w", key, err)
	}
	if int64(len(rawBytes)) > workflowrt.MaxApprovedDesignBundleBytes {
		return "", fmt.Errorf("approved design bundle %s exceeds %d byte limit", key, workflowrt.MaxApprovedDesignBundleBytes)
	}
	sum := sha256.Sum256(rawBytes)
	if gotKey := hex.EncodeToString(sum[:]); gotKey != key {
		return "", fmt.Errorf("approved design bundle %s SHA-256 mismatch (got %s)", key, gotKey)
	}
	return base64.StdEncoding.EncodeToString(rawBytes), nil
}

func materializeApprovedDesignBundle(ctx hatchet.Context, codeRT workflowrt.Runtime, state *workflowrt.DevFlowState) error {
	_, _, err := materializeOrStageApprovedDesignBundle(ctx, codeRT, state, false)
	return err
}

func materializeOrStageApprovedDesignBundle(
	ctx hatchet.Context,
	codeRT workflowrt.Runtime,
	state *workflowrt.DevFlowState,
	deferToNextStep bool,
) (microvm.StreamBundle, bool, error) {
	if !state.HasApprovedDesignMockups ||
		slices.Contains(state.Trace, "design:approved-materialized") ||
		(strings.TrimSpace(state.ApprovedDesignBundleKey) == "" && strings.TrimSpace(state.ApprovedDesignBundleB64) == "") {
		return microvm.StreamBundle{}, false, nil
	}
	if codeRT.Sandbox == nil {
		return microvm.StreamBundle{}, false, errors.New("materialize-approved-design: sandbox runner is not configured")
	}
	rawB64, err := loadApprovedDesignBundleB64(codeRT.TrajectoryDir, *state)
	if err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-approved-design: %w", err)
	}
	if err := validateApprovedDesignArchive(rawB64, microvm.StreamBundleDesignWalkthroughFile); err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-approved-design: %w", err)
	}
	bundle, err := unpackVisualBundle(rawB64, microvm.StreamBundleDesignWalkthroughFile)
	if err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-approved-design: unpack approved design bundle: %w", err)
	}
	if strings.TrimSpace(bundle.DemoMarkdown) == "" {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-approved-design: approved design bundle missing non-empty %s", microvm.StreamBundleDesignWalkthroughFile)
	}

	if pub, ok := codeRT.Sandbox.(workflowrt.MacStreamBundlePublisher); ok && pub.SupportsStreamBundles(state.CodeWorkspaceID()) {
		return materializeApprovedDesignViaStream(ctx, codeRT, pub, state, bundle, deferToNextStep)
	}

	cleanB64, err := packCleanVisualBundle(bundle, microvm.StreamBundleDesignWalkthroughFile)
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
	codeRT workflowrt.Runtime,
	pub workflowrt.MacStreamBundlePublisher,
	state *workflowrt.DevFlowState,
	bundle demoBundle,
	deferToNextStep bool,
) (microvm.StreamBundle, bool, error) {
	cleanTarGz, err := packCleanVisualBundleBytes(bundle, microvm.StreamBundleDesignWalkthroughFile)
	if err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-approved-design: re-pack approved design bundle: %w", err)
	}
	streamBundle, err := pub.PublishStreamBundle(
		ctx,
		microvm.StreamBundleKindDesign,
		microvm.StreamBundleTargetDesign,
		cleanTarGz,
		workflowrt.MaxApprovedDesignBundleBytes,
	)
	if err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-approved-design: %w", err)
	}
	if deferToNextStep {
		state.Trace = append(state.Trace, "design:approved-materialized")
		state.ApprovedDesignBundleB64 = ""
		return streamBundle, true, nil
	}
	res, err := codeRT.Sandbox.RunStep(ctx, "materialize-approved-design", 1, microvm.Request{
		Command:       ":",
		ResumeFrom:    state.CodeWorkspaceID(),
		Image:         state.EffectiveRootfsImage(),
		StreamBundles: []microvm.StreamBundle{streamBundle},
	})
	if err != nil {
		return microvm.StreamBundle{}, false, fmt.Errorf("materialize-approved-design: %w", err)
	}
	state.RecordCodeWorkspaceResult(res)
	state.Trace = append(state.Trace, "design:approved-materialized")
	state.ApprovedDesignBundleB64 = ""
	return microvm.StreamBundle{}, false, nil
}

func runMaterializeApprovedDesignSteps(ctx hatchet.Context, codeRT workflowrt.Runtime, state *workflowrt.DevFlowState, cleanB64 string) error {
	if len(cleanB64) <= workflowrt.MaxMaterializeDesignChunkB64Bytes {
		res, err := codeRT.Sandbox.RunStep(ctx, "materialize-approved-design", 1, microvm.Request{
			Command:    workflowrt.BuildMaterializeApprovedDesignCommand(cleanB64),
			ResumeFrom: state.CodeWorkspaceID(),
			Image:      state.EffectiveRootfsImage(),
		})
		if err != nil {
			return fmt.Errorf("materialize-approved-design: %w", err)
		}
		state.RecordCodeWorkspaceResult(res)
		return nil
	}

	chunks := workflowrt.SplitMaterializeDesignChunks(cleanB64, workflowrt.MaxMaterializeDesignChunkB64Bytes)
	for i := range chunks {
		res, err := codeRT.Sandbox.RunStep(ctx, "materialize-approved-design", i+1, microvm.Request{
			Command:    workflowrt.MaterializeDesignChunkCommand(chunks, i),
			ResumeFrom: state.CodeWorkspaceID(),
			Image:      state.EffectiveRootfsImage(),
		})
		if err != nil {
			return fmt.Errorf("materialize-approved-design chunk %d/%d: %w", i+1, len(chunks), err)
		}
		state.RecordCodeWorkspaceResult(res)
	}
	return nil
}

func packCleanVisualBundle(bundle demoBundle, markdownFile string) (string, error) {
	raw, err := packCleanVisualBundleBytes(bundle, markdownFile)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

func packCleanVisualBundleBytes(bundle demoBundle, markdownFile string) ([]byte, error) {
	if !workflowrt.IsSafeFlatArchiveFilename(markdownFile) {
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
	if totalPayloadBytes > workflowrt.MaxApprovedDesignBundleBytes {
		return nil, fmt.Errorf("visual bundle payload exceeds %d byte limit (%d bytes)", workflowrt.MaxApprovedDesignBundleBytes, totalPayloadBytes)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	gz.ModTime = time.Unix(0, 0).UTC()
	gz.OS = 255
	tw := tar.NewWriter(gz)

	if err := workflowrt.WriteCleanTarRegularFile(tw, markdownFile, mdBytes); err != nil {
		return nil, err
	}
	for _, asset := range assets {
		if err := workflowrt.WriteCleanTarRegularFile(tw, "assets/"+asset.Name, asset.Data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("close visual bundle tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("close visual bundle gzip: %w", err)
	}
	if int64(buf.Len()) > workflowrt.MaxApprovedDesignBundleBytes {
		return nil, fmt.Errorf("visual bundle archive exceeds %d byte limit (%d bytes)", workflowrt.MaxApprovedDesignBundleBytes, buf.Len())
	}
	return buf.Bytes(), nil
}

func validateAndSortBundleAssets(raw []forge.AttachmentInput, initialBytes int64) ([]forge.AttachmentInput, int64, error) {
	assets := make([]forge.AttachmentInput, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	totalBytes := initialBytes
	for _, asset := range raw {
		if !workflowrt.IsSafeFlatArchiveFilename(asset.Name) {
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

func validateApprovedDesignArchive(b64, markdownFile string) error {
	if !workflowrt.IsSafeFlatArchiveFilename(markdownFile) {
		return fmt.Errorf("invalid markdown filename %q", markdownFile)
	}
	rawArchive, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return fmt.Errorf("decode approved design bundle base64: %w", err)
	}
	if int64(len(rawArchive)) > workflowrt.MaxApprovedDesignBundleBytes {
		return fmt.Errorf("approved design bundle exceeds %d byte limit (%d bytes)", workflowrt.MaxApprovedDesignBundleBytes, len(rawArchive))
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
	if hdr.Size < 0 || hdr.Size > workflowrt.MaxApprovedDesignBundleBytes {
		return fmt.Errorf("approved design entry %q exceeds %d byte limit", hdr.Name, workflowrt.MaxApprovedDesignBundleBytes)
	}
	n, err := io.Copy(io.Discard, io.LimitReader(tr, workflowrt.MaxApprovedDesignBundleBytes+1))
	if err != nil {
		return fmt.Errorf("read approved design entry %q: %w", hdr.Name, err)
	}
	*totalBytes += n
	if *totalBytes > workflowrt.MaxApprovedDesignBundleBytes {
		return fmt.Errorf("approved design bundle uncompressed payload exceeds %d byte limit", workflowrt.MaxApprovedDesignBundleBytes)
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
	if !isAsset || !workflowrt.IsSafeFlatArchiveFilename(assetName) || !isSupportedDemoMediaExt(assetName) {
		return fmt.Errorf("approved design bundle contains invalid entry path %q", raw)
	}
	return nil
}
