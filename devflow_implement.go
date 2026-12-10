package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/microvm"
	"hatchery/internal/prompts"
)

func handleApplyChange(ctx hatchet.DurableContext, raw devFlowInput, parent *hatchet.Task, rt devFlowRuntime) (devFlowState, error) {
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
	if !slices.Contains(state.Trace, "linear:In Progress") {
		if err := codeRT.moveLinear(ctx, state.IssueID, "In Progress", "", ""); err != nil {
			return state, fmt.Errorf("apply-change: move issue to In Progress: %w", err)
		}
		state.Trace = append(state.Trace, "linear:In Progress")
	}

	if err := ensureCodeWorkspace(ctx, codeRT, in, &state); err != nil {
		return state, err
	}
	if err := materializeApprovedDesignBundle(ctx, codeRT, &state); err != nil {
		return state, err
	}
	if err := runSingleImplementCycle(ctx, codeRT, in, &state, ""); err != nil {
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

func runSingleImplementCycle(
	ctx hatchet.DurableContext,
	codeRT devFlowRuntime,
	in devFlowInput,
	state *devFlowState,
	feedback string,
) error {
	state.ImplCycles++
	implPrompt, err := codeRT.renderPrompt(prompts.Implementer, state.implementerPromptData(feedback))
	if err != nil {
		return err
	}
	implRes, implOut, err := runAgyStepWithAuthEscalation(ctx, codeRT, in, state, agyStepSpec{
		Stage:        "implement",
		Cycle:        state.ImplCycles,
		Model:        in.Models.Implementer,
		Mode:         agyModeAuto,
		PromptName:   prompts.Implementer,
		Prompt:       implPrompt,
		ResumeFrom:   state.codeWorkspaceID(),
		RestoreState: "In Progress",
	})
	if err != nil {
		return err
	}
	state.setCodeWorkspaceID(implRes.ID)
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
	state.setCodeWorkspaceID(pushRes.ID)
	if sha := parseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	state.Trace = append(state.Trace, "implement:push")
	return nil
}

func materializeApprovedDesignBundle(ctx hatchet.Context, codeRT devFlowRuntime, state *devFlowState) error {
	if !state.HasApprovedDesignMockups ||
		strings.TrimSpace(state.ApprovedDesignBundleB64) == "" ||
		slices.Contains(state.Trace, "design:approved-materialized") {
		return nil
	}
	if codeRT.sandbox == nil {
		return errors.New("materialize-approved-design: sandbox runner is not configured")
	}
	if err := validateApprovedDesignArchive(state.ApprovedDesignBundleB64, designWalkthroughFile); err != nil {
		return fmt.Errorf("materialize-approved-design: %w", err)
	}
	bundle, err := unpackVisualBundle(state.ApprovedDesignBundleB64, designWalkthroughFile)
	if err != nil {
		return fmt.Errorf("materialize-approved-design: unpack approved design bundle: %w", err)
	}
	if strings.TrimSpace(bundle.DemoMarkdown) == "" {
		return fmt.Errorf("materialize-approved-design: approved design bundle missing non-empty %s", designWalkthroughFile)
	}
	cleanB64, err := packCleanVisualBundle(bundle, designWalkthroughFile)
	if err != nil {
		return fmt.Errorf("materialize-approved-design: re-pack approved design bundle: %w", err)
	}

	res, err := codeRT.sandbox.RunStep(ctx, "materialize-approved-design", 1, microvm.Request{
		Command:    buildMaterializeApprovedDesignCommand(cleanB64),
		ResumeFrom: state.codeWorkspaceID(),
		Image:      state.effectiveRootfsImage(),
	})
	if err != nil {
		return fmt.Errorf("materialize-approved-design: %w", err)
	}
	state.setCodeWorkspaceID(res.ID)
	state.Trace = append(state.Trace, "design:approved-materialized")
	return nil
}

func packCleanVisualBundle(bundle demoBundle, markdownFile string) (string, error) {
	if !isSafeFlatArchiveFilename(markdownFile) {
		return "", fmt.Errorf("invalid visual bundle markdown filename %q", markdownFile)
	}
	md := strings.TrimSpace(bundle.DemoMarkdown)
	if md == "" {
		return "", fmt.Errorf("visual bundle missing non-empty %s", markdownFile)
	}
	if len(bundle.Assets) > maxDemoAssets {
		return "", fmt.Errorf("visual bundle has %d assets (max %d)", len(bundle.Assets), maxDemoAssets)
	}

	mdBytes := []byte(md + "\n")
	assets, totalPayloadBytes, err := validateAndSortBundleAssets(bundle.Assets, int64(len(mdBytes)))
	if err != nil {
		return "", err
	}
	if totalPayloadBytes > maxApprovedDesignBundleBytes {
		return "", fmt.Errorf("visual bundle payload exceeds %d byte limit (%d bytes)", maxApprovedDesignBundleBytes, totalPayloadBytes)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	gz.ModTime = time.Unix(0, 0).UTC()
	gz.OS = 255
	tw := tar.NewWriter(gz)

	if err := writeCleanTarRegularFile(tw, markdownFile, mdBytes); err != nil {
		return "", err
	}
	for _, asset := range assets {
		if err := writeCleanTarRegularFile(tw, "assets/"+asset.Name, asset.Data); err != nil {
			return "", err
		}
	}
	if err := tw.Close(); err != nil {
		return "", fmt.Errorf("close visual bundle tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		return "", fmt.Errorf("close visual bundle gzip: %w", err)
	}
	if int64(buf.Len()) > maxApprovedDesignBundleBytes {
		return "", fmt.Errorf("visual bundle archive exceeds %d byte limit (%d bytes)", maxApprovedDesignBundleBytes, buf.Len())
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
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
