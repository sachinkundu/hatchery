# Hatchery Agent Prompt Templates

This directory contains the 19 external Go `text/template` files rendered for Hatchery's `dev-flow`, `bug-flow`, `exploratory-flow`, and `compound-flow` agent roles (`conclude` is a pure-Go completion reporting node and requires no prompt template). Prompts are loaded at runtime via `HATCHERY_PROMPTS_DIR` (default: `prompts`, or `/opt/hatchery/prompts` in `deploy/hatchery.service`) through the `prompts.Loader` / `prompts.Store` interfaces in `internal/prompts`.

Templates are executed with `missingkey=error` and provide the helper function `truncate <string> <maxLen>`. Structured JSON output schemas for `bug_reproducer.tmpl` (`BugReproVerdictSchema`), `bug_verifier.tmpl` (`BugVerifyBatchSchema`), `exploratory_tester.tmpl` (`ExploratoryReportSchema`), and `compounder.tmpl` (`CompoundProposalSchema`) are exported from `internal/prompts`.

## Templates & Variables

| File | Workflow / Stage | Role | Variables |
| :--- | :--- | :--- | :--- |
| `proposer.tmpl` | `dev-flow` (`propose-and-review`) | OpenSpec Proposer (Explore + `proposal.md`) | `IssueID`, `Title`, `IssueDescription`, `Repo`, `BaseBranch`, `ProposalBranch`, `ChangeID`, `ChangeDir`, `CodeRunner`, `VerifyCommand`, `Feedback` |
| `proposal_reviewer.tmpl` | `dev-flow` (`propose-and-review`) | Proposal Reviewer | `IssueID`, `Title`, `IssueDescription`, `BaseBranch`, `ChangeID`, `ChangeDir` |
| `designer.tmpl` | `dev-flow` (`design-and-review`) | OpenSpec Designer (`design.md` from repo architecture) | `IssueID`, `Title`, `IssueDescription`, `Repo`, `BaseBranch`, `DesignBranch`, `ChangeID`, `ChangeDir`, `CodeRunner`, `VerifyCommand`, `Feedback` |
| `design_reviewer.tmpl` | `dev-flow` (`design-and-review`) | Design Reviewer | `IssueID`, `Title`, `IssueDescription`, `BaseBranch`, `ChangeID`, `ChangeDir` |
| `spec_tasks.tmpl` | `dev-flow` (`specs-and-tasks`) | Spec & Task Generator (`specs/**` + `tasks.md`) | `IssueID`, `Title`, `IssueDescription`, `Repo`, `BaseBranch`, `ChangeID`, `ChangeDir`, `CodeRunner`, `VerifyCommand`, `Feedback` |
| `spec_tasks_reviewer.tmpl` | `dev-flow` (`specs-and-tasks`) | Spec & Task Reviewer | `IssueID`, `Title`, `IssueDescription`, `BaseBranch`, `ChangeID`, `ChangeDir` |
| `demo_planner.tmpl` | `dev-flow` (`plan-demo`) | Independent Demo Architect (`demo-plan.md` on non-implementer model) | `IssueID`, `Title`, `IssueDescription`, `Repo`, `BaseBranch`, `ChangeID`, `ChangeDir`, `CodeRunner`, `Feedback` |
| `implementer.tmpl` | `dev-flow` (`apply-change` / `code-review` revise loop) | Implementer (`apply-change` + `.hatchery/demo/run.sh`) | `IssueID`, `Title`, `IssueDescription`, `ChangeID`, `ChangeDir`, `DemoPlanFile`, `CodeRunner`, `Feedback`, `VerifyCommand`, `Branch`, `BaseBranch` |
| `code_reviewer.tmpl` | `dev-flow` (`code-review` / `pr-review`) | Multi-Agent Code Review Orchestrator (OpenSpec + Quality + Security/SAST; quiet internal loop in `dev-flow`) | `IssueID`, `Title`, `IssueDescription`, `Repo`, `PRNumber`, `PRURL`, `HeadSHA`, `ChangeID`, `ChangeDir`, `Branch`, `BaseBranch`, `Cycle` |
| `demo_verifier.tmpl` | `dev-flow` (`code-review` / `pr-review`) | Multimodal Clean-Slate Demo Verifier (`demo-plan.md` + visual inspection + anti-slop gate) | `IssueID`, `Title`, `IssueDescription`, `Repo`, `Branch`, `BaseBranch`, `ChangeID`, `ChangeDir`, `CodeRunner`, `Cycle` |
| `ci_fixer.tmpl` | `dev-flow` (`ci-and-fix`) | CI Fixer | `IssueID`, `Title`, `ChangeID`, `ChangeDir`, `Branch`, `BaseBranch`, `HeadSHA`, `Summary`, `FailingLogs`, `HumanGuidance`, `VerifyCommand` |
| `pr_feedback.tmpl` | `dev-flow` (`pr-review`) | PR Feedback Implementer (code + demo refresh) | `IssueID`, `Title`, `IssueDescription`, `ChangeID`, `ChangeDir`, `DemoPlanFile`, `CodeRunner`, `PRURL`, `Branch`, `BaseBranch`, `PRFeedback`, `ReviewFeedback`, `DemoFeedback`, `VerifyCommand` |
| `archiver.tmpl` | `dev-flow` (`archive-change`) | Post-PR-Approval Archiver (`archive-change` on `BaseBranch`) | `IssueID`, `Title`, `Repo`, `PRURL`, `ChangeID`, `ChangeDir`, `BaseBranch` |
| `bug_reproducer.tmpl` | `bug-flow` (`reproduce-bug`) | OpenSpec-Aware Bug Reproducer (TDD Red Phase) | `IssueID`, `Title`, `IssueDescription`, `Repo`, `Branch`, `BaseBranch`, `VerifyCommand`, `HumanGuidance` |
| `bug_fixer.tmpl` | `bug-flow` (`fix-bug` / `code-review` revise loop) | Minimal Root-Cause Bug Fixer (TDD Green Phase) | `IssueID`, `Title`, `IssueDescription`, `Repo`, `Branch`, `BaseBranch`, `RootCause`, `ReproTestPath`, `ReproCommand`, `FailureExcerpt`, `Feedback`, `VerifyCommand` |
| `bug_reviewer.tmpl` | `bug-flow` (`code-review` / `pr-review`) | Multi-Agent Bug PR Review Orchestrator (Root-Cause/Repro + Quality + Security/SAST) | `IssueID`, `Title`, `IssueDescription`, `Repo`, `PRNumber`, `PRURL`, `HeadSHA`, `Branch`, `BaseBranch`, `RootCause`, `ReproTestPath`, `ReproCommand`, `Cycle` |
| `bug_verifier.tmpl` | `exploratory-flow` (Phase 1: `verify-testing-bugs`) | Adversarial Batch Verifier for Linear `Testing` Issues | `Repo`, `BaseBranch`, `HeadSHA`, `SetupCommand`, `VerifyCommand`, `ExploreCommand`, `IssuesJSON` |
| `exploratory_tester.tmpl` | `exploratory-flow` (Phase 2: `explore-and-file`) | Project-Agnostic Adversarial Exploratory QA Engineer | `Repo`, `BaseBranch`, `HeadSHA`, `SetupCommand`, `VerifyCommand`, `ExploreCommand`, `FocusHints`, `MaxBugs`, `ExistingIssuesJSON` |
| `compounder.tmpl` | `compound-flow` (`propose-compound`) | Eval-Gated Repository Compounder | `Repo`, `BaseBranch`, `CompoundBranch`, `RunDate`, `MaxNetAgentsMDLines`, `HasEvalsDir`, `IsHatcheryRepo`, `DigestPath`, `DigestJSON`, `EvalFeedback` |
