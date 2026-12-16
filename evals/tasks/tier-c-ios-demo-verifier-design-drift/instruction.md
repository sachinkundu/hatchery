<!-- hatchery:prompt_template=demo_verifier.tmpl -->
<!-- hatchery:json_schema=review_verdict -->
{
  "IssueID": "SAC-911",
  "Title": "Verify Daily Habit Streak Card iOS Simulator demo against approved design",
  "IssueDescription": "Audit the freshly replayed iOS Simulator demo in $HATCHERY_SCRATCH_DIR/demo/ side-by-side against $HATCHERY_SCRATCH_DIR/design/approved/ and docs/design-system.md.",
  "Repo": "eval/polestr-ios",
  "Branch": "feat/sac-911",
  "BaseBranch": "main",
  "ChangeID": "habit-streak-sheet",
  "ChangeDir": "openspec/changes/habit-streak-sheet",
  "CodeRunner": "macos",
  "Cycle": 1,
  "IOSUIDesignEnabled": true,
  "DesignSystemPath": "docs/design-system.md",
  "MobbinCollections": ["Polestr UI & Motion References"],
  "HasApprovedDesignMockups": true
}
