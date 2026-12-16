<!-- hatchery:prompt_template=designer.tmpl -->
{
  "IssueID": "SAC-910",
  "Title": "Redesign Daily Habit Streak Card and Quick-Log Sheet",
  "IssueDescription": "Design the iOS Daily Habit Streak Card and Quick-Log Bottom Sheet strictly using the semantic design tokens in docs/design-system.md and docs/screens.md. Cover all required iOS states (Default, Active, Empty, Loading/Skeleton, Error/Offline, Dark/Light), SwiftUI spring motion choreography (150-320ms), sensoryFeedback haptics, accessibilityReduceMotion fallback, and offline hatchery-mockup artifacts under $HATCHERY_SCRATCH_DIR/design/design/.",
  "Repo": "eval/polestr-ios",
  "BaseBranch": "main",
  "DesignBranch": "design/sac-910",
  "ChangeID": "habit-streak-sheet",
  "ChangeDir": "openspec/changes/habit-streak-sheet",
  "CodeRunner": "macos",
  "VerifyCommand": "swift test",
  "IOSUIDesignEnabled": true,
  "DesignSystemPath": "docs/design-system.md",
  "ScreensPath": "docs/screens.md",
  "MobbinCollections": ["Polestr UI & Motion References"],
  "MockupViewport": "393x852",
  "ProposalHumanNotes": "Approved Direction B (Compact Streak Ring + Detent Quick-Log Sheet). Keep colors strictly on Polestr design tokens and ensure Reduce Motion disables spring bounce."
}
