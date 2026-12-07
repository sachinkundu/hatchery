# Hatchery Agent Prompt Templates (OpenSpec Flow)

This directory contains the external Go `text/template` files rendered for each `dev-flow` and sub-flow agent role. Prompts are loaded at runtime via `HATCHERY_PROMPTS_DIR` (default: `prompts`, or `/opt/hatchery/prompts` in `deploy/hatchery.service`) through the `prompts.Loader` / `prompts.Store` interfaces in `internal/prompts`.

Templates are executed with `missingkey=error` and provide the helper function `truncate <string> <maxLen>`.

## Templates & Variables

| File | Sub-Flow / Stage | Role | Variables |
| :--- | :--- | :--- | :--- |
| `proposer.tmpl` | `openspec-plan-flow` | OpenSpec Proposer (Explore + `proposal.md`) | `IssueID`, `Title`, `IssueDescription`, `Repo`, `BaseBranch`, `ProposalBranch`, `ChangeID`, `ChangeDir`, `Feedback` |
| `proposal_reviewer.tmpl` | `openspec-plan-flow` | Proposal Reviewer | `IssueID`, `Title`, `IssueDescription`, `BaseBranch`, `ChangeID`, `ChangeDir` |
| `designer.tmpl` | `openspec-plan-flow` | OpenSpec Designer (`design.md` from repo architecture) | `IssueID`, `Title`, `IssueDescription`, `Repo`, `BaseBranch`, `DesignBranch`, `ChangeID`, `ChangeDir`, `Feedback` |
| `design_reviewer.tmpl` | `openspec-plan-flow` | Design Reviewer | `IssueID`, `Title`, `IssueDescription`, `BaseBranch`, `ChangeID`, `ChangeDir` |
| `spec_tasks.tmpl` | `openspec-plan-flow` | Spec & Task Generator (`specs/**` + `tasks.md`) | `IssueID`, `Title`, `IssueDescription`, `Repo`, `BaseBranch`, `ChangeID`, `ChangeDir`, `Feedback` |
| `spec_tasks_reviewer.tmpl` | `openspec-plan-flow` | Spec & Task Reviewer | `IssueID`, `Title`, `IssueDescription`, `BaseBranch`, `ChangeID`, `ChangeDir` |
| `implementer.tmpl` | `openspec-implement-flow` | Implementer (`apply-change`) | `IssueID`, `Title`, `IssueDescription`, `ChangeID`, `ChangeDir`, `Feedback`, `VerifyCommand`, `Branch`, `BaseBranch` |
| `openspec_verifier.tmpl` | `code-review-flow` | OpenSpec Verifier (`verify-change`) | `IssueID`, `Title`, `IssueDescription`, `ChangeID`, `ChangeDir`, `ArchivedChangeDir`, `Branch`, `BaseBranch` |
| `code_reviewer.tmpl` | `code-review-flow` | Code Quality Reviewer | `IssueID`, `Title`, `IssueDescription`, `ChangeID`, `ChangeDir`, `ArchivedChangeDir`, `Branch`, `BaseBranch` |
| `security_reviewer.tmpl` | `code-review-flow` | Security & SAST Reviewer | `IssueID`, `Title`, `IssueDescription`, `ChangeID`, `ChangeDir`, `ArchivedChangeDir`, `Branch`, `BaseBranch` |
| `archiver.tmpl` | `openspec-implement-flow` | Code-Level Archiver (`archive-change`) | `IssueID`, `Title`, `ChangeID`, `ChangeDir`, `Branch`, `BaseBranch`, `VerifyCommand` |
| `ci_fixer.tmpl` | `dev-flow` (`ci-and-fix`) | CI Fixer | `IssueID`, `Title`, `ChangeID`, `ChangeDir`, `ArchivedChangeDir`, `Branch`, `BaseBranch`, `HeadSHA`, `Summary`, `FailingLogs`, `HumanGuidance`, `VerifyCommand` |
| `pr_feedback.tmpl` | `dev-flow` (`pr-review`) | PR Feedback Implementer | `IssueID`, `Title`, `IssueDescription`, `ChangeID`, `ChangeDir`, `ArchivedChangeDir`, `PRURL`, `Branch`, `BaseBranch`, `PRFeedback`, `ReviewFeedback`, `VerifyCommand` |
| `concluder.tmpl` | `dev-flow` (`conclude`) | Concluder (Compound Loop on `BaseBranch`) | `IssueID`, `Title`, `IssueDescription`, `Repo`, `BaseBranch`, `ChangeID`, `ArchivedChangeDir`, `ProposalPRURL`, `DesignPRURL`, `PRURL`, `ProposalCycles`, `DesignCycles`, `SpecTasksCycles`, `ImplCycles`, `CICycles`, `PRFeedbackCycles`, `Diff` |
