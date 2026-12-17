package devflow

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/cockpit"
	"hatchery/internal/forge"
	"hatchery/internal/microvm"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
)

const (
	demoSubdir              = microvm.ScratchSubpathDemo
	demoScriptSubpath       = demoSubdir + "/run.sh"
	demoMarkdownSubpath     = demoSubdir + "/demo.md"
	demoAssetsSubpath       = demoSubdir + "/assets"
	designBundleBaseSubdir  = microvm.ScratchSubpathDesign
	demoScriptDisplayPath   = "$" + microvm.EnvScratchDir + "/" + demoScriptSubpath
	demoMarkdownDisplayPath = "$" + microvm.EnvScratchDir + "/" + demoMarkdownSubpath
	demoAssetsDisplayPath   = "$" + microvm.EnvScratchDir + "/" + demoAssetsSubpath
	demoBundleMarkerPrefix  = "DEMO_BUNDLE_B64="
	visualBundleMarker      = "VISUAL_BUNDLE_B64="
	maxDemoBundleBytes      = 32 << 20
	maxDemoAssetBytes       = 8 << 20
	maxDemoMarkdownBytes    = 512 << 10
	maxDemoAssets           = 32
)

var (
	mdLinkPattern = regexp.MustCompile(`(!?)\[([^\]]*)\]\(([^)\s]+)\)`)
)

func handlePlanDemo(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	if state, skipped, err := skipDevFlowStageIfNeeded(ctx, raw, parent, "plan-demo"); err != nil || skipped {
		return state, err
	}
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	if workflowrt.NormalizeDemoMode(state.DemoMode) == workflowrt.DemoModeNone {
		ctx.Log(fmt.Sprintf("[skip:plan-demo] demo_mode=none (%s); skipping demo planning", state.DemoModeReason))
		state.Trace = append(state.Trace, "skip:plan-demo:no-demo")
		return state, nil
	}
	if rt.Sandbox == nil {
		return workflowrt.DevFlowState{}, errors.New("plan-demo: sandbox runner is not configured")
	}
	in, err := rt.ResolveDevFlowInputForState(raw, state)
	if err != nil {
		return state, fmt.Errorf("plan-demo: %w", err)
	}
	state.EnsureOpenSpecDefaults()
	state.SkipLinear = state.SkipLinear || in.SkipLinear
	rt = rt.WithLinearFor(state.SkipLinear).WithProjectImage(state.PlanningRootfsImage())
	rt.EmitPhaseTransition(ctx, state.IssueID, "specs", "running", "Planning visual demo", "plan-demo", "")

	if state.FastTrack {
		if err := runFastTrackPlanDemo(ctx, rt, in, &state); err != nil {
			return state, err
		}
		rt.EmitPhaseTransition(ctx, state.IssueID, "specs", "done", "Visual demo evaluated", "plan-demo", state.EffectiveDemoMode())
		return state, nil
	}

	if err := runPlanDemoLoop(ctx, rt, in, &state); err != nil {
		return state, err
	}
	rt.EmitPhaseTransition(ctx, state.IssueID, "specs", "done", "Visual demo planned", "plan-demo", "")
	return state, nil
}

func runPlanDemoLoop(ctx hatchet.DurableContext, rt workflowrt.Runtime, in workflowrt.DevFlowInput, state *workflowrt.DevFlowState) error {
	var feedback string
	for cycle := 1; cycle <= in.MaxPlanCycles; cycle++ {
		state.DemoPlanCycles++
		promptText, err := rt.RenderPrompt(prompts.DemoPlanner, state.DemoPlannerPromptData(feedback))
		if err != nil {
			return err
		}
		res, _, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, rt, in, state, workflowrt.AgyStepSpec{
			Stage:        "plan-demo",
			Cycle:        state.DemoPlanCycles,
			Model:        in.Models.DemoPlanner,
			Mode:         workflowrt.AgyModeAuto,
			PromptName:   prompts.DemoPlanner,
			Prompt:       promptText,
			ResumeFrom:   state.WorkspaceJobID,
			Image:        state.PlanningRootfsImage(),
			RestoreState: "Planning",
		})
		if err != nil {
			return err
		}
		if res.ID != "" {
			state.WorkspaceJobID = res.ID
		}
		state.Trace = append(state.Trace, fmt.Sprintf("plan-demo:%d", state.DemoPlanCycles))

		valFeedback, ok := runDemoPlanValidation(ctx, rt, state)
		if ok {
			state.Trace = append(state.Trace, fmt.Sprintf("demo-plan-validate:%d:pass", state.DemoPlanCycles))
			rt.RecordStageFirstPass(ctx, "plan-demo", cycle, true)
			return nil
		}
		state.Trace = append(state.Trace, fmt.Sprintf("demo-plan-validate:%d:revise", state.DemoPlanCycles))
		feedback = valFeedback
	}
	rt.RecordStageFirstPass(ctx, "plan-demo", in.MaxPlanCycles, false)
	return fmt.Errorf("plan-demo: demo plan validation failed after %d cycle(s): %s", in.MaxPlanCycles, feedback)
}

func runDemoPlanValidation(ctx hatchet.Context, rt workflowrt.Runtime, state *workflowrt.DevFlowState) (string, bool) {
	res, runErr := rt.Sandbox.RunStep(ctx, "demo-plan-validate", state.DemoPlanCycles, microvm.Request{
		Command:    buildValidateDemoPlanCommand(state.ChangeID, state.ChangeDir),
		ResumeFrom: state.WorkspaceJobID,
		Image:      state.PlanningRootfsImage(),
	})
	if res.ID != "" && runErr == nil {
		state.WorkspaceJobID = res.ID
		return "", true
	}
	stdout, stderr := workflowrt.ReadFullStepLogs(ctx, rt.Sandbox, res)
	msg := strings.TrimSpace(stdout + "\n" + stderr)
	if msg == "" && runErr != nil {
		msg = runErr.Error()
	}
	return "Demo plan validation failed:\n" + msg, false
}

func runSandboxedDemoVerify(
	ctx hatchet.DurableContext,
	codeRT workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	cycle int,
	restoreState string,
) (workflowrt.ReviewVerdict, error) {
	return runSandboxedDemoVerifyWithMode(ctx, codeRT, in, state, cycle, restoreState, true)
}

func runSandboxedDemoVerifyWithMode(
	ctx hatchet.DurableContext,
	codeRT workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	cycle int,
	restoreState string,
	cleanSlate bool,
) (workflowrt.ReviewVerdict, error) {
	demoCmd := buildDemoReplayCommand()
	stepTitle := "Replay visual demo"
	if !cleanSlate {
		demoCmd = buildIncrementalDemoReplayCommand()
		stepTitle = "Verify updated visual demo"
	}
	codeRT.EmitLedgerStep(ctx, state.IssueID, cockpit.LedgerStepPayload{
		Phase:  "build",
		StepID: "demo-run",
		Title:  stepTitle,
		State:  "running",
	})
	runRes, runErr := codeRT.Sandbox.RunStep(ctx, "demo-run", cycle, microvm.Request{
		Command:    demoCmd,
		ResumeFrom: state.CodeWorkspaceID(),
		Image:      state.EffectiveRootfsImage(),
	})
	state.RecordCodeWorkspaceResult(runRes)
	if runErr != nil {
		stdout, stderr := workflowrt.ReadFullStepLogs(ctx, codeRT.Sandbox, runRes)
		detail := strings.TrimSpace(strings.TrimSpace(stdout) + "\n" + strings.TrimSpace(stderr))
		if detail == "" {
			detail = runErr.Error()
		}
		state.Trace = append(state.Trace, fmt.Sprintf("demo-run:%d:fail", cycle))
		codeRT.EmitLedgerStep(ctx, state.IssueID, cockpit.LedgerStepPayload{
			Phase:    "build",
			StepID:   "demo-run",
			Title:    "Replay visual demo",
			Subtitle: "Clean-slate demo script failed",
			State:    "failed",
		})
		return workflowrt.ReviewVerdict{
			Verdict:  "revise",
			Summary:  fmt.Sprintf("Demo script (%s) failed clean-slate replay", demoScriptDisplayPath),
			Feedback: fmt.Sprintf("Clean-slate execution of `%s` failed:\n```\n%s\n```", demoScriptDisplayPath, workflowrt.TruncateText(detail, 3000)),
		}, nil
	}
	state.Trace = append(state.Trace, fmt.Sprintf("demo-run:%d:pass", cycle))
	codeRT.EmitLedgerStep(ctx, state.IssueID, cockpit.LedgerStepPayload{
		Phase:  "build",
		StepID: "demo-run",
		Title:  "Replay visual demo",
		State:  "done",
	})

	promptText, err := codeRT.RenderPrompt(prompts.DemoVerifier, state.DemoVerifierPromptData(cycle))
	if err != nil {
		return workflowrt.ReviewVerdict{}, err
	}
	_, out, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, codeRT, in, state, workflowrt.AgyStepSpec{
		Stage:        "demo-verify",
		Cycle:        cycle,
		Model:        in.Models.DemoVerifier,
		Mode:         workflowrt.AgyModePlan,
		PromptName:   prompts.DemoVerifier,
		Prompt:       promptText,
		JSONSchema:   workflowrt.ReviewVerdictSchema,
		ResumeFrom:   state.CodeWorkspaceID(),
		RestoreState: restoreState,
	})
	if err != nil {
		return workflowrt.ReviewVerdict{}, err
	}
	verdict, err := workflowrt.ParseAgyReviewVerdict(out)
	if err != nil {
		return workflowrt.ReviewVerdict{}, fmt.Errorf("demo-verify cycle %d: %w", cycle, err)
	}
	verdict = triageDemoVerifyVerdict(ctx, state, cycle, verdict)
	state.Trace = append(state.Trace, fmt.Sprintf("demo-verify:%d:%s", cycle, verdict.Verdict))
	codeRT.EmitAdversaryFindings(ctx, state.IssueID, "build", "demo-verify", in.Models.DemoVerifier, verdict, codeRT.VerdictCostUSD(in.Models.DemoVerifier, out))
	return verdict, nil
}

// triageDemoVerifyVerdict prevents non-blocking/minor demo findings from triggering
// an automated fix-and-redemo loop. When demo-verify returns "revise" with only
// non-blocking findings (and no blocking findings or unstructured issues), it converts
// the verdict to "approve" so the notes surface in the PR Review / Demo Walkthrough.
func triageDemoVerifyVerdict(ctx hatchet.Context, state *workflowrt.DevFlowState, cycle int, verdict workflowrt.ReviewVerdict) workflowrt.ReviewVerdict {
	if verdict.Verdict != "revise" {
		return verdict
	}
	classified := workflowrt.ClassifyReviewFindings(verdict)
	if len(classified.Blocking) > 0 {
		if len(classified.NonBlocking) > 0 {
			verdict.Feedback = workflowrt.FormatMixedSeverityFeedback(classified)
			state.Trace = append(state.Trace, fmt.Sprintf("demo-verify:%d:mixed-blocking", cycle))
		}
		return verdict
	}
	if len(classified.NonBlocking) == 0 || len(verdict.Issues) > 0 {
		return verdict
	}
	verdict.Verdict = "approve"
	verdict.Resolution = workflowrt.ReviewResolutionAutoApprovedMinor
	if base := strings.TrimSpace(verdict.Summary); base == "" {
		verdict.Summary = "Approved with non-blocking demo notes"
	} else {
		verdict.Summary = "Approved with non-blocking demo notes: " + base
	}
	state.Trace = append(state.Trace, fmt.Sprintf("demo-verify:%d:non-blocking-approved", cycle))
	if ctx != nil {
		ctx.Log(fmt.Sprintf("[demo-verify] cycle %d: %d non-blocking finding(s) surfaced to PR walkthrough without triggering automated fix loop", cycle, len(classified.NonBlocking)))
	}
	return verdict
}

func collectDemoNonBlockingNotes(verdict workflowrt.ReviewVerdict) []string {
	if verdict.Verdict != "approve" {
		return nil
	}
	var notes []string
	seen := make(map[string]struct{})
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		if _, exists := seen[trimmed]; exists {
			return
		}
		seen[trimmed] = struct{}{}
		notes = append(notes, trimmed)
	}
	for _, n := range verdict.Notes {
		add(n)
	}
	for _, w := range verdict.Warnings {
		trimmed := strings.TrimSpace(w)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(strings.ToLower(trimmed), "warning:") {
			trimmed = "Warning: " + trimmed
		}
		add(trimmed)
	}
	for _, f := range verdict.Findings {
		add(workflowrt.FormatSingleFindingMarkdown(f))
	}
	return notes
}

func refreshDemoAfterCIFix(ctx hatchet.Context, rt workflowrt.Runtime, state *workflowrt.DevFlowState) {
	if state == nil || state.SkipsDemo() {
		return
	}
	codeRT, err := rt.WithCodeRunner(*state)
	if err != nil {
		ctx.Log(fmt.Sprintf("[ci-and-fix] skip post-CI demo refresh: %v", err))
		return
	}
	cycle := max(state.CICycles, 1)
	res, runErr := codeRT.Sandbox.RunStep(ctx, "demo-run", cycle, microvm.Request{
		Command:    buildOptionalDemoReplayCommand(),
		ResumeFrom: state.CodeWorkspaceID(),
		Image:      state.EffectiveRootfsImage(),
	})
	if runErr != nil {
		ctx.Log(fmt.Sprintf("[ci-and-fix] post-CI demo refresh failed (continuing with previous demo): %v", runErr))
		return
	}
	state.RecordCodeWorkspaceResult(res)
	state.Trace = append(state.Trace, "demo-refresh:ci")
}

func combineVerificationFeedback(codeVerdict, demoVerdict workflowrt.ReviewVerdict) string {
	var sections []string
	if codeVerdict.Verdict != "approve" {
		fb := strings.TrimSpace(codeVerdict.Feedback)
		if fb == "" {
			fb = strings.TrimSpace(codeVerdict.Summary)
		}
		if fb != "" {
			sections = append(sections, "### Code / Spec / Security Review Feedback\n\n"+fb)
		}
	}
	if demoVerdict.Verdict != "approve" {
		fb := strings.TrimSpace(demoVerdict.Feedback)
		if fb == "" {
			fb = strings.TrimSpace(demoVerdict.Summary)
		}
		if fb != "" {
			sections = append(sections, "### Demo Verification Feedback\n\n"+fb)
		}
	}
	return strings.Join(sections, "\n\n")
}

type demoBundle struct {
	DemoMarkdown string
	Assets       []forge.AttachmentInput
}

type visualBundleSpec struct {
	StageName    string // e.g. "demo-bundle", "proposal-design-bundle", "design-design-bundle"
	BundleDir    string // scratch-relative: "demo", "design/proposal", "design/design"
	MarkdownFile string // "demo.md" or "walkthrough.md"
	MarkerPrefix string // "DEMO_BUNDLE_B64=" or "VISUAL_BUNDLE_B64="
}

func demoVisualBundleSpec() visualBundleSpec {
	return visualBundleSpec{
		StageName:    "demo-bundle",
		BundleDir:    demoSubdir,
		MarkdownFile: "demo.md",
		MarkerPrefix: demoBundleMarkerPrefix,
	}
}

func designVisualBundleSpec(kind string) visualBundleSpec {
	return visualBundleSpec{
		StageName:    kind + "-design-bundle",
		BundleDir:    path.Join(designBundleBaseSubdir, kind),
		MarkdownFile: microvm.StreamBundleDesignWalkthroughFile,
		MarkerPrefix: visualBundleMarker,
	}
}

func (s visualBundleSpec) effectiveMarkdownFile() string {
	if trimmed := strings.TrimSpace(s.MarkdownFile); trimmed != "" {
		return trimmed
	}
	return "demo.md"
}

func (s visualBundleSpec) effectiveMarkerPrefix() string {
	if s.MarkerPrefix != "" {
		return s.MarkerPrefix
	}
	return visualBundleMarker
}

func (s visualBundleSpec) bundleDirShellPath() string {
	return workflowrt.ScratchShellPath(strings.TrimRight(strings.TrimSpace(s.BundleDir), "/"))
}

func (s visualBundleSpec) markdownShellPath() string {
	return workflowrt.ScratchShellPath(strings.TrimRight(strings.TrimSpace(s.BundleDir), "/"), s.effectiveMarkdownFile())
}

func (s visualBundleSpec) assetsDirShellPath() string {
	return workflowrt.ScratchShellPath(strings.TrimRight(strings.TrimSpace(s.BundleDir), "/"), "assets")
}

func extractVisualBundle(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	workspaceJobID string,
	rootfsImage string,
	spec visualBundleSpec,
	cycle int,
) (demoBundle, string, bool, error) {
	res, err := rt.Sandbox.RunStep(ctx, spec.StageName, max(cycle, 1), microvm.Request{
		Command:    buildVisualBundleCommand(spec),
		ResumeFrom: workspaceJobID,
		Image:      rootfsImage,
	})
	if err != nil {
		return demoBundle{}, "", false, fmt.Errorf("extract %s: %w", spec.StageName, err)
	}
	stdout, _ := workflowrt.ReadFullStepLogs(ctx, rt.Sandbox, res)
	if res.OutputTruncated || (res.StdoutBytes > 0 && int64(len(stdout)) < res.StdoutBytes && strings.Contains(stdout, "[truncated]")) {
		return demoBundle{}, res.ID, false, fmt.Errorf("%s output truncated (%d of %d bytes available)", spec.StageName, len(stdout), res.StdoutBytes)
	}
	b64 := parsePrefixedMarker(stdout, spec.effectiveMarkerPrefix())
	if b64 == "" {
		return demoBundle{}, res.ID, false, nil
	}
	markdownFile := spec.effectiveMarkdownFile()
	bundle, err := unpackVisualBundle(b64, markdownFile)
	if err != nil {
		return demoBundle{}, res.ID, false, fmt.Errorf("unpack %s: %w", spec.StageName, err)
	}
	if strings.TrimSpace(bundle.DemoMarkdown) == "" {
		return demoBundle{}, res.ID, false, fmt.Errorf("unpacked %s is missing non-empty %s", spec.StageName, markdownFile)
	}
	return bundle, res.ID, true, nil
}

func publishDemoToPR(ctx hatchet.Context, codeRT workflowrt.Runtime, provider forge.Provider, state *workflowrt.DevFlowState) (bool, error) {
	if provider == nil || state.PRNumber <= 0 {
		return false, nil
	}
	if needsMaxImplCyclesHandoffBody(*state) {
		prBody := formatMaxImplCyclesHandoffPRBody(*state)
		if _, err := provider.UpdatePRBody(ctx, state.Repo, state.PRNumber, prBody); err != nil {
			return false, fmt.Errorf("publish-demo: update PR #%d handoff body: %w", state.PRNumber, err)
		}
		state.Trace = append(state.Trace, "pr:handoff-max-cycles")
		return false, nil
	}
	if codeRT.Sandbox == nil {
		return false, nil
	}
	cycle := max(state.PRFeedbackCycles+1, 1)
	bundle, newJobID, found, err := extractVisualBundle(ctx, codeRT, state.CodeWorkspaceID(), state.EffectiveRootfsImage(), demoVisualBundleSpec(), cycle)
	if newJobID != "" {
		state.SetCodeWorkspaceID(newJobID)
	}
	if err != nil {
		return false, fmt.Errorf("publish-demo: %w", err)
	}
	if !found {
		return false, nil
	}

	rewritten, err := uploadAndRewriteDemoAssets(ctx, provider, *state, bundle)
	if err != nil {
		return false, err
	}

	prBody := formatDemoPRBody(*state, rewritten)
	if _, err := provider.UpdatePRBody(ctx, state.Repo, state.PRNumber, prBody); err != nil {
		return false, fmt.Errorf("publish-demo: update PR #%d body: %w", state.PRNumber, err)
	}
	state.Trace = append(state.Trace, "pr:demo-published")
	return true, nil
}

func uploadAndRewriteVisualAssets(ctx hatchet.Context, provider forge.Provider, repo, gitProvider string, prNumber int, bundle demoBundle) (string, error) {
	if len(bundle.Assets) == 0 {
		return bundle.DemoMarkdown, nil
	}
	uploaded, err := provider.ReplacePRAttachments(ctx, repo, prNumber, bundle.Assets)
	if errors.Is(err, forge.ErrAttachmentsUnsupported) {
		ctx.Log(fmt.Sprintf("[publish-visual] provider %q does not support PR binary attachments; omitting local media links", gitProvider))
		return stripUnresolvedLocalMediaLinks(bundle.DemoMarkdown), nil
	}
	if err != nil {
		return "", fmt.Errorf("upload PR #%d attachments: %w", prNumber, err)
	}
	urlByName := make(map[string]string, len(uploaded))
	for _, att := range uploaded {
		if att.Name != "" && att.DownloadURL != "" {
			urlByName[att.Name] = att.DownloadURL
		}
	}
	return rewriteDemoAssetLinks(bundle.DemoMarkdown, urlByName), nil
}

func uploadAndRewriteDemoAssets(ctx hatchet.Context, provider forge.Provider, state workflowrt.DevFlowState, bundle demoBundle) (string, error) {
	rewritten, err := uploadAndRewriteVisualAssets(ctx, provider, state.Repo, state.GitProvider, state.PRNumber, bundle)
	if err != nil {
		return "", fmt.Errorf("publish-demo: %w", err)
	}
	return rewritten, nil
}

func unpackVisualBundle(b64, markdownFile string) (demoBundle, error) {
	targetMarkdown, ok := cleanDemoArchivePath(markdownFile)
	if !ok {
		targetMarkdown = "demo.md"
	}
	rawArchive, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return demoBundle{}, fmt.Errorf("decode base64 archive: %w", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(rawArchive))
	if err != nil {
		return demoBundle{}, fmt.Errorf("open gzip stream: %w", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(io.LimitReader(gz, maxDemoBundleBytes))
	var bundle demoBundle
	var totalBytes int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return demoBundle{}, fmt.Errorf("read tar entry: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if err := collectVisualTarEntry(tr, hdr.Name, targetMarkdown, &bundle, &totalBytes); err != nil {
			return demoBundle{}, err
		}
	}
	return bundle, nil
}

func unpackDemoBundle(b64 string) (demoBundle, error) {
	return unpackVisualBundle(b64, "demo.md")
}

func collectVisualTarEntry(tr *tar.Reader, rawName, markdownFile string, bundle *demoBundle, totalBytes *int64) error {
	clean, ok := cleanDemoArchivePath(rawName)
	if !ok {
		return nil
	}
	if clean == markdownFile {
		data, err := readBoundedEntry(tr, maxDemoMarkdownBytes, totalBytes)
		if err != nil {
			return fmt.Errorf("read %s: %w", markdownFile, err)
		}
		bundle.DemoMarkdown = strings.TrimSpace(string(data))
		return nil
	}
	assetRel, isAsset := strings.CutPrefix(clean, "assets/")
	if !isAsset || strings.Contains(assetRel, "/") || strings.HasPrefix(assetRel, ".") || !isSupportedDemoMediaExt(assetRel) {
		return nil
	}
	if len(bundle.Assets) >= maxDemoAssets {
		return fmt.Errorf("visual bundle exceeds max %d assets (extra asset %s)", maxDemoAssets, assetRel)
	}
	data, err := readBoundedEntry(tr, maxDemoAssetBytes, totalBytes)
	if err != nil {
		return fmt.Errorf("read asset %s: %w", assetRel, err)
	}
	if len(data) == 0 {
		return nil
	}
	bundle.Assets = append(bundle.Assets, forge.AttachmentInput{
		Name: assetRel,
		Data: data,
	})
	return nil
}

func readBoundedEntry(r io.Reader, maxEntry int64, totalBytes *int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxEntry+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxEntry {
		return nil, fmt.Errorf("entry exceeds %d byte limit", maxEntry)
	}
	*totalBytes += int64(len(data))
	if *totalBytes > maxDemoBundleBytes {
		return nil, fmt.Errorf("bundle exceeds %d byte limit", maxDemoBundleBytes)
	}
	return data, nil
}

func cleanDemoArchivePath(raw string) (string, bool) {
	trimmed := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/"), "./")
	if trimmed == "" || strings.HasPrefix(trimmed, "/") {
		return "", false
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false
	}
	return cleaned, true
}

func isSupportedDemoMediaExt(name string) bool {
	ext := strings.ToLower(path.Ext(strings.TrimSpace(name)))
	return slices.Contains([]string{".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".mp4", ".webm", ".mov"}, ext)
}

func isDemoVideoExt(name string) bool {
	ext := strings.ToLower(path.Ext(strings.TrimSpace(name)))
	return slices.Contains([]string{".mp4", ".webm", ".mov"}, ext)
}

func rewriteDemoAssetLinks(markdown string, urlByName map[string]string) string {
	return mdLinkPattern.ReplaceAllStringFunc(markdown, func(match string) string {
		parts := mdLinkPattern.FindStringSubmatch(match)
		if len(parts) != 4 {
			return match
		}
		bang, alt, target := parts[1], parts[2], parts[3]
		assetName, ok := extractLocalVisualAssetName(target)
		if !ok {
			return match
		}
		hostedURL, found := urlByName[assetName]
		if !found || hostedURL == "" {
			return match
		}
		if isDemoVideoExt(assetName) {
			label := strings.TrimSpace(alt)
			if label == "" {
				label = assetName
			}
			return fmt.Sprintf("[%s](%s)", label, hostedURL)
		}
		return fmt.Sprintf("%s[%s](%s)", bang, alt, hostedURL)
	})
}

func stripUnresolvedLocalMediaLinks(markdown string) string {
	return mdLinkPattern.ReplaceAllStringFunc(markdown, func(match string) string {
		parts := mdLinkPattern.FindStringSubmatch(match)
		if len(parts) != 4 {
			return match
		}
		_, alt, target := parts[1], parts[2], parts[3]
		assetName, ok := extractLocalVisualAssetName(target)
		if !ok {
			return match
		}
		label := strings.TrimSpace(alt)
		if label == "" {
			label = assetName
		}
		return fmt.Sprintf("*(visual artifact `%s`: %s — binary attachments unsupported on this Git host)*", assetName, label)
	})
}

func extractLocalVisualAssetName(rawTarget string) (string, bool) {
	trimmed := strings.TrimSpace(rawTarget)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "data:") {
		return "", false
	}
	trimmed = strings.TrimPrefix(trimmed, "./")
	for _, prefix := range []string{
		"$" + microvm.EnvScratchDir + "/demo/",
		"$" + microvm.EnvScratchDir + "/design/proposal/",
		"$" + microvm.EnvScratchDir + "/design/design/",
		microvm.GuestScratchDir + "/demo/",
		microvm.GuestScratchDir + "/design/proposal/",
		microvm.GuestScratchDir + "/design/design/",
		".hatchery/demo/",
		".hatchery/design/proposal/",
		".hatchery/design/design/",
	} {
		trimmed = strings.TrimPrefix(trimmed, prefix)
	}
	trimmed = strings.TrimPrefix(trimmed, "assets/")
	cleaned := path.Clean(trimmed)
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.Contains(cleaned, "/") || !isSupportedDemoMediaExt(cleaned) {
		return "", false
	}
	return cleaned, true
}

func formatDemoPRBody(state workflowrt.DevFlowState, demoMarkdown string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(demoMarkdown))
	if len(state.DemoNotes) > 0 {
		var rendered []string
		for _, note := range state.DemoNotes {
			if trimmed := strings.TrimSpace(note); trimmed != "" {
				rendered = append(rendered, "- "+trimmed)
			}
		}
		if len(rendered) > 0 {
			b.WriteString("\n\n### Demo Verification Notes (Non-Blocking)\n\n")
			b.WriteString(strings.Join(rendered, "\n"))
		}
	}

	if included := workflowrt.FormatIncludedIssuesPRSection(state); included != "" {
		b.WriteString("\n\n")
		b.WriteString(included)
	}

	if footer := formatPRReferenceFooter(state); footer != "" {
		b.WriteString("\n\n---\n")
		b.WriteString(footer)
	}
	return b.String()
}

func formatPRReferenceFooter(state workflowrt.DevFlowState) string {
	var refs []string
	if state.IssueURL != "" {
		refs = append(refs, fmt.Sprintf("[Linear %s](%s)", state.IssueID, state.IssueURL))
	} else if state.IssueID != "" {
		refs = append(refs, fmt.Sprintf("**%s**", state.IssueID))
	}
	if state.ProposalPRURL != "" {
		refs = append(refs, fmt.Sprintf("[Proposal PR](%s)", state.ProposalPRURL))
	}
	if state.DesignPRURL != "" {
		refs = append(refs, fmt.Sprintf("[Design PR](%s)", state.DesignPRURL))
	}
	return strings.Join(refs, " · ")
}

func parsePrefixedMarker(stdout, prefix string) string {
	for line := range strings.SplitSeq(stdout, "\n") {
		if val, ok := strings.CutPrefix(strings.TrimSpace(line), prefix); ok {
			return strings.TrimSpace(val)
		}
	}
	return ""
}

func buildValidateDemoPlanCommand(changeID, changeDir string) string {
	planPath := workflowrt.ShellQuote(changeDir + "/demo-plan.md")
	lines := []string{
		"set -eu",
		fmt.Sprintf(`if [ ! -s %s ]; then echo "missing or empty %s/demo-plan.md" >&2; exit 1; fi`, planPath, changeDir),
		`bad=$(git status --porcelain | awk '{print $NF}' | grep -v '^openspec/' || true)`,
		`if [ -n "$bad" ]; then echo "plan-demo modified files outside openspec/: $bad" >&2; exit 1; fi`,
		fmt.Sprintf(`if command -v openspec >/dev/null 2>&1; then openspec validate %s --strict; fi`, workflowrt.ShellQuote(changeID)),
	}
	return strings.Join(lines, "\n")
}

func buildDemoReplayCommand() string {
	return buildDemoReplayCommandWithMode(true)
}

func buildIncrementalDemoReplayCommand() string {
	return buildDemoReplayCommandWithMode(false)
}

func buildDemoReplayCommandWithMode(cleanSlate bool) string {
	scriptShell := workflowrt.ScratchShellPath(demoScriptSubpath)
	markdownShell := workflowrt.ScratchShellPath(demoMarkdownSubpath)
	assetsShell := workflowrt.ScratchShellPath(demoAssetsSubpath)
	findAssetExpr := fmt.Sprintf(`find %s -maxdepth 1 -type f ! -name '.*' \( -iname '*.png' -o -iname '*.jpg' -o -iname '*.jpeg' -o -iname '*.gif' -o -iname '*.webp' -o -iname '*.svg' -o -iname '*.mp4' -o -iname '*.webm' -o -iname '*.mov' \) -print -quit 2>/dev/null || true`, assetsShell)
	lines := []string{
		"set -eu",
		fmt.Sprintf(`if [ ! -s %s ]; then echo "missing or empty %s" >&2; exit 1; fi`, scriptShell, demoScriptDisplayPath),
		workflowrt.BuildShellCheckScriptExprCommand(scriptShell),
		`pre_status=$(git status --porcelain)`,
	}
	if cleanSlate {
		lines = append(lines,
			fmt.Sprintf(`rm -rf %s %s && mkdir -p %s`, assetsShell, markdownShell, assetsShell),
			fmt.Sprintf(`sh %s`, scriptShell),
		)
	} else {
		lines = append(lines,
			fmt.Sprintf(`mkdir -p %s`, assetsShell),
			fmt.Sprintf(`existing_asset=$(%s)`, findAssetExpr),
			fmt.Sprintf(`if [ ! -s %s ] || [ -z "$existing_asset" ]; then HATCHERY_DEMO_INCREMENTAL=1 sh %s; fi`, markdownShell, scriptShell),
		)
	}
	lines = append(lines,
		fmt.Sprintf(`if [ ! -s %s ]; then echo "demo script did not generate non-empty %s" >&2; exit 1; fi`, markdownShell, demoMarkdownDisplayPath),
		fmt.Sprintf(`asset_file=$(%s)`, findAssetExpr),
		fmt.Sprintf(`if [ -z "$asset_file" ]; then echo "demo script produced no visual assets in %s" >&2; exit 1; fi`, demoAssetsDisplayPath),
		`post_status=$(git status --porcelain)`,
		`if [ "$pre_status" != "$post_status" ]; then echo "demo script left dirty repository files:" >&2; printf '%s\n' "$post_status" >&2; exit 1; fi`,
	)
	return strings.Join(lines, "\n")
}

func buildOptionalDemoReplayCommand() string {
	return strings.Join([]string{
		"set -eu",
		fmt.Sprintf(`if [ ! -s %s ]; then exit 0; fi`, workflowrt.ScratchShellPath(demoScriptSubpath)),
		buildDemoReplayCommand(),
	}, "\n")
}

func buildVisualBundleCommand(spec visualBundleSpec) string {
	markdownFile := spec.effectiveMarkdownFile()
	markerPrefix := spec.effectiveMarkerPrefix()
	emptyMarker := "VISUAL_BUNDLE_EMPTY=true"
	if markerPrefix == demoBundleMarkerPrefix {
		emptyMarker = "DEMO_BUNDLE_EMPTY=true"
	}
	lines := []string{
		"set -eu",
		`: ` + workflowrt.ScratchShellPath(),
		fmt.Sprintf(`if [ ! -s %s ]; then printf '%%s\n' %s; exit 0; fi`, spec.markdownShellPath(), workflowrt.ShellQuote(emptyMarker)),
		`tmp_tar="${TMPDIR:-/tmp}/hatchery-visual-bundle-$$.tar.gz"`,
		`trap 'rm -f "$tmp_tar"' EXIT`,
		fmt.Sprintf(`set -- %s`, workflowrt.ShellQuote(markdownFile)),
		fmt.Sprintf(`if [ -d %s ]; then set -- "$@" assets; fi`, spec.assetsDirShellPath()),
		fmt.Sprintf(`COPYFILE_DISABLE=1 tar -czf "$tmp_tar" -C %s "$@"`, spec.bundleDirShellPath()),
		fmt.Sprintf(`printf '%%s%%s\n' %s "$(base64 < "$tmp_tar" | tr -d '\n')"`, workflowrt.ShellQuote(markerPrefix)),
	}
	return strings.Join(lines, "\n")
}

func buildDemoBundleCommand() string {
	return buildVisualBundleCommand(demoVisualBundleSpec())
}
