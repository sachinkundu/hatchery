# Hatchery Agent Prompt Templates

This directory contains the external Go `text/template` files rendered for each `dev-flow` agent role. Prompts are loaded at runtime via `HATCHERY_PROMPTS_DIR` (default: `prompts`, or `/opt/hatchery/prompts` in `deploy/hatchery.service`) through the `prompts.Loader` / `prompts.Store` interfaces in `internal/prompts`.

Templates are executed with `missingkey=error` and provide the helper function `truncate <string> <maxLen>`.

## Templates & Variables

| File | Role | Variables |
| :--- | :--- | :--- |
| `planner.tmpl` | Planner | `IssueID`, `Title`, `IssueDescription`, `Repo`, `Branch`, `BaseBranch`, `Plan`, `Feedback` |
| `plan_reviewer.tmpl` | Plan Reviewer | `IssueID`, `Title`, `IssueDescription`, `Plan` |
| `implementer.tmpl` | Implementer | `IssueID`, `Title`, `IssueDescription`, `Plan`, `Feedback`, `VerifyCommand`, `Branch`, `BaseBranch` |
| `code_reviewer.tmpl` | Code Reviewer | `IssueID`, `Title`, `IssueDescription`, `Plan`, `Branch`, `BaseBranch` |
| `ci_fixer.tmpl` | CI Fixer | `IssueID`, `Title`, `Branch`, `BaseBranch`, `HeadSHA`, `Summary`, `FailingLogs`, `HumanGuidance`, `VerifyCommand` |
| `pr_feedback.tmpl` | PR Feedback Implementer | `IssueID`, `Title`, `IssueDescription`, `Plan`, `PRURL`, `Branch`, `PRFeedback`, `ReviewFeedback`, `VerifyCommand` |
| `concluder.tmpl` | Concluder | `IssueID`, `Title`, `IssueDescription`, `Repo`, `BaseBranch`, `PRURL`, `PlanCycles`, `ImplCycles`, `CICycles`, `PRFeedbackCycles`, `Plan`, `Diff` |
