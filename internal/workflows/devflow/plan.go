package devflow

import (
	"cmp"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/microvm"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
)

func handleProposeAndReview(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	if state, skipped, err := skipDevFlowStageIfNeeded(ctx, raw, parent, "propose-and-review"); err != nil || skipped {
		return state, err
	}
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	if state.FastTrack {
		ctx.Log("[skip:propose-and-review] fast-track improvement; skipping OpenSpec proposal")
		state.Trace = append(state.Trace, "skip:propose-and-review:fast-track")
		return state, nil
	}
	if err := validatePlanningRuntime(rt, "propose-and-review"); err != nil {
		return workflowrt.DevFlowState{}, err
	}
	return runProposeAndReview(ctx, rt, raw, state)
}

func handleDesignAndReview(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	if state, skipped, err := skipDevFlowStageIfNeeded(ctx, raw, parent, "design-and-review"); err != nil || skipped {
		return state, err
	}
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	if state.FastTrack {
		ctx.Log("[skip:design-and-review] fast-track improvement; skipping OpenSpec design")
		state.Trace = append(state.Trace, "skip:design-and-review:fast-track")
		return state, nil
	}
	if err := validatePlanningRuntime(rt, "design-and-review"); err != nil {
		return workflowrt.DevFlowState{}, err
	}
	return runDesignAndReview(ctx, rt, raw, state)
}

func handleSpecsAndTasks(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	if state, skipped, err := skipDevFlowStageIfNeeded(ctx, raw, parent, "specs-and-tasks"); err != nil || skipped {
		return state, err
	}
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	if state.FastTrack {
		ctx.Log("[skip:specs-and-tasks] fast-track improvement; skipping OpenSpec specs and tasks")
		state.Trace = append(state.Trace, "skip:specs-and-tasks:fast-track")
		return state, nil
	}
	if rt.Sandbox == nil {
		return workflowrt.DevFlowState{}, errors.New("specs-and-tasks: sandbox runner is not configured")
	}
	return runSpecsAndTasks(ctx, rt, raw, state)
}

type artifactStageConfig struct {
	kind          string // "proposal" or "design"
	label         string // "Proposal" or "Design"
	taskName      string // "propose-and-review" or "design-and-review"
	branch        string
	artifactFile  string
	allowedPaths  []string
	runReviewLoop func(ctx hatchet.DurableContext, rt workflowrt.Runtime, in workflowrt.DevFlowInput, state *workflowrt.DevFlowState, feedback string) (workflowrt.ReviewVerdict, error)
	setPR         func(state *workflowrt.DevFlowState, num int, url string)
	getPRNumber   func(state workflowrt.DevFlowState) int
	getPRURL      func(state workflowrt.DevFlowState) string
	incFeedback   func(state *workflowrt.DevFlowState) int
}

func proposalStageConfig(state *workflowrt.DevFlowState) artifactStageConfig {
	state.EnsureOpenSpecDefaults()
	return artifactStageConfig{
		kind:         "proposal",
		label:        "Proposal",
		taskName:     "propose-and-review",
		branch:       state.ProposalBranch,
		artifactFile: state.ChangeDir + "/proposal.md",
		allowedPaths: []string{
			"openspec/config.yaml",
			state.ChangeDir + "/proposal.md",
			state.ChangeDir + "/.openspec.yaml",
		},
		runReviewLoop: runProposalReviewLoop,
		setPR: func(s *workflowrt.DevFlowState, num int, u string) {
			s.ProposalPRNumber = num
			s.ProposalPRURL = u
			s.PlanPRNumber = num
			s.PlanPRURL = u
		},
		getPRNumber: func(s workflowrt.DevFlowState) int { return s.ProposalPRNumber },
		getPRURL:    func(s workflowrt.DevFlowState) string { return s.ProposalPRURL },
		incFeedback: func(s *workflowrt.DevFlowState) int {
			s.ProposalFeedbackCycles++
			s.PlanFeedbackCycles++
			return s.ProposalFeedbackCycles
		},
	}
}

func designStageConfig(state *workflowrt.DevFlowState) artifactStageConfig {
	state.EnsureOpenSpecDefaults()
	return artifactStageConfig{
		kind:         "design",
		label:        "Design",
		taskName:     "design-and-review",
		branch:       state.DesignBranch,
		artifactFile: state.ChangeDir + "/design.md",
		allowedPaths: []string{
			state.ChangeDir + "/design.md",
		},
		runReviewLoop: runDesignReviewLoop,
		setPR: func(s *workflowrt.DevFlowState, num int, u string) {
			s.DesignPRNumber = num
			s.DesignPRURL = u
			s.PlanPRNumber = num
			s.PlanPRURL = u
		},
		getPRNumber: func(s workflowrt.DevFlowState) int { return s.DesignPRNumber },
		getPRURL:    func(s workflowrt.DevFlowState) string { return s.DesignPRURL },
		incFeedback: func(s *workflowrt.DevFlowState) int {
			s.DesignFeedbackCycles++
			s.PlanFeedbackCycles++
			return s.DesignFeedbackCycles
		},
	}
}

func runProposeAndReview(ctx hatchet.DurableContext, rt workflowrt.Runtime, raw workflowrt.DevFlowInput, state workflowrt.DevFlowState) (workflowrt.DevFlowState, error) {
	if err := validatePlanningRuntime(rt, "propose-and-review"); err != nil {
		return workflowrt.DevFlowState{}, err
	}
	in := raw.WithDefaults()
	state.EnsureOpenSpecDefaults()
	state.SkipLinear = state.SkipLinear || in.SkipLinear
	rt = rt.WithLinearFor(state.SkipLinear).WithProjectImage(state.PlanningRootfsImage())
	rt.EmitPhaseTransition(ctx, state.IssueID, "proposal", "running", "Drafting proposal.md", "propose-and-review", "")

	bootRes, err := rt.Sandbox.RunStep(ctx, "openspec-bootstrap", 1, microvm.Request{
		Command:     workflowrt.BuildBootstrapOpenSpecCommand(state.BaseBranch, state.ProposalBranch, state.ChangeID),
		ResumeFrom:  state.WorkspaceJobID,
		Image:       state.PlanningRootfsImage(),
		Credentials: []string{state.GitCredential()},
	})
	if err != nil {
		return state, fmt.Errorf("propose-and-review: bootstrap openspec: %w", err)
	}
	state.WorkspaceJobID = bootRes.ID
	state.Trace = append(state.Trace, "openspec:bootstrap")

	return executeArtifactPRStage(ctx, rt, in, state, proposalStageConfig(&state))
}

func runDesignAndReview(ctx hatchet.DurableContext, rt workflowrt.Runtime, raw workflowrt.DevFlowInput, state workflowrt.DevFlowState) (workflowrt.DevFlowState, error) {
	if err := validatePlanningRuntime(rt, "design-and-review"); err != nil {
		return workflowrt.DevFlowState{}, err
	}
	in := raw.WithDefaults()
	state.EnsureOpenSpecDefaults()
	state.SkipLinear = state.SkipLinear || in.SkipLinear
	rt = rt.WithLinearFor(state.SkipLinear).WithProjectImage(state.PlanningRootfsImage())
	rt.EmitPhaseTransition(ctx, state.IssueID, "design", "running", "Drafting design.md", "design-and-review", "")

	if err := rt.MoveLinear(ctx, state.IssueID, "Planning", "", ""); err != nil {
		return state, fmt.Errorf("design-and-review: move issue to Planning: %w", err)
	}
	state.Trace = append(state.Trace, "linear:Planning")

	syncRes, err := rt.Sandbox.RunStep(ctx, "design-sync-base", 1, microvm.Request{
		Command:     workflowrt.BuildSyncOpenSpecBranchCommand(state.BaseBranch, state.DesignBranch, state.ChangeID),
		ResumeFrom:  state.WorkspaceJobID,
		Image:       state.PlanningRootfsImage(),
		Credentials: []string{state.GitCredential()},
	})
	if err != nil {
		return state, fmt.Errorf("design-and-review: sync base branch %s: %w", state.BaseBranch, err)
	}
	state.WorkspaceJobID = syncRes.ID

	return executeArtifactPRStage(ctx, rt, in, state, designStageConfig(&state))
}

func runSpecsAndTasks(ctx hatchet.DurableContext, rt workflowrt.Runtime, raw workflowrt.DevFlowInput, state workflowrt.DevFlowState) (workflowrt.DevFlowState, error) {
	if rt.Sandbox == nil {
		return workflowrt.DevFlowState{}, errors.New("specs-and-tasks: sandbox runner is not configured")
	}
	in := raw.WithDefaults()
	state.EnsureOpenSpecDefaults()
	state.SkipLinear = state.SkipLinear || in.SkipLinear
	rt = rt.WithLinearFor(state.SkipLinear).WithProjectImage(state.PlanningRootfsImage())
	rt.EmitPhaseTransition(ctx, state.IssueID, "specs", "running", "Drafting OpenSpec specs & tasks", "specs-and-tasks", "")

	if err := rt.MoveLinear(ctx, state.IssueID, "Planning", "", ""); err != nil {
		return state, fmt.Errorf("specs-and-tasks: move issue to Planning: %w", err)
	}
	state.Trace = append(state.Trace, "linear:Planning")

	syncRes, err := rt.Sandbox.RunStep(ctx, "specs-sync-base", 1, microvm.Request{
		Command:     workflowrt.BuildSyncOpenSpecBranchCommand(state.BaseBranch, state.Branch, state.ChangeID),
		ResumeFrom:  state.WorkspaceJobID,
		Image:       state.PlanningRootfsImage(),
		Credentials: []string{state.GitCredential()},
	})
	if err != nil {
		return state, fmt.Errorf("specs-and-tasks: sync base branch %s: %w", state.BaseBranch, err)
	}
	state.WorkspaceJobID = syncRes.ID

	if _, err := runSpecsTasksReviewLoop(ctx, rt, in, &state, ""); err != nil {
		return state, err
	}
	rt.EmitPhaseTransition(ctx, state.IssueID, "specs", "done", "Specs & tasks validated", "specs-and-tasks", "")
	return state, nil
}

func validatePlanningRuntime(rt workflowrt.Runtime, stage string) error {
	if rt.Sandbox == nil {
		return fmt.Errorf("%s: sandbox runner is not configured", stage)
	}
	if rt.Forge == nil {
		return fmt.Errorf("%s: forge provider is not configured", stage)
	}
	return nil
}

func executeArtifactPRStage(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state workflowrt.DevFlowState,
	cfg artifactStageConfig,
) (workflowrt.DevFlowState, error) {
	state.SkipLinear = state.SkipLinear || in.SkipLinear
	rt = rt.WithLinearFor(state.SkipLinear)
	provider, err := rt.Forge(state.GitProvider, state.GitRemote)
	if err != nil {
		return state, fmt.Errorf("%s: init forge provider: %w", cfg.kind, err)
	}

	lastVerdict, err := cfg.runReviewLoop(ctx, rt, in, &state, "")
	if err != nil {
		return state, err
	}

	pushRes, err := pushArtifactFiles(ctx, rt, &state, cfg, 0)
	if err != nil {
		return state, fmt.Errorf("%s: push branch %s: %w", cfg.kind, cfg.branch, err)
	}

	pr, reusedPR, err := ensureArtifactPR(ctx, rt.Sandbox, provider, cfg, pushRes.headSHA, forge.CreatePRInput{
		Repo:  state.Repo,
		Head:  cfg.branch,
		Base:  state.BaseBranch,
		Title: fmt.Sprintf("[%s] %s: %s", cfg.label, state.IssueID, state.Title),
		Body:  buildArtifactPRBody(state, cfg, lastVerdict),
		Draft: false,
	})
	if err != nil {
		return state, fmt.Errorf("%s: create %s PR: %w", cfg.kind, cfg.label, err)
	}
	cfg.setPR(&state, pr.Number, pr.HTMLURL)
	if pr.HeadSHA != "" {
		state.HeadSHA = pr.HeadSHA
	}
	state.Trace = append(state.Trace, fmt.Sprintf("%s-pr:%s", cfg.kind, pr.HTMLURL))

	if err := finalizeArtifactPRPublication(ctx, rt, provider, &state, cfg, pr, lastVerdict, reusedPR, pushRes.hasVisualBundle); err != nil {
		return state, err
	}

	if !in.WaitForHuman {
		ctx.Log(fmt.Sprintf("[gate:%s] wait_for_human=false; auto-approving and merging", cfg.kind))
		if err := mergeApprovedArtifactPRWithAutoRebase(ctx, rt, in, provider, &state, cfg, pr.Number); err != nil {
			return state, fmt.Errorf("%s: auto-merge %s PR #%d: %w", cfg.kind, cfg.label, pr.Number, err)
		}
		state.Trace = append(state.Trace, fmt.Sprintf("gate:%s:auto-approve", cfg.kind), fmt.Sprintf("%s-pr:merged", cfg.kind))
		if err := maybeSnapshotApprovedDesign(ctx, rt, &state, cfg); err != nil {
			return state, fmt.Errorf("%s: snapshot approved design bundle: %w", cfg.kind, err)
		}
		rt.EmitPhaseTransitionWithPR(ctx, state.IssueID, cfg.kind, "done", cfg.label+" approved", cmp.Or(cfg.taskName, cfg.kind+"-and-review"), "", pr.Number, pr.HTMLURL)
		return state, nil
	}

	rt.EmitPRGateWaiting(ctx, state.IssueID, cfg.kind, cfg.label, cmp.Or(cfg.taskName, cfg.kind+"-and-review"), pr.Number, pr.HTMLURL)
	return observeArtifactPRSurface(ctx, rt, in, provider, state, cfg, ResolveBotUsername(in, state))
}

func finalizeArtifactPRPublication(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	provider forge.Provider,
	state *workflowrt.DevFlowState,
	cfg artifactStageConfig,
	pr forge.PullRequest,
	lastVerdict workflowrt.ReviewVerdict,
	reusedPR, hasVisualBundle bool,
) error {
	if reusedPR {
		if hasVisualBundle {
			advanceProbedStepWorkspace(ctx, rt.Sandbox, state, cfg.kind+"-design-bundle", 1)
			state.Trace = append(state.Trace, fmt.Sprintf("%s-pr:visuals-published", cfg.kind))
		}
		state.Trace = append(state.Trace, "linear:Plan Review")
		return nil
	}
	if hasVisualBundle {
		if _, err := publishArtifactDesignBundle(ctx, rt, provider, state, cfg, lastVerdict, 1); err != nil {
			return fmt.Errorf("%s: publish visual bundle to PR #%d: %w", cfg.kind, pr.Number, err)
		}
	}
	comment := formatArtifactReviewComment(cfg, pr, lastVerdict)
	if err := rt.MoveLinear(ctx, state.IssueID, "Plan Review", "Hatchery Planner", comment); err != nil {
		return fmt.Errorf("%s: move issue to Plan Review: %w", cfg.kind, err)
	}
	state.Trace = append(state.Trace, "linear:Plan Review")
	return nil
}

func runProposalReviewLoop(ctx hatchet.DurableContext, rt workflowrt.Runtime, in workflowrt.DevFlowInput, state *workflowrt.DevFlowState, feedback string) (workflowrt.ReviewVerdict, error) {
	var lastVerdict workflowrt.ReviewVerdict
	for cycle := 1; cycle <= in.MaxPlanCycles; cycle++ {
		state.ProposalCycles++
		state.PlanCycles++
		genPrompt, err := rt.RenderPrompt(prompts.Proposer, state.ProposerPromptData(feedback))
		if err != nil {
			return lastVerdict, err
		}
		genRes, genOut, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, rt, in, state, workflowrt.AgyStepSpec{
			Stage:        "propose",
			Cycle:        state.ProposalCycles,
			Model:        in.Models.Proposer,
			Mode:         workflowrt.AgyModeAuto,
			PromptName:   prompts.Proposer,
			Prompt:       genPrompt,
			ResumeFrom:   state.WorkspaceJobID,
			Image:        state.PlanningRootfsImage(),
			RestoreState: "Planning",
		})
		if err != nil {
			return lastVerdict, err
		}
		state.WorkspaceJobID = genRes.ID
		state.Plan = strings.TrimSpace(genOut.Response)
		state.Trace = append(state.Trace, fmt.Sprintf("propose:%d", state.ProposalCycles))

		revPrompt, err := rt.RenderPrompt(prompts.ProposalReviewer, state.ProposalReviewerPromptData())
		if err != nil {
			return lastVerdict, err
		}
		verdict, revRes, err := executePlanningReviewer(ctx, rt, in, state, "proposal-review", state.ProposalCycles, in.Models.ProposalReviewer, prompts.ProposalReviewer, revPrompt)
		if err != nil {
			return lastVerdict, err
		}
		state.WorkspaceJobID = revRes.ID
		lastVerdict = verdict
		state.Trace = append(state.Trace, fmt.Sprintf("proposal-review:%d:%s", state.ProposalCycles, verdict.Verdict))
		if verdict.Verdict == "approve" {
			rt.RecordStageFirstPass(ctx, "proposal-review", cycle, true)
			return lastVerdict, nil
		}
		feedback = verdict.Feedback
	}
	rt.RecordStageFirstPass(ctx, "proposal-review", in.MaxPlanCycles, lastVerdict.Verdict == "approve")
	return lastVerdict, nil
}

func runDesignReviewLoop(ctx hatchet.DurableContext, rt workflowrt.Runtime, in workflowrt.DevFlowInput, state *workflowrt.DevFlowState, feedback string) (workflowrt.ReviewVerdict, error) {
	var lastVerdict workflowrt.ReviewVerdict
	for cycle := 1; cycle <= in.MaxPlanCycles; cycle++ {
		state.DesignCycles++
		state.PlanCycles++
		genPrompt, err := rt.RenderPrompt(prompts.Designer, state.DesignerPromptData(feedback))
		if err != nil {
			return lastVerdict, err
		}
		genRes, genOut, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, rt, in, state, workflowrt.AgyStepSpec{
			Stage:        "design",
			Cycle:        state.DesignCycles,
			Model:        in.Models.Designer,
			Mode:         workflowrt.AgyModeAuto,
			PromptName:   prompts.Designer,
			Prompt:       genPrompt,
			ResumeFrom:   state.WorkspaceJobID,
			Image:        state.PlanningRootfsImage(),
			RestoreState: "Planning",
		})
		if err != nil {
			return lastVerdict, err
		}
		state.WorkspaceJobID = genRes.ID
		if summary := strings.TrimSpace(genOut.Response); summary != "" {
			state.Plan = summary
		}
		state.Trace = append(state.Trace, fmt.Sprintf("design:%d", state.DesignCycles))

		revPrompt, err := rt.RenderPrompt(prompts.DesignReviewer, state.DesignReviewerPromptData())
		if err != nil {
			return lastVerdict, err
		}
		verdict, revRes, err := executePlanningReviewer(ctx, rt, in, state, "design-review", state.DesignCycles, in.Models.DesignReviewer, prompts.DesignReviewer, revPrompt)
		if err != nil {
			return lastVerdict, err
		}
		state.WorkspaceJobID = revRes.ID
		lastVerdict = verdict
		state.Trace = append(state.Trace, fmt.Sprintf("design-review:%d:%s", state.DesignCycles, verdict.Verdict))
		if verdict.Verdict == "approve" {
			rt.RecordStageFirstPass(ctx, "design-review", cycle, true)
			return lastVerdict, nil
		}
		feedback = verdict.Feedback
	}
	rt.RecordStageFirstPass(ctx, "design-review", in.MaxPlanCycles, lastVerdict.Verdict == "approve")
	return lastVerdict, nil
}

func runSpecsTasksReviewLoop(ctx hatchet.DurableContext, rt workflowrt.Runtime, in workflowrt.DevFlowInput, state *workflowrt.DevFlowState, feedback string) (workflowrt.ReviewVerdict, error) {
	var lastVerdict workflowrt.ReviewVerdict
	for cycle := 1; cycle <= in.MaxPlanCycles; cycle++ {
		state.SpecTasksCycles++
		state.PlanCycles++
		genPrompt, err := rt.RenderPrompt(prompts.SpecTasks, state.SpecTasksPromptData(feedback))
		if err != nil {
			return lastVerdict, err
		}
		genRes, _, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, rt, in, state, workflowrt.AgyStepSpec{
			Stage:        "specs-tasks",
			Cycle:        state.SpecTasksCycles,
			Model:        in.Models.SpecTasks,
			Mode:         workflowrt.AgyModeAuto,
			PromptName:   prompts.SpecTasks,
			Prompt:       genPrompt,
			ResumeFrom:   state.WorkspaceJobID,
			Image:        state.PlanningRootfsImage(),
			RestoreState: "Planning",
		})
		if err != nil {
			return lastVerdict, err
		}
		state.WorkspaceJobID = genRes.ID
		state.Trace = append(state.Trace, fmt.Sprintf("specs-tasks:%d", state.SpecTasksCycles))

		if valFeedback, ok := runOpenSpecStrictValidation(ctx, rt, state); !ok {
			state.Trace = append(state.Trace, fmt.Sprintf("openspec-validate:%d:revise", state.SpecTasksCycles))
			feedback = valFeedback
			continue
		}
		state.Trace = append(state.Trace, fmt.Sprintf("openspec-validate:%d:pass", state.SpecTasksCycles))

		revPrompt, err := rt.RenderPrompt(prompts.SpecTasksReviewer, state.SpecTasksReviewerPromptData())
		if err != nil {
			return lastVerdict, err
		}
		verdict, revRes, err := executePlanningReviewer(ctx, rt, in, state, "specs-tasks-review", state.SpecTasksCycles, in.Models.SpecTasksReviewer, prompts.SpecTasksReviewer, revPrompt)
		if err != nil {
			return lastVerdict, err
		}
		state.WorkspaceJobID = revRes.ID
		lastVerdict = verdict
		state.Trace = append(state.Trace, fmt.Sprintf("specs-tasks-review:%d:%s", state.SpecTasksCycles, verdict.Verdict))
		if verdict.Verdict == "approve" {
			rt.RecordStageFirstPass(ctx, "specs-tasks-review", cycle, true)
			return lastVerdict, nil
		}
		feedback = verdict.Feedback
	}
	rt.RecordStageFirstPass(ctx, "specs-tasks-review", in.MaxPlanCycles, lastVerdict.Verdict == "approve")
	return lastVerdict, nil
}

func runOpenSpecStrictValidation(ctx hatchet.Context, rt workflowrt.Runtime, state *workflowrt.DevFlowState) (string, bool) {
	valRes, runErr := rt.Sandbox.RunStep(ctx, "openspec-validate", state.SpecTasksCycles, microvm.Request{
		Command:    workflowrt.BuildValidateOpenSpecCommand(state.ChangeID, state.ChangeDir),
		ResumeFrom: state.WorkspaceJobID,
		Image:      state.PlanningRootfsImage(),
	})
	if valRes.ID != "" && runErr == nil {
		state.WorkspaceJobID = valRes.ID
		return "", true
	}
	stdout, stderr := workflowrt.ReadFullStepLogs(ctx, rt.Sandbox, valRes)
	msg := strings.TrimSpace(stdout + "\n" + stderr)
	if msg == "" && runErr != nil {
		msg = runErr.Error()
	}
	return "OpenSpec strict validation failed:\n" + msg, false
}

func executePlanningReviewer(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	stage string,
	cycle int,
	model string,
	promptName prompts.Name,
	promptText string,
) (workflowrt.ReviewVerdict, microvm.Result, error) {
	revRes, revOut, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, rt, in, state, workflowrt.AgyStepSpec{
		Stage:        stage,
		Cycle:        cycle,
		Model:        model,
		Mode:         workflowrt.AgyModePlan,
		PromptName:   promptName,
		Prompt:       promptText,
		JSONSchema:   workflowrt.ReviewVerdictSchema,
		ResumeFrom:   state.WorkspaceJobID,
		Image:        state.PlanningRootfsImage(),
		RestoreState: "Planning",
	})
	if err != nil {
		return workflowrt.ReviewVerdict{}, revRes, err
	}
	verdict, err := workflowrt.ParseAgyReviewVerdict(revOut)
	if err != nil {
		return workflowrt.ReviewVerdict{}, revRes, fmt.Errorf("%s cycle %d: %w", stage, cycle, err)
	}
	if revRes.ID != "" {
		state.WorkspaceJobID = revRes.ID
	}
	authorRole, authorModel := planningAuthorForStage(stage, in.Models)
	verdict, triageCost := workflowrt.TriageReviewVerdictIfNeeded(ctx, rt, in, state, workflowrt.MinorTriageSpec{
		Workflow:     "dev-flow",
		Stage:        stage,
		Cycle:        cycle,
		AuthorRole:   authorRole,
		AuthorModel:  authorModel,
		ResumeFrom:   state.WorkspaceJobID,
		Image:        state.PlanningRootfsImage(),
		RestoreState: "Planning",
	}, verdict)
	if state.WorkspaceJobID != "" {
		revRes.ID = state.WorkspaceJobID
	}
	rt.EmitAdversaryFindings(ctx, state.IssueID, workflowrt.PhaseForStage("dev-flow", stage), stage, model, verdict, rt.VerdictCostUSD(model, revOut)+triageCost)
	return verdict, revRes, nil
}

func planningAuthorForStage(stage string, models workflowrt.DevFlowModels) (role, model string) {
	switch stage {
	case "proposal-review":
		return "proposer", models.Proposer
	case "design-review":
		return "designer", models.Designer
	case "specs-tasks-review":
		return "spec_tasks", models.SpecTasks
	default:
		return "proposer", models.Proposer
	}
}

type artifactPushResult struct {
	headSHA         string
	pushedNewCommit bool
	hasVisualBundle bool
}

func pushArtifactFiles(ctx hatchet.Context, rt workflowrt.Runtime, state *workflowrt.DevFlowState, cfg artifactStageConfig, round int) (artifactPushResult, error) {
	prevSHA := state.HeadSHA
	msg := fmt.Sprintf("docs(%s): add OpenSpec %s for %s", state.IssueID, cfg.kind, state.Title)
	if round > 0 {
		msg = fmt.Sprintf("docs(%s): revise OpenSpec %s (round %d)", state.IssueID, cfg.kind, round)
	}
	walkthroughPath := designVisualBundleSpec(cfg.kind).markdownPath()
	pushCmd := workflowrt.BuildPushArtifactBranchCommand(state.BaseBranch, cfg.branch, cfg.allowedPaths, msg, round) +
		"\n" + fmt.Sprintf(`if [ -s %s ]; then printf 'HAS_VISUAL_BUNDLE=true\n'; fi`, workflowrt.ShellQuote(walkthroughPath))
	stage := "push-" + cfg.kind
	cycle := 1
	if round > 0 {
		stage = fmt.Sprintf("push-%s-feedback", cfg.kind)
		cycle = round
	}
	pushRes, err := rt.Sandbox.RunStep(ctx, stage, cycle, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.WorkspaceJobID,
		Image:       state.PlanningRootfsImage(),
		Credentials: []string{state.GitCredential()},
	})
	if err != nil {
		return artifactPushResult{}, err
	}
	state.WorkspaceJobID = pushRes.ID
	sha := workflowrt.ParseHeadSHA(pushRes.Stdout)
	if sha != "" {
		state.HeadSHA = sha
	}
	return artifactPushResult{
		headSHA:         state.HeadSHA,
		pushedNewCommit: sha != "" && sha != prevSHA,
		hasVisualBundle: workflowrt.ParseBoolMarker(pushRes.Stdout, "HAS_VISUAL_BUNDLE="),
	}, nil
}

func publishArtifactDesignBundle(
	ctx hatchet.Context,
	rt workflowrt.Runtime,
	provider forge.Provider,
	state *workflowrt.DevFlowState,
	cfg artifactStageConfig,
	lastVerdict workflowrt.ReviewVerdict,
	cycle int,
) (bool, error) {
	prNumber := cfg.getPRNumber(*state)
	if provider == nil || rt.Sandbox == nil || prNumber <= 0 {
		return false, nil
	}
	spec := designVisualBundleSpec(cfg.kind)
	bundle, newJobID, found, err := extractVisualBundle(ctx, rt, state.WorkspaceJobID, state.PlanningRootfsImage(), spec, cycle)
	if newJobID != "" {
		state.WorkspaceJobID = newJobID
	}
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}

	rewritten, err := uploadAndRewriteVisualAssets(ctx, provider, state.Repo, state.GitProvider, prNumber, bundle)
	if err != nil {
		return false, err
	}

	body := buildArtifactPRBodyWithVisuals(*state, cfg, lastVerdict, rewritten)
	if _, err := provider.UpdatePRBody(ctx, state.Repo, prNumber, body); err != nil {
		return false, fmt.Errorf("update PR #%d body: %w", prNumber, err)
	}
	state.Trace = append(state.Trace, fmt.Sprintf("%s-pr:visuals-published", cfg.kind))
	return true, nil
}

func maybeSnapshotApprovedDesign(ctx hatchet.Context, rt workflowrt.Runtime, state *workflowrt.DevFlowState, cfg artifactStageConfig) error {
	if cfg.kind != "design" || !state.HasIOSMobbinUIDesign() {
		return nil
	}
	return snapshotApprovedDesignBundle(ctx, rt, state)
}

func snapshotApprovedDesignBundle(ctx hatchet.Context, rt workflowrt.Runtime, state *workflowrt.DevFlowState) error {
	if !state.HasIOSMobbinUIDesign() || strings.TrimSpace(state.WorkspaceJobID) == "" || rt.Sandbox == nil {
		return nil
	}
	if !slices.Contains(state.Trace, "design-pr:visuals-published") {
		return nil
	}
	spec := designVisualBundleSpec("design")
	spec.StageName = "snapshot-approved-design"
	bundle, newJobID, found, err := extractVisualBundle(ctx, rt, state.WorkspaceJobID, state.PlanningRootfsImage(), spec, 1)
	if newJobID != "" {
		state.WorkspaceJobID = newJobID
	}
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	rawTarGz, err := packCleanVisualBundleBytes(bundle, spec.effectiveMarkdownFile())
	if err != nil {
		return fmt.Errorf("pack approved design bundle: %w", err)
	}
	if dir := strings.TrimSpace(rt.TrajectoryDir); dir != "" {
		key, saveErr := saveApprovedDesignBundleFile(dir, rawTarGz)
		if saveErr != nil {
			return fmt.Errorf("save approved design bundle: %w", saveErr)
		}
		state.ApprovedDesignBundleKey = key
		state.ApprovedDesignBundleB64 = ""
	} else {
		state.ApprovedDesignBundleKey = ""
		state.ApprovedDesignBundleB64 = base64.StdEncoding.EncodeToString(rawTarGz)
	}
	state.HasApprovedDesignMockups = true
	state.Trace = append(state.Trace, "design:approved-bundle-saved")
	return nil
}

type completedStepProber interface {
	ProbeCompletedStep(ctx hatchet.Context, stage string, cycle int) (microvm.Result, bool)
}

func ensureArtifactPR(
	ctx hatchet.Context,
	runner workflowrt.SandboxRunner,
	provider forge.Provider,
	cfg artifactStageConfig,
	headSHA string,
	input forge.CreatePRInput,
) (forge.PullRequest, bool, error) {
	if existing, found := findReusableArtifactPR(ctx, runner, provider, cfg, headSHA, input); found {
		return existing, true, nil
	}
	pr, err := provider.CreateDraftPR(ctx, input)
	if err != nil {
		return forge.PullRequest{}, false, err
	}
	return pr, false, nil
}

func findReusableArtifactPR(
	ctx hatchet.Context,
	runner workflowrt.SandboxRunner,
	provider forge.Provider,
	cfg artifactStageConfig,
	headSHA string,
	input forge.CreatePRInput,
) (forge.PullRequest, bool) {
	if finder, ok := provider.(forge.BranchPRFinder); ok {
		if prs, err := finder.FindPRsForBranch(ctx, input.Repo, input.Head, input.Base); err == nil && len(prs) > 0 {
			knownSHAs := collectKnownArtifactHeadSHAs(ctx, runner, cfg, headSHA)
			return selectReusableBranchPR(prs, knownSHAs)
		}
	}
	if finder, ok := provider.(forge.OpenPRFinder); ok {
		if existing, found, err := finder.FindOpenPR(ctx, input.Repo, input.Head, input.Base); err == nil && found {
			return existing, true
		}
	}
	return forge.PullRequest{}, false
}

func selectReusableBranchPR(prs []forge.PullRequest, knownSHAs map[string]bool) (forge.PullRequest, bool) {
	for _, pr := range prs {
		if strings.EqualFold(strings.TrimSpace(pr.State), "open") {
			return pr, true
		}
	}
	for _, pr := range prs {
		if pr.Merged && (len(knownSHAs) == 0 || knownSHAs[strings.TrimSpace(pr.HeadSHA)]) {
			return pr, true
		}
	}
	for _, pr := range prs {
		if !pr.Merged && knownSHAs[strings.TrimSpace(pr.HeadSHA)] {
			return pr, true
		}
	}
	return forge.PullRequest{}, false
}

func collectKnownArtifactHeadSHAs(ctx hatchet.Context, runner workflowrt.SandboxRunner, cfg artifactStageConfig, initialHeadSHA string) map[string]bool {
	known := make(map[string]bool)
	if sha := strings.TrimSpace(initialHeadSHA); sha != "" {
		known[sha] = true
	}
	prober, ok := runner.(completedStepProber)
	if !ok {
		return known
	}
	stage := fmt.Sprintf("push-%s-feedback", cfg.kind)
	for round := 1; round <= 20; round++ {
		res, found := prober.ProbeCompletedStep(ctx, stage, round)
		if !found {
			break
		}
		if sha := workflowrt.ParseHeadSHA(res.Stdout); sha != "" {
			known[sha] = true
		}
	}
	return known
}

func advanceProbedStepWorkspace(ctx hatchet.Context, runner workflowrt.SandboxRunner, state *workflowrt.DevFlowState, stage string, cycle int) {
	prober, ok := runner.(completedStepProber)
	if !ok || state == nil {
		return
	}
	if res, found := prober.ProbeCompletedStep(ctx, stage, cycle); found && strings.TrimSpace(res.ID) != "" {
		state.WorkspaceJobID = res.ID
	}
}

func restoreArtifactFeedbackReplayState(
	ctx hatchet.Context,
	runner workflowrt.SandboxRunner,
	state *workflowrt.DevFlowState,
	cfg artifactStageConfig,
	handledRounds int,
) {
	if state == nil || handledRounds <= 0 {
		return
	}
	switch cfg.kind {
	case "proposal":
		if handledRounds > state.ProposalFeedbackCycles {
			state.ProposalFeedbackCycles = handledRounds
		}
		if minCycles := handledRounds + 1; state.ProposalCycles < minCycles {
			state.ProposalCycles = minCycles
		}
	case "design":
		if handledRounds > state.DesignFeedbackCycles {
			state.DesignFeedbackCycles = handledRounds
		}
		if minCycles := handledRounds + 1; state.DesignCycles < minCycles {
			state.DesignCycles = minCycles
		}
	}
	if handledRounds > state.PlanFeedbackCycles {
		state.PlanFeedbackCycles = handledRounds
	}
	for r := 1; r <= handledRounds; r++ {
		advanceProbedStepWorkspace(ctx, runner, state, fmt.Sprintf("push-%s-feedback", cfg.kind), r)
		advanceProbedStepWorkspace(ctx, runner, state, cfg.kind+"-design-bundle", r+1)
	}
}

func observeArtifactPRSurface(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	provider forge.Provider,
	state workflowrt.DevFlowState,
	cfg artifactStageConfig,
	botUser string,
) (workflowrt.DevFlowState, error) {
	rt = rt.WithLinearFor(in.SkipLinear || state.SkipLinear)
	seenReviews := make(map[int64]bool)
	seenComments := make(map[int64]bool)
	prNumber := cfg.getPRNumber(state)
	seededReplay := false

	for {
		activity, err := fetchPRActivity(ctx, provider, state.Repo, prNumber)
		if err != nil {
			return state, fmt.Errorf("%s-review: %w", cfg.kind, err)
		}
		if !seededReplay {
			seededReplay = true
			seedArtifactReplayState(ctx, rt.Sandbox, activity, botUser, seenReviews, seenComments, &state, cfg)
		}
		decision := evaluatePRActivity(activity, botUser, seenReviews, seenComments)
		switch decision.Action {
		case prActionWait:
			if err := waitForgePREvent(ctx, state.Repo, prNumber); err != nil {
				return state, fmt.Errorf("%s-review: wait for PR event: %w", cfg.kind, err)
			}
		case prActionClosed:
			state.Trace = append(state.Trace, fmt.Sprintf("%s-pr:closed", cfg.kind))
			_ = rt.MoveLinear(ctx, state.IssueID, "Canceled", "", "")
			return state, fmt.Errorf("dev-flow aborted: %s PR #%d closed without merging", cfg.kind, prNumber)
		case prActionApproved:
			recordProposalApprovalNotes(&state, cfg, activity, botUser)
			if err := completeApprovedArtifactPR(ctx, rt, in, provider, &state, cfg, prNumber, activity.PR.Merged, decision.Summary); err != nil {
				return state, err
			}
			return state, nil
		case prActionFeedback:
			if err := handleArtifactPRFeedbackRound(ctx, rt, in, provider, &state, cfg, decision); err != nil {
				return state, err
			}
		}
	}
}

func seedArtifactReplayState(
	ctx hatchet.Context,
	runner workflowrt.SandboxRunner,
	activity forge.PRActivity,
	botUser string,
	seenReviews, seenComments map[int64]bool,
	state *workflowrt.DevFlowState,
	cfg artifactStageConfig,
) {
	if handled := seedHandledFeedbackFromBotReplies(activity, botUser, seenReviews, seenComments); handled > 0 {
		restoreArtifactFeedbackReplayState(ctx, runner, state, cfg, handled)
	}
}

func recordProposalApprovalNotes(state *workflowrt.DevFlowState, cfg artifactStageConfig, activity forge.PRActivity, botUser string) {
	if cfg.kind == "proposal" {
		state.ProposalHumanNotes = extractHumanApprovalNotes(activity, botUser)
	}
}

func completeApprovedArtifactPR(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	provider forge.Provider,
	state *workflowrt.DevFlowState,
	cfg artifactStageConfig,
	prNumber int,
	alreadyMerged bool,
	summary string,
) error {
	state.Trace = append(state.Trace, fmt.Sprintf("%s-pr:approved", cfg.kind))
	if !alreadyMerged {
		if err := mergeApprovedArtifactPRWithAutoRebase(ctx, rt, in, provider, state, cfg, prNumber); err != nil {
			return fmt.Errorf("%s-review: merge approved PR #%d: %w", cfg.kind, prNumber, err)
		}
		state.Trace = append(state.Trace, fmt.Sprintf("%s-pr:merged", cfg.kind))
	}
	if err := maybeSnapshotApprovedDesign(ctx, rt, state, cfg); err != nil {
		return fmt.Errorf("%s-review: snapshot approved design bundle: %w", cfg.kind, err)
	}
	var prURL string
	if cfg.getPRURL != nil {
		prURL = cfg.getPRURL(*state)
	}
	ctx.Log(fmt.Sprintf("[%s-review] %s; advancing workflow", cfg.kind, summary))
	rt.EmitPhaseTransitionWithPR(ctx, state.IssueID, cfg.kind, "done", cfg.label+" approved", cmp.Or(cfg.taskName, cfg.kind+"-and-review"), summary, prNumber, prURL)
	return nil
}

type humanApprovalNote struct {
	at   time.Time
	kind int // 0 = comment, 1 = approval review
	id   int64
	text string
}

// extractHumanApprovalNotes collects non-empty human approval review bodies (including
// any non-bot inline review comments) and non-bot PR conversation comments in
// chronological order so downstream design-and-review honors direction selection
// expressed during Proposal PR approval.
func extractHumanApprovalNotes(activity forge.PRActivity, botUsername string) string {
	notes := make([]humanApprovalNote, 0, len(activity.Reviews)+len(activity.Comments))
	for _, r := range activity.Reviews {
		if r.Dismissed || r.State != forge.ReviewStateApproved || isSameUser(r.Author, botUsername) {
			continue
		}
		if text := formatApprovalReviewNote(r, botUsername); text != "" {
			notes = append(notes, humanApprovalNote{
				at:   r.SubmittedAt,
				kind: 1,
				id:   r.ID,
				text: text,
			})
		}
	}
	for _, c := range activity.Comments {
		if isSameUser(c.Author, botUsername) {
			continue
		}
		body := strings.TrimSpace(c.Body)
		if body == "" {
			continue
		}
		notes = append(notes, humanApprovalNote{
			at:   c.CreatedAt,
			kind: 0,
			id:   c.ID,
			text: fmt.Sprintf("@%s (comment): %s", fallbackAuthor(c.Author), body),
		})
	}
	if len(notes) == 0 {
		return ""
	}
	slices.SortStableFunc(notes, func(a, b humanApprovalNote) int {
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}
		if c := cmp.Compare(a.kind, b.kind); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	parts := make([]string, 0, len(notes))
	for _, n := range notes {
		parts = append(parts, n.text)
	}
	return strings.Join(parts, "\n\n")
}

func formatApprovalReviewNote(r forge.PRReview, botUsername string) string {
	body := strings.TrimSpace(r.Body)
	var inline []string
	for _, ic := range r.Comments {
		if isSameUser(ic.Author, botUsername) {
			continue
		}
		icBody := strings.TrimSpace(ic.Body)
		if icBody == "" {
			continue
		}
		loc := strings.TrimSpace(ic.Path)
		line := ic.Line
		if line == 0 {
			line = ic.OriginalLine
		}
		if loc != "" && line > 0 {
			loc = fmt.Sprintf("%s:%d", loc, line)
		}
		if loc != "" {
			inline = append(inline, fmt.Sprintf("- `%s`: %s", loc, icBody))
		} else {
			inline = append(inline, fmt.Sprintf("- %s", icBody))
		}
	}
	if body == "" && len(inline) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "@%s (approval):", fallbackAuthor(r.Author))
	if body != "" {
		b.WriteByte(' ')
		b.WriteString(body)
	}
	for _, line := range inline {
		b.WriteByte('\n')
		b.WriteString(line)
	}
	return b.String()
}

func handleArtifactPRFeedbackRound(
	ctx hatchet.DurableContext,
	rt workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	provider forge.Provider,
	state *workflowrt.DevFlowState,
	cfg artifactStageConfig,
	decision prSurfaceDecision,
) error {
	rt = rt.WithLinearFor(in.SkipLinear || state.SkipLinear)
	round := cfg.incFeedback(state)
	prNumber := cfg.getPRNumber(*state)
	state.Trace = append(state.Trace, fmt.Sprintf("%s-pr:feedback:%d:%s", cfg.kind, round, decision.Summary))
	ctx.Log(fmt.Sprintf("[%s-review] round %d (%s); revising %s", cfg.kind, round, decision.Summary, cfg.artifactFile))

	if err := rt.MoveLinear(ctx, state.IssueID, "Planning", "", ""); err != nil {
		return fmt.Errorf("%s-review: move issue back to Planning: %w", cfg.kind, err)
	}
	state.Trace = append(state.Trace, "linear:Planning")
	taskName := cmp.Or(cfg.taskName, cfg.kind+"-and-review")
	rt.EmitPhaseTransition(ctx, state.IssueID, cfg.kind, "running", "Revising "+cfg.kind+".md", taskName, decision.Summary)

	lastVerdict, err := cfg.runReviewLoop(ctx, rt, in, state, decision.Feedback)
	if err != nil {
		return err
	}
	cleanedPlan, parsedInlineReplies := forge.ExtractCommentRepliesBlock(state.Plan)
	state.Plan = cleanedPlan

	pushRes, err := pushArtifactFiles(ctx, rt, state, cfg, round)
	if err != nil {
		return fmt.Errorf("%s-review: push revised %s (round %d): %w", cfg.kind, cfg.kind, round, err)
	}
	if pushRes.pushedNewCommit {
		state.Trace = append(state.Trace, fmt.Sprintf("%s-pr:feedback-push:%d", cfg.kind, round))
	}

	visualsRefreshed := false
	if pushRes.hasVisualBundle {
		var pubErr error
		visualsRefreshed, pubErr = publishArtifactDesignBundle(ctx, rt, provider, state, cfg, lastVerdict, round+1)
		if pubErr != nil {
			return fmt.Errorf("%s-review: refresh PR #%d visual bundle: %w", cfg.kind, prNumber, pubErr)
		}
	}

	postInlineReviewCommentReplies(ctx, provider, state.Repo, prNumber, decision.InlineComments, parsedInlineReplies, pushRes.headSHA, pushRes.pushedNewCommit)
	reply := formatArtifactPRFeedbackReply(cfg.label, round, decision.Summary, lastVerdict, cfg.artifactFile, pushRes.headSHA, pushRes.pushedNewCommit)
	if visualsRefreshed {
		reply += "\n\nThe visual mockups in the PR description have been refreshed."
	}
	if _, err := provider.CreatePRComment(ctx, state.Repo, prNumber, reply); err != nil {
		return fmt.Errorf("%s-review: post reply comment on PR #%d: %w", cfg.kind, prNumber, err)
	}

	if err := rt.MoveLinear(ctx, state.IssueID, "Plan Review", "", ""); err != nil {
		return fmt.Errorf("%s-review: move issue back to Plan Review: %w", cfg.kind, err)
	}
	state.Trace = append(state.Trace, "linear:Plan Review")
	var prURL string
	if cfg.getPRURL != nil {
		prURL = cfg.getPRURL(*state)
	}
	rt.EmitPRGateWaiting(ctx, state.IssueID, cfg.kind, cfg.label, taskName, prNumber, prURL)
	return nil
}

const (
	maxLinearReviewerSummaryChars = 280
	maxPRReviewerSummaryChars     = 400
)

func buildArtifactPRBody(state workflowrt.DevFlowState, cfg artifactStageConfig, lastVerdict workflowrt.ReviewVerdict) string {
	return buildArtifactPRBodyWithVisuals(state, cfg, lastVerdict, "")
}

func buildArtifactPRBodyWithVisuals(state workflowrt.DevFlowState, cfg artifactStageConfig, lastVerdict workflowrt.ReviewVerdict, visualWalkthrough string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "OpenSpec **%s** (`%s`) for **%s**", cfg.label, cfg.artifactFile, state.IssueID)
	if state.IssueURL != "" {
		fmt.Fprintf(&b, " ([Linear](%s))", state.IssueURL)
	}
	if cfg.kind == "design" && state.ProposalPRURL != "" {
		fmt.Fprintf(&b, " — Proposal PR: %s", state.ProposalPRURL)
	}
	b.WriteString(".\n")
	if trimmed := strings.TrimSpace(visualWalkthrough); trimmed != "" {
		b.WriteString("\n")
		b.WriteString(trimmed)
		b.WriteString("\n")
	}
	if summary := conciseReviewerSummary(lastVerdict.Summary, maxPRReviewerSummaryChars); summary != "" {
		if strings.EqualFold(strings.TrimSpace(lastVerdict.Verdict), "approve") {
			fmt.Fprintf(&b, "\n<details>\n<summary>Automated %s review: approved</summary>\n\n%s\n</details>\n", strings.ToLower(cfg.label), summary)
		} else {
			fmt.Fprintf(&b, "\n### %s Reviewer (%s)\n\n%s\n", cfg.label, lastVerdict.Verdict, summary)
		}
	}
	b.WriteString("\n---\nReview actions: **Approve** (auto-merges) or **Merge** to advance, **Request Changes** (or mention `@hatchery-bot`) to revise, or **Close** to abort.")
	return b.String()
}

func formatArtifactReviewComment(cfg artifactStageConfig, pr forge.PullRequest, lastVerdict workflowrt.ReviewVerdict) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s PR #%d is ready for review: %s\n", cfg.label, pr.Number, pr.HTMLURL)
	if summary := conciseReviewerSummary(lastVerdict.Summary, maxLinearReviewerSummaryChars); summary != "" {
		fmt.Fprintf(&b, "\n**%s check (%s):** %s\n", cfg.label, lastVerdict.Verdict, summary)
	}
	b.WriteString("\nReview on the PR: **Approve** (auto-merges), **Request Changes** (or mention `@hatchery-bot`) to revise, or **Close** to abort.")
	return b.String()
}

func formatArtifactPRFeedbackReply(label string, round int, kindsSummary string, lastVerdict workflowrt.ReviewVerdict, artifactFile, headSHA string, pushedNewCommit bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Updated OpenSpec %s (round %d: `%s`).\n\n", strings.ToLower(label), round, kindsSummary)
	if summary := conciseReviewerSummary(lastVerdict.Summary, maxPRReviewerSummaryChars); summary != "" {
		fmt.Fprintf(&b, "**%s check (%s):** %s\n\n", label, lastVerdict.Verdict, summary)
	}
	if pushedNewCommit {
		fmt.Fprintf(&b, "Updated `%s` in commit `%s`. Ready for re-review.", artifactFile, headSHA)
	} else {
		fmt.Fprintf(&b, "No changes were needed to `%s`.", artifactFile)
	}
	return b.String()
}

func conciseReviewerSummary(raw string, maxChars int) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if clean == "" || maxChars <= 0 || len(clean) <= maxChars {
		return clean
	}
	cut := clean[:maxChars]
	if idx := strings.LastIndexAny(cut, ".!?"); idx >= maxChars/2 {
		return strings.TrimSpace(cut[:idx+1])
	}
	if idx := strings.LastIndexByte(cut, ' '); idx > 0 {
		cut = cut[:idx]
	}
	return strings.TrimRight(cut, ",;:- ") + "..."
}
