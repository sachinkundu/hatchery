package bugflow

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
	"hatchery/internal/microvm"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflows/devflow"
)

func bugFlowConcurrency() hatchet.Concurrency {
	maxRuns := int32(1)
	strategy := hatchet.GroupRoundRobin
	return hatchet.Concurrency{
		Expression:    workflowrt.BugFlowRepoConcurrencyExpr,
		MaxRuns:       &maxRuns,
		LimitStrategy: &strategy,
	}
}

type Flow struct {
	workflowrt.BaseFlow
}

func New(rt workflowrt.Runtime, opts ...workflowrt.BaseFlowOption) Flow {
	return Flow{BaseFlow: workflowrt.NewBaseFlow(rt, opts...)}
}

func Register(client *hatchet.Client, rt workflowrt.Runtime) hatchet.WorkflowBase {
	return New(rt).Register(client)
}

func (f Flow) Register(client *hatchet.Client) hatchet.WorkflowBase {
	rt := f.Runtime
	wf := client.NewWorkflow("bug-flow", hatchet.WithWorkflowConcurrency(bugFlowConcurrency()))

	intake := wf.NewTask("intake", func(ctx hatchet.Context, raw workflowrt.DevFlowInput) (workflowrt.DevFlowState, error) {
		return handleBugIntake(ctx, raw, rt.WithLinearFor(raw.SkipLinear))
	}, f.SandboxTaskOpts()...)

	reproduce := wf.NewDurableTask("reproduce", func(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput) (workflowrt.DevFlowState, error) {
		return handleBugReproduce(ctx, raw, intake, rt.WithLinearFor(raw.SkipLinear))
	}, f.SandboxTaskOpts(intake)...)

	fixBug := wf.NewDurableTask("fix-bug", func(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput) (workflowrt.DevFlowState, error) {
		return handleFixBug(ctx, raw, reproduce, rt.WithLinearFor(raw.SkipLinear))
	}, f.SandboxTaskOpts(reproduce)...)

	openPR := wf.NewTask("open-pr", func(ctx hatchet.Context, raw workflowrt.DevFlowInput) (workflowrt.DevFlowState, error) {
		return handleBugOpenPR(ctx, raw, fixBug, rt.WithLinearFor(raw.SkipLinear))
	}, f.SandboxTaskOpts(fixBug)...)

	codeReview := wf.NewDurableTask("code-review", func(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput) (workflowrt.DevFlowState, error) {
		return handleBugCodeReview(ctx, raw, openPR, rt.WithLinearFor(raw.SkipLinear))
	}, f.SandboxTaskOpts(openPR)...)

	ciAndFix := wf.NewDurableTask("ci-and-fix", func(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput) (workflowrt.DevFlowState, error) {
		return Flow{BaseFlow: f.WithLinearFor(raw.SkipLinear)}.handleBugCIAndFix(ctx, raw, codeReview)
	}, f.SandboxTaskOpts(codeReview)...)

	mergePR := wf.NewDurableTask("merge-pr", func(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput) (workflowrt.DevFlowState, error) {
		return handleBugMergePR(ctx, raw, ciAndFix, rt.WithLinearFor(raw.SkipLinear))
	}, f.SandboxTaskOpts(ciAndFix)...)

	wf.NewTask("conclude", func(ctx hatchet.Context, raw workflowrt.DevFlowInput) (workflowrt.DevFlowState, error) {
		return HandleBugConclude(ctx, raw, mergePR, rt.WithLinearFor(raw.SkipLinear))
	}, f.SandboxTaskOpts(mergePR)...)

	return wf
}

func handleBugIntake(ctx hatchet.Context, raw workflowrt.DevFlowInput, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	in, err := rt.ResolveBugFlowInput(raw, "")
	if err != nil {
		return workflowrt.DevFlowState{}, fmt.Errorf("intake: %w", err)
	}
	state := NewBugFlowState(in)
	state.Platform = cmp.Or(rt.ResolveProjectPlatform(state.Repo, state.Platform), state.EffectivePlatform())
	state.Dockerfile = rt.ResolveProjectDockerfile(state.Repo, state.Dockerfile)
	state.StagingCD = state.StagingCD || rt.ResolveProjectStagingCD(state.Repo)
	if err := rt.LoadAndApplyProjectDelta(ctx, &state); err != nil {
		return workflowrt.DevFlowState{}, fmt.Errorf("intake: %w", err)
	}

	codeRT, err := rt.WithCodeRunner(state)
	if err != nil {
		return workflowrt.DevFlowState{}, fmt.Errorf("intake: %w", err)
	}
	cloneURL, err := resolveBugCloneURL(in, state)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	admittedIncluded, err := hydrateBugLinearIssue(ctx, codeRT, &state)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}

	cloneSetup := workflowrt.ResolveCloneSetupCommand(state.SetupCommand, state.Dockerfile, state.UsesMacOSCodeRunner())
	cmd := buildBugCloneCommand(cloneURL, state.BaseBranch, state.Branch, in.GitAuthorName, in.GitAuthorEmail, cloneSetup)
	res, err := codeRT.Sandbox.RunStep(ctx, "intake", 1, microvm.Request{
		Command:     cmd,
		Credentials: []string{state.GitCredential()},
	})
	if err != nil {
		return workflowrt.DevFlowState{}, fmt.Errorf("intake: clone repo %s: %w", state.Repo, err)
	}
	state.RecordCodeWorkspaceResult(res)
	if sha := workflowrt.ParseHeadSHA(res.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	state.Trace = append(state.Trace, "intake:clone")

	if err := workflowrt.EnsureIntakeRootfsImage(ctx, codeRT, &state); err != nil {
		return state, err
	}
	if err := runDeferredBugSetup(ctx, codeRT, &state); err != nil {
		return state, err
	}
	if err := workflowrt.MaterializeLinearContextBundle(ctx, codeRT, &state, true, workflowrt.LinearContextMaterializedTrace, state.EffectiveRootfsImage()); err != nil {
		return state, fmt.Errorf("intake: %w", err)
	}

	if err := codeRT.MoveLinear(ctx, state.IssueID, "In Progress", "Hatchery Bug Intake", ""); err != nil {
		return state, fmt.Errorf("intake: move linear issue to In Progress: %w", err)
	}
	state.Trace = append(state.Trace, "linear:In Progress")
	codeRT.MirrorIncludedIssuesOnIntake(ctx, &state, admittedIncluded)
	return state, nil
}

func runDeferredBugSetup(ctx hatchet.Context, codeRT workflowrt.Runtime, state *workflowrt.DevFlowState) error {
	if state.UsesMacOSCodeRunner() || state.RootfsImage == "" || strings.TrimSpace(state.SetupCommand) == "" {
		return nil
	}
	stepRT := codeRT.WithProjectImage(state.EffectiveRootfsImage())
	setupRes, err := stepRT.Sandbox.RunStep(ctx, "intake-setup", 1, microvm.Request{
		Command:     workflowrt.BuildProjectSetupCommand(state.SetupCommand),
		ResumeFrom:  state.CodeWorkspaceID(),
		Image:       state.EffectiveRootfsImage(),
		Credentials: []string{state.GitCredential()},
	})
	if err != nil {
		return fmt.Errorf("intake: run setup_command on %s: %w", state.Repo, err)
	}
	state.RecordCodeWorkspaceResult(setupRes)
	if sha := workflowrt.ParseHeadSHA(setupRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	return nil
}

func handleBugReproduce(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	in, err := rt.ResolveBugFlowInputForState(raw, state)
	if err != nil {
		return state, fmt.Errorf("reproduce: %w", err)
	}
	state.SkipLinear = state.SkipLinear || in.SkipLinear
	codeRT, err := rt.WithCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("reproduce: %w", err)
	}
	codeRT.EmitPhaseTransition(ctx, state.IssueID, "reproduce", "running", "Reproducing bug", "reproduce", "")

	var humanGuidance string
	for attempt := 1; ; attempt++ {
		promptText, err := codeRT.RenderStagePrompt(
			prompts.BugReproducer,
			bugReproducerPromptData(state, humanGuidance),
			state.EffectivePlatform(),
			state.ProjectDelta,
		)
		if err != nil {
			return state, err
		}
		res, out, runErr := workflowrt.RunAgyStepWithAuthEscalation(ctx, codeRT, in, &state, workflowrt.AgyStepSpec{
			Workflow:     "bug-flow",
			Stage:        "reproduce",
			Cycle:        attempt,
			Model:        in.Models.BugReproducer,
			Mode:         workflowrt.AgyModeAuto,
			PromptName:   prompts.BugReproducer,
			Prompt:       promptText,
			JSONSchema:   prompts.BugReproVerdictSchema,
			ResumeFrom:   state.CodeWorkspaceID(),
			RestoreState: "In Progress",
		})
		state.RecordCodeWorkspaceResult(res)
		if runErr != nil {
			return state, runErr
		}

		verdict, err := parseAgyBugReproVerdict(out)
		if err != nil {
			return state, fmt.Errorf("reproduce attempt %d: %w", attempt, err)
		}

		switch verdict.Status {
		case "reproduced":
			state.BugReproStatus = "reproduced"
			state.RootCause = cmp.Or(verdict.RootCause, verdict.Summary)
			state.ReproTestPath = verdict.ReproTestPath
			state.ReproCommand = verdict.ReproCommand
			state.FailureExcerpt = verdict.FailureExcerpt
			state.Trace = append(state.Trace, "reproduce:reproduced")
			codeRT.EmitPhaseTransition(ctx, state.IssueID, "reproduce", "done", "Bug reproduced", "reproduce", state.RootCause)
			return state, nil
		case "already_fixed":
			state.BugReproStatus = "already_fixed"
			state.RootCause = cmp.Or(verdict.RootCause, verdict.Summary)
			state.ShortCircuited = true
			state.Trace = append(state.Trace, "reproduce:already_fixed")
			codeRT.EmitPhaseTransition(ctx, state.IssueID, "reproduce", "done", "Already fixed", "reproduce", state.RootCause)
			return state, nil
		case "cannot_reproduce":
			state.BugReproStatus = "cannot_reproduce"
			guidance, escErr := escalateBugReproGate(ctx, codeRT, in, &state, verdict, attempt)
			if escErr != nil {
				return state, escErr
			}
			humanGuidance = guidance
		}
	}
}

func escalateBugReproGate(
	ctx hatchet.DurableContext,
	codeRT workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	verdict bugReproVerdict,
	attempt int,
) (string, error) {
	if !in.WaitForHuman {
		maxAttempts := in.MaxPlanCycles
		if maxAttempts <= 0 {
			maxAttempts = workflowrt.DefaultDevFlowCycles
		}
		if attempt >= maxAttempts {
			return "", fmt.Errorf("reproduce: could not reproduce %s after %d attempt(s): %s", state.IssueID, attempt, verdict.Summary)
		}
		return "", nil
	}
	codeRT = codeRT.WithLinearFor(in.SkipLinear || state.SkipLinear)
	comment := formatBugReproEscalationComment(*state, verdict)
	if err := codeRT.MoveLinear(ctx, state.IssueID, "Needs Human", "Hatchery Bug Reproducer", comment); err != nil {
		return "", fmt.Errorf("reproduce: move issue to Needs Human: %w", err)
	}
	state.Trace = append(state.Trace, "linear:Needs Human")
	codeRT.EmitNeedsHumanWaiting(ctx, state.IssueID, "reproduce", "reproduce", "Reproduction needs guidance")

	gate, err := workflowrt.WaitHumanGate(ctx, in, state.IssueID, "repro", &state.Trace)
	if err != nil {
		return "", err
	}
	if gate.Action == "abort" {
		_ = codeRT.MoveLinear(ctx, state.IssueID, "Canceled", "Hatchery Bug Reproducer", formatBugReproAbortComment(gate.Feedback))
		state.Trace = append(state.Trace, "linear:Canceled")
		codeRT.RollbackIncludedIssues(ctx, state, "bug reproduction aborted")
		return "", fmt.Errorf("bug-flow aborted at reproduce gate: %s", cmp.Or(strings.TrimSpace(gate.Feedback), "operator aborted"))
	}
	if err := codeRT.MoveLinear(ctx, state.IssueID, "In Progress", "Hatchery Bug Reproducer", "Resuming bug reproduction with operator guidance."); err != nil {
		return "", fmt.Errorf("reproduce: restore issue to In Progress: %w", err)
	}
	state.Trace = append(state.Trace, "linear:In Progress")
	codeRT.EmitPhaseTransition(ctx, state.IssueID, "reproduce", "running", "Reproducing bug", "reproduce", "")
	return gate.Feedback, nil
}

func handleFixBug(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	if state.ShortCircuited {
		return state, nil
	}
	in, err := rt.ResolveBugFlowInputForState(raw, state)
	if err != nil {
		return state, fmt.Errorf("fix-bug: %w", err)
	}
	state.SkipLinear = state.SkipLinear || in.SkipLinear
	codeRT, err := rt.WithCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("fix-bug: %w", err)
	}
	codeRT.EmitPhaseTransition(ctx, state.IssueID, "fix", "running", "Implementing bugfix", "fix-bug", "")
	state.ImplCycles = 0
	if err := runSingleBugFixCycle(ctx, codeRT, in, &state, ""); err != nil {
		return state, err
	}
	if err := workflowrt.RefreshProjectRootfsImage(ctx, codeRT, &state); err != nil {
		return state, fmt.Errorf("fix-bug: %w", err)
	}
	return state, nil
}

func runSingleBugFixCycle(
	ctx hatchet.DurableContext,
	codeRT workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	feedback string,
) error {
	state.ImplCycles++
	fixPrompt, err := codeRT.RenderStagePrompt(
		prompts.BugFixer,
		bugFixerPromptData(*state, feedback),
		state.EffectivePlatform(),
		state.ProjectDelta,
	)
	if err != nil {
		return err
	}
	res, out, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, codeRT, in, state, workflowrt.AgyStepSpec{
		Workflow:     "bug-flow",
		Stage:        "fix-bug",
		Cycle:        state.ImplCycles,
		Model:        in.Models.BugFixer,
		Mode:         workflowrt.AgyModeAuto,
		PromptName:   prompts.BugFixer,
		Prompt:       fixPrompt,
		ResumeFrom:   state.CodeWorkspaceID(),
		RestoreState: "In Progress",
	})
	if err != nil {
		return err
	}
	state.RecordCodeWorkspaceResult(res)
	state.Diff = strings.TrimSpace(out.Response)
	state.Trace = append(state.Trace, fmt.Sprintf("fix-bug:%d", state.ImplCycles))
	return nil
}

func handleBugOpenPR(ctx hatchet.Context, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	if state.ShortCircuited {
		return state, nil
	}
	state.SkipLinear = state.SkipLinear || raw.SkipLinear
	codeRT, err := rt.WithCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("open-pr: %w", err)
	}
	provider, hasForge, err := resolveBugForgeProvider(codeRT, state)
	if err != nil {
		return state, fmt.Errorf("open-pr: init forge provider: %w", err)
	}

	pushCmd := buildBugOpenPRPushCommand(state.Branch, state.BaseBranch, state.IssueID, state.Title)
	pushRes, err := codeRT.Sandbox.RunStep(ctx, "open-pr", 1, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.CodeWorkspaceID(),
		Image:       state.EffectiveRootfsImage(),
		Credentials: []string{state.GitCredential()},
	})
	if err != nil {
		return state, fmt.Errorf("open-pr: push branch %s: %w", state.Branch, err)
	}
	state.RecordCodeWorkspaceResult(pushRes)
	if sha := workflowrt.ParseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	state.Trace = append(state.Trace, "git:push")

	if hasForge {
		pr, err := provider.CreateDraftPR(ctx, forge.CreatePRInput{
			Repo:  state.Repo,
			Head:  state.Branch,
			Base:  state.BaseBranch,
			Title: fmt.Sprintf("[Bug] %s: %s", state.IssueID, state.Title),
			Body:  buildBugDraftPRBody(state),
			Draft: true,
		})
		if err != nil {
			return state, fmt.Errorf("open-pr: create draft PR: %w", err)
		}
		state.PRNumber = pr.Number
		state.PRURL = pr.HTMLURL
		if pr.HeadSHA != "" {
			state.HeadSHA = pr.HeadSHA
		}
		state.Trace = append(state.Trace, "pr:draft")
	}
	return state, nil
}

func handleBugCodeReview(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	if state.ShortCircuited {
		return state, nil
	}
	in, err := rt.ResolveBugFlowInputForState(raw, state)
	if err != nil {
		return state, fmt.Errorf("code-review: %w", err)
	}
	state.SkipLinear = state.SkipLinear || in.SkipLinear
	codeRT, err := rt.WithCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("code-review: %w", err)
	}
	provider, hasForge, err := resolveBugForgeProvider(codeRT, state)
	if err != nil {
		return state, fmt.Errorf("code-review: init forge provider: %w", err)
	}
	if state.ImplCycles <= 0 {
		state.ImplCycles = 1
	}
	if err := runBugReviewAndReviseLoop(ctx, codeRT, provider, hasForge, in, &state); err != nil {
		return state, err
	}
	return state, nil
}

func runBugReviewAndReviseLoop(
	ctx hatchet.DurableContext,
	codeRT workflowrt.Runtime,
	provider forge.Provider,
	hasForge bool,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
) error {
	for {
		reviewCycle := state.ImplCycles
		verdict, err := runSandboxedBugReview(ctx, codeRT, in, state, reviewCycle)
		if err != nil {
			return err
		}
		state.ReviewVerdict = verdict.Verdict
		state.ReviewFeedback = verdict.Feedback

		if hasForge && state.PRNumber > 0 {
			if err := devflow.PostAutomatedCodeReviewToPR(ctx, provider, *state, reviewCycle, verdict); err != nil {
				return fmt.Errorf("code-review: post review to PR #%d: %w", state.PRNumber, err)
			}
			state.Trace = append(state.Trace, fmt.Sprintf("pr:code-review:%d:%s", reviewCycle, verdict.Verdict))
		}

		if verdict.Verdict == "approve" || state.ImplCycles >= in.MaxImplCycles {
			codeRT.RecordStageFirstPass(ctx, "code-review", reviewCycle, verdict.Verdict == "approve")
			return nil
		}

		if err := runSingleBugFixCycle(ctx, codeRT, in, state, verdict.Feedback); err != nil {
			return err
		}
		if err := pushBugReviewPatch(ctx, codeRT, state); err != nil {
			return err
		}
		if err := workflowrt.RefreshProjectRootfsImage(ctx, codeRT, state); err != nil {
			return fmt.Errorf("code-review: %w", err)
		}
		codeRT = codeRT.WithProjectImage(state.EffectiveRootfsImage())
	}
}

func runSandboxedBugReview(
	ctx hatchet.DurableContext,
	codeRT workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	state *workflowrt.DevFlowState,
	reviewCycle int,
) (workflowrt.ReviewVerdict, error) {
	promptText, err := codeRT.RenderStagePrompt(
		prompts.BugReviewer,
		bugReviewerPromptData(*state, reviewCycle),
		state.EffectivePlatform(),
		state.ProjectDelta,
	)
	if err != nil {
		return workflowrt.ReviewVerdict{}, err
	}
	res, out, err := workflowrt.RunAgyStepWithAuthEscalation(ctx, codeRT, in, state, workflowrt.AgyStepSpec{
		Workflow:     "bug-flow",
		Stage:        "code-review",
		Cycle:        reviewCycle,
		Model:        in.Models.BugReviewer,
		Mode:         workflowrt.AgyModePlan,
		PromptName:   prompts.BugReviewer,
		Prompt:       promptText,
		JSONSchema:   workflowrt.ReviewVerdictSchema,
		ResumeFrom:   state.CodeWorkspaceID(),
		RestoreState: "In Progress",
	})
	state.RecordCodeWorkspaceResult(res)
	if err != nil {
		return workflowrt.ReviewVerdict{}, err
	}
	verdict, err := workflowrt.ParseAgyReviewVerdict(out)
	if err != nil {
		return workflowrt.ReviewVerdict{}, fmt.Errorf("code-review cycle %d: %w", reviewCycle, err)
	}
	verdict, triageCost := workflowrt.TriageReviewVerdictIfNeeded(ctx, codeRT, in, state, workflowrt.MinorTriageSpec{
		Workflow:     "bug-flow",
		Stage:        "code-review",
		Cycle:        reviewCycle,
		AuthorRole:   "bug_fixer",
		AuthorModel:  in.Models.BugFixer,
		ResumeFrom:   state.CodeWorkspaceID(),
		RestoreState: "In Progress",
	}, verdict)
	state.Trace = append(state.Trace, fmt.Sprintf("code-review:%d:%s", reviewCycle, verdict.Verdict))
	codeRT.EmitAdversaryFindings(ctx, state.IssueID, "fix", "code-review", in.Models.BugReviewer, verdict, codeRT.VerdictCostUSD(in.Models.BugReviewer, out)+triageCost)
	return verdict, nil
}

func pushBugReviewPatch(ctx hatchet.Context, codeRT workflowrt.Runtime, state *workflowrt.DevFlowState) error {
	cycle := max(state.ImplCycles, 1)
	pushCmd := buildBugReviewFixPushCommand(state.Branch, state.IssueID, cycle)
	pushRes, err := codeRT.Sandbox.RunStep(ctx, "push-bug-fix", cycle, microvm.Request{
		Command:     pushCmd,
		ResumeFrom:  state.CodeWorkspaceID(),
		Image:       state.EffectiveRootfsImage(),
		Credentials: []string{state.GitCredential()},
	})
	if err != nil {
		return fmt.Errorf("code-review: push bug fix cycle %d to %s: %w", cycle, state.Branch, err)
	}
	state.RecordCodeWorkspaceResult(pushRes)
	if sha := workflowrt.ParseHeadSHA(pushRes.Stdout); sha != "" {
		state.HeadSHA = sha
	}
	state.Trace = append(state.Trace, "git:push")
	return nil
}

//nolint:unparam // preserves task handler signature for package unit tests
func handleBugCIAndFix(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	return New(rt).handleBugCIAndFix(ctx, raw, parent)
}

func (f Flow) handleBugCIAndFix(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task) (workflowrt.DevFlowState, error) {
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	if state.ShortCircuited {
		return state, nil
	}
	in, err := f.ResolveBugFlowInputForState(raw, state)
	if err != nil {
		return state, fmt.Errorf("ci-and-fix: %w", err)
	}
	f.EmitPhaseTransition(ctx, state.IssueID, "ci_and_merge", "running", "Running CI checks", "ci-and-fix", "")
	return devflow.Flow{BaseFlow: f.BaseFlow}.RunCIAndFix(ctx, in, state)
}

func handleBugMergePR(ctx hatchet.DurableContext, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	if state.ShortCircuited {
		return state, nil
	}
	in, err := rt.ResolveBugFlowInputForState(raw, state)
	if err != nil {
		return state, fmt.Errorf("merge-pr: %w", err)
	}
	state.SkipLinear = state.SkipLinear || in.SkipLinear
	codeRT, err := rt.WithCodeRunner(state)
	if err != nil {
		return state, fmt.Errorf("merge-pr: %w", err)
	}
	provider, hasForge, err := resolveBugForgeProvider(codeRT, state)
	if err != nil {
		return state, fmt.Errorf("merge-pr: init forge provider: %w", err)
	}

	if err := markBugPRReady(ctx, provider, hasForge, &state); err != nil {
		return state, err
	}

	if in.BugAutoMergeEnabled() && state.ReviewVerdict == "approve" && state.CIPassed {
		if err := autoMergeBugPR(ctx, provider, hasForge, &state); err != nil {
			return state, err
		}
		codeRT.RecordHumanPRRevisions(ctx, state)
		codeRT.EmitPhaseTransition(ctx, state.IssueID, "ci_and_merge", "done", "PR merged", "merge-pr", "")
		return state, nil
	}

	if !hasForge || state.PRNumber <= 0 {
		return state, errors.New("merge-pr: forge PR is required for human PR review fallback")
	}
	codeRT.EmitPRGateWaiting(ctx, state.IssueID, "ci_and_merge", "PR", "merge-pr", state.PRNumber, state.PRURL)
	outState, err := runBugPRHumanReviewFallback(ctx, codeRT, in, provider, state)
	if err == nil {
		codeRT.EmitPhaseTransitionWithPR(ctx, outState.IssueID, "ci_and_merge", "done", "PR merged", "merge-pr", "", outState.PRNumber, outState.PRURL)
	}
	return outState, err
}

func runBugPRHumanReviewFallback(
	ctx hatchet.DurableContext,
	codeRT workflowrt.Runtime,
	in workflowrt.DevFlowInput,
	provider forge.Provider,
	state workflowrt.DevFlowState,
) (workflowrt.DevFlowState, error) {
	if !in.WaitForHuman {
		return state, fmt.Errorf("merge-pr: autonomous auto-merge blocked (auto_merge=%t, review_verdict=%q, ci_passed=%t) and wait_for_human=false",
			in.BugAutoMergeEnabled(), state.ReviewVerdict, state.CIPassed)
	}
	reviewBody := formatBugPRReviewComment(in, state)
	if err := codeRT.MoveLinear(ctx, state.IssueID, "PR Review", "Hatchery PR Review", reviewBody); err != nil {
		return state, fmt.Errorf("merge-pr: move issue to PR Review: %w", err)
	}
	state.Trace = append(state.Trace, "linear:PR Review")
	outState, err := devflow.ObservePRSurface(ctx, codeRT, in, provider, state, devflow.ResolveBotUsername(in, state))
	if err == nil {
		codeRT.RecordHumanPRRevisions(ctx, outState)
	}
	return outState, err
}

func markBugPRReady(ctx hatchet.Context, provider forge.Provider, hasForge bool, state *workflowrt.DevFlowState) error {
	if !hasForge || state.PRNumber <= 0 {
		return nil
	}
	pr, err := provider.MarkPRReady(ctx, state.Repo, state.PRNumber)
	if err != nil {
		return fmt.Errorf("merge-pr: mark PR #%d ready: %w", state.PRNumber, err)
	}
	if pr.HTMLURL != "" {
		state.PRURL = pr.HTMLURL
	}
	if pr.HeadSHA != "" {
		state.HeadSHA = pr.HeadSHA
	}
	state.Trace = append(state.Trace, "pr:ready")
	return nil
}

func autoMergeBugPR(ctx hatchet.Context, provider forge.Provider, hasForge bool, state *workflowrt.DevFlowState) error {
	if !hasForge || state.PRNumber <= 0 {
		return nil
	}
	if err := provider.MergePR(ctx, state.Repo, state.PRNumber); err != nil {
		return fmt.Errorf("merge-pr: auto-merge PR #%d: %w", state.PRNumber, err)
	}
	devflow.RefreshMergedPRHeadSHA(ctx, provider, forge.PullRequest{}, state)
	state.PRApproved = true
	state.AutoMerged = true
	state.Trace = append(state.Trace, "pr:auto-merged")
	return nil
}

func HandleBugConclude(ctx hatchet.Context, raw workflowrt.DevFlowInput, parent *hatchet.Task, rt workflowrt.Runtime) (workflowrt.DevFlowState, error) {
	state, err := workflowrt.ReadParentState(ctx, parent)
	if err != nil {
		return workflowrt.DevFlowState{}, err
	}
	state.SkipLinear = state.SkipLinear || raw.SkipLinear
	rt = rt.WithLinearFor(state.SkipLinear)

	if !slices.Contains(state.Trace, "linear:Concluding") {
		if err := rt.MoveLinear(ctx, state.IssueID, "Concluding", "", ""); err != nil {
			return state, fmt.Errorf("conclude: move issue to Concluding: %w", err)
		}
		state.Trace = append(state.Trace, "linear:Concluding")
	}

	if !state.ShortCircuited {
		if err := rt.DeployToStagingIfEnabled(ctx, &state); err != nil {
			return state, err
		}
	}

	state.Report = formatBugFlowCompletionReport(state)
	state.FinalState = "Testing"
	state.Trace = append(state.Trace, "conclude", "linear:Testing")

	if err := rt.MoveLinear(ctx, state.IssueID, "Testing", "Hatchery Concluder", state.Report); err != nil {
		return state, fmt.Errorf("conclude: move issue to Testing: %w", err)
	}
	rt.ConcludeIncludedIssues(ctx, &state, "Testing", "Hatchery Concluder")
	if !state.SkipLinear {
		workflowrt.MaybeTriggerEpicBugVerification(ctx, rt, state.IssueID, state.Repo)
	}
	rt.EmitPhaseTransition(ctx, state.IssueID, "testing", "done", "Ready for Testing", "conclude", "")
	return state, nil
}
