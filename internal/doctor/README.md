# internal/doctor

`internal/doctor` powers the `hatchery doctor <project>` onboarding preflight CLI.

## Seams Checked

1. **Control Plane (`control_plane`)**
   - Project registry lookup (`--projects-file` / `HATCHERY_PROJECTS_FILE`) and Platform Pack resolution (`packs.Loader.Get`).
   - Git host (Forgejo or GitHub) bot authentication and push/write permissions.
   - Active Hatchery repository webhook presence.
   - Linear project resolution and required team workflow states (`In Progress`, `Done`, `Testing`, plus configured `trigger_states`).
2. **Repository (`repo`)**
   - Inspects `--repo-dir <path>` or shallow-clones `base_branch` into a cleaned-up temporary directory.
   - Checks pack convention files (`AGENTS.md`, `openspec/config.yaml`, `Makefile`) as non-blocking warnings when absent.
   - Validates optional `.hatchery/config.yaml` and `.hatchery/agents/*.md` via `packs.LoadProjectDelta`.
   - Verifies configured `design_system_path` and `screens_path` exist as regular files inside the repo.
   - Optionally runs `setup_command` (`--run-setup`) and asserts `git status --porcelain` stays clean.
3. **Worker Capabilities (`worker`)**
   - Verifies every binary declared in `pack.Config.RequiresTools` (e.g., `xcodebuild`, `xcrun`, `sips`, `img2webp`, `axe`, `lockf` for `ios`; `git`, `sh` for `default`) locally or over `--worker-ssh <host>`.
