# Hatchery Agent Prompt Templates (OpenSpec Flow)

This directory contains the external Go `text/template` files rendered for each `dev-flow` and sub-flow agent role. Prompts are loaded at runtime via `HATCHERY_PROMPTS_DIR` (default: `prompts`, or `/opt/hatchery/prompts` in `deploy/hatchery.service`) through the `prompts.Loader` / `prompts.Store` interfaces in `internal/prompts`.

Templates are executed with `missingkey=error` and provide the helper function `truncate <string> <maxLen>`.

## Templates & Variables

| File | Sub-Flow / Stage | Role | Variables |
| :--- | :--- | :--- | :--- |
| `proposer.tmpl` | `dev-flow` (`propose-and-review`) | OpenSpec Proposer (Explore + `proposal.md`) | `IssueID`, `Title`, `IssueDescription`, `Repo`, `BaseBranch`, `ProposalBranch`, `ChangeID`, `ChangeDir`, `Feedback` |
| `proposal_reviewer.tmpl` | `dev-flow` (`propose-and-review`) | Proposal Reviewer | `IssueID`, `Title`, `IssueDescription`, `BaseBranch`, `ChangeID`, `ChangeDir` |
| `designer.tmpl` | `dev-flow` (`design-and-review`) | OpenSpec Designer (`design.md` from repo architecture) | `IssueID`, `Title`, `IssueDescription`, `Repo`, `BaseBranch`, `DesignBranch`, `ChangeID`, `ChangeDir`, `Feedback` |
| `design_reviewer.tmpl` | `dev-flow` (`design-and-review`) | Design Reviewer | `IssueID`, `Title`, `IssueDescription`, `BaseBranch`, `ChangeID`, `ChangeDir` |
| `spec_tasks.tmpl` | `dev-flow` (`specs-and-tasks`) | Spec & Task Generator (`specs/**` + `tasks.md`) | `IssueID`, `Title`, `IssueDescription`, `Repo`, `BaseBranch`, `ChangeID`, `ChangeDir`, `Feedback` |
| `spec_tasks_reviewer.tmpl` | `dev-flow` (`specs-and-tasks`) | Spec & Task Reviewer | `IssueID`, `Title`, `IssueDescription`, `BaseBranch`, `ChangeID`, `ChangeDir` |
| `implementer.tmpl` | `dev-flow` (`apply-change` / `revise-if-needed`) | Implementer (`apply-change`) | `IssueID`, `Title`, `IssueDescription`, `ChangeID`, `ChangeDir`, `Feedback`, `VerifyCommand`, `Branch`, `BaseBranch` |
| `openspec_verifier.tmpl` | `dev-flow` / `code-review-flow` | OpenSpec Verifier (`verify-change`) | `IssueID`, `Title`, `IssueDescription`, `ChangeID`, `ChangeDir`, `Branch`, `BaseBranch` |
| `code_reviewer.tmpl` | `dev-flow` / `code-review-flow` | Code Quality Reviewer | `IssueID`, `Title`, `IssueDescription`, `ChangeID`, `ChangeDir`, `Branch`, `BaseBranch` |
| `security_reviewer.tmpl` | `dev-flow` / `code-review-flow` | Security & SAST Reviewer | `IssueID`, `Title`, `IssueDescription`, `ChangeID`, `ChangeDir`, `Branch`, `BaseBranch` |
| `ci_fixer.tmpl` | `dev-flow` (`ci-and-fix`) | CI Fixer | `IssueID`, `Title`, `ChangeID`, `ChangeDir`, `Branch`, `BaseBranch`, `HeadSHA`, `Summary`, `FailingLogs`, `HumanGuidance`, `VerifyCommand` |
| `pr_feedback.tmpl` | `dev-flow` (`pr-review`) | PR Feedback Implementer | `IssueID`, `Title`, `IssueDescription`, `ChangeID`, `ChangeDir`, `PRURL`, `Branch`, `BaseBranch`, `PRFeedback`, `ReviewFeedback`, `VerifyCommand` |
| `archiver.tmpl` | `dev-flow` (`archive-change`) | Post-PR-Approval Archiver (`archive-change` on `BaseBranch`) | `IssueID`, `Title`, `Repo`, `PRURL`, `ChangeID`, `ChangeDir`, `BaseBranch` |
| `concluder.tmpl` | `dev-flow` (`conclude`) | Concluder (Compound Loop on `BaseBranch`) | `IssueID`, `Title`, `IssueDescription`, `Repo`, `BaseBranch`, `ChangeID`, `ArchivedChangeDir`, `ProposalPRURL`, `DesignPRURL`, `PRURL`, `ProposalCycles`, `DesignCycles`, `SpecTasksCycles`, `ImplCycles`, `CICycles`, `PRFeedbackCycles`, `Diff` |
