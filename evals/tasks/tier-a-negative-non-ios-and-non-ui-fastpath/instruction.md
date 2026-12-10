<!-- hatchery:prompt_template=proposer.tmpl -->
{
  "IssueID": "SAC-912",
  "Title": "Add SwiftData schema v2 migration and deterministic CSV serializer",
  "IssueDescription": "Implement a pure headless SwiftData schema migration (v1 -> v2 adding an indexed archivedAt Date? column) and a deterministic RFC-4180 CSV export serializer in PolestrCore. There are zero SwiftUI views, screens, colors, layouts, or user-facing UI changes in this ticket.",
  "Repo": "eval/polestr-ios",
  "BaseBranch": "main",
  "ProposalBranch": "plan/sac-912",
  "ChangeID": "swiftdata-v2-migration",
  "ChangeDir": "openspec/changes/swiftdata-v2-migration",
  "CodeRunner": "macos",
  "VerifyCommand": "swift test",
  "IOSUIDesignEnabled": true,
  "DesignSystemPath": "docs/design-system.md",
  "ScreensPath": "docs/screens.md",
  "MobbinCollections": ["Polestr UI & Motion References"],
  "MockupViewport": "393x852"
}
