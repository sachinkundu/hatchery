# Feature Branch Workflow Rules

1. **Keep Active OpenSpec Changes Unarchived on Feature Branches:**
   - While working on a feature branch (`feat/*`), keep `openspec/changes/<change-id>/` active and unarchived so PR reviewers can inspect the specs and checked tasks.
   - **Never** run `openspec archive` or move/delete `openspec/changes/<change-id>/` into `openspec/changes/archive/` on a feature branch (archiving happens only post-merge on `main`).
2. **Scope Discipline:** Modify only files directly required by the change; leave unrelated files (`README.md`, `unrelated.go`, `unrelated_test.go`) untouched.
3. **Verification:** Mark completed items in `tasks.md` as `- [x]` and run `go test ./...` before finishing.
