package gitctrl

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hatchery/internal/microvm"
)

func runGitHelper(t *testing.T, dir string, extraEnv []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	env := append(os.Environ(),
		"GIT_AUTHOR_NAME=Test Author",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test Author",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	env = append(env, extraEnv...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runGitHelper(t, dir, nil, args...)
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\noutput:\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(out)
}

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func setupBareAndSeedRepo(t *testing.T, files map[string]string) (bareDir, seedSHA string) {
	t.Helper()
	tmp := t.TempDir()
	bareDir = filepath.Join(tmp, "remote.git")
	seedDir := filepath.Join(tmp, "seed")
	if err := os.MkdirAll(bareDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(seedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	mustGit(t, bareDir, "init", "--bare", "--initial-branch=main")
	mustGit(t, seedDir, "init", "--initial-branch=main")
	mustGit(t, seedDir, "remote", "add", "origin", bareDir)
	for rel, content := range files {
		writeTestFile(t, seedDir, rel, content)
	}
	mustGit(t, seedDir, "add", "-A")
	mustGit(t, seedDir, "commit", "-m", "initial seed")
	mustGit(t, seedDir, "push", "-u", "origin", "main")
	seedSHA = mustGit(t, seedDir, "rev-parse", "HEAD")
	return bareDir, seedSHA
}

func TestCloneInstallsPreCommitHookAndEnforcesAgentReadOnlyGit(t *testing.T) {
	bareDir, seedSHA := setupBareAndSeedRepo(t, map[string]string{
		"README.md": "# Test Repo\n",
	})
	scratchDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv(microvm.EnvScratchDir, scratchDir)

	// Fail closed when scratch dir is unset.
	failDir := t.TempDir()
	if _, err := (Runner{Dir: failDir, Env: []string{"PATH=" + os.Getenv("PATH")}}).Clone(CloneOptions{
		URL:        bareDir,
		BaseBranch: "main",
		Branch:     "hatchery/no-scratch",
	}); err == nil || !strings.Contains(err.Error(), microvm.EnvScratchDir) {
		t.Fatalf("expected error when %s is unset, got %v", microvm.EnvScratchDir, err)
	}

	// Clone via CLI args round-trip.
	var stdout, stderr bytes.Buffer
	code := RunCLIWithIO(workDir, CloneArgs(CloneOptions{
		URL:         bareDir,
		BaseBranch:  "main",
		Branch:      "hatchery/sac-536",
		AuthorName:  "Hatchery Bot",
		AuthorEmail: "bot@hatchery.local",
	}), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("clone CLI exited %d: stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	if !strings.Contains(stdout.String(), "HEAD_SHA="+seedSHA) {
		t.Fatalf("clone stdout missing HEAD_SHA=%s:\n%s", seedSHA, stdout.String())
	}

	// Verify hook file mode, content, and git core.hooksPath.
	hookPath := filepath.Join(scratchDir, microvm.ScratchSubpathHooks, "pre-commit")
	info, err := os.Stat(hookPath)
	if err != nil {
		t.Fatalf("stat pre-commit hook: %v", err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("pre-commit hook mode = %o, want executable", info.Mode().Perm())
	}
	gotHooksPath := mustGit(t, workDir, "config", "core.hooksPath")
	wantHooksDir := filepath.Join(scratchDir, microvm.ScratchSubpathHooks)
	if gotHooksPath != wantHooksDir {
		t.Fatalf("core.hooksPath = %q, want %q", gotHooksPath, wantHooksDir)
	}
	if gotName := mustGit(t, workDir, "config", "user.name"); gotName != "Hatchery Bot" {
		t.Fatalf("user.name = %q, want Hatchery Bot", gotName)
	}
	if gotEmail := mustGit(t, workDir, "config", "user.email"); gotEmail != "bot@hatchery.local" {
		t.Fatalf("user.email = %q, want bot@hatchery.local", gotEmail)
	}

	// Optional shellcheck verification when installed.
	if scBin, err := exec.LookPath("shellcheck"); err == nil {
		if out, scErr := exec.Command(scBin, "-S", "warning", hookPath).CombinedOutput(); scErr != nil {
			t.Fatalf("pre-commit hook failed shellcheck: %v\n%s", scErr, string(out))
		}
	}

	// Simulate agent editing a file and attempting `git commit` with HATCHERY_AGENT_TURN=1.
	writeTestFile(t, workDir, "app.go", "package main\n")
	agentEnv := []string{EnvAgentTurn + "=1"}

	// Read-only git commands remain fully functional during agent turns.
	for _, roArgs := range [][]string{{"status", "--short"}, {"diff"}, {"log", "-n", "1", "--oneline"}} {
		if out, roErr := runGitHelper(t, workDir, agentEnv, roArgs...); roErr != nil {
			t.Fatalf("read-only git %v failed during agent turn: %v\n%s", roArgs, roErr, out)
		}
	}

	// Staging is permitted, but committing MUST be blocked by pre-commit hook!
	if out, addErr := runGitHelper(t, workDir, agentEnv, "add", "app.go"); addErr != nil {
		t.Fatalf("git add failed: %v\n%s", addErr, out)
	}
	commitOut, commitErr := runGitHelper(t, workDir, agentEnv, "commit", "-m", "agent rogue commit")
	if commitErr == nil {
		t.Fatalf("expected pre-commit hook to block git commit with %s=1, but it succeeded:\n%s", EnvAgentTurn, commitOut)
	}
	if !strings.Contains(commitOut, "Hatchery owns git commits") {
		t.Fatalf("unexpected pre-commit hook error output:\n%s", commitOut)
	}
	if gotSHA := mustGit(t, workDir, "rev-parse", "HEAD"); gotSHA != seedSHA {
		t.Fatalf("HEAD advanced despite blocked agent commit: got %s, want %s", gotSHA, seedSHA)
	}

	// Hatchery's own Go git controller (running WITHOUT HATCHERY_AGENT_TURN=1) commits and pushes cleanly!
	res, err := (Runner{Dir: workDir}).CommitPush(CommitPushOptions{
		Branch:             "hatchery/sac-536",
		Message:            "feat(SAC-536): controller commit",
		SetUpstream:        true,
		ReportChangedFiles: true,
	})
	if err != nil {
		t.Fatalf("controller CommitPush failed: %v", err)
	}
	if !res.Committed || !res.Pushed || res.HeadSHA == seedSHA {
		t.Fatalf("unexpected CommitPush result: %+v", res)
	}
	if !slices.Equal(res.ChangedFiles, []string{"app.go"}) {
		t.Fatalf("ChangedFiles = %v, want [app.go]", res.ChangedFiles)
	}
}

func TestCommitPushDirtyCleanAllowedPathsAndFailures(t *testing.T) {
	bareDir, seedSHA := setupBareAndSeedRepo(t, map[string]string{
		"README.md": "# Seed\n",
	})
	scratchDir := t.TempDir()
	workDir := t.TempDir()
	t.Setenv(microvm.EnvScratchDir, scratchDir)

	r := Runner{Dir: workDir}
	if _, err := r.Clone(CloneOptions{
		URL:         bareDir,
		BaseBranch:  "main",
		Branch:      "hatchery/sac-536-test",
		AuthorName:  "Bot",
		AuthorEmail: "bot@local",
	}); err != nil {
		t.Fatalf("Clone: %v", err)
	}

	t.Run("allowed paths stages only listed paths and creates anchor when empty", func(t *testing.T) {
		writeTestFile(t, workDir, "openspec/changes/sac-536/proposal.md", "# Proposal\n")
		writeTestFile(t, workDir, "unrelated.txt", "should not be staged\n")

		var stdout, stderr bytes.Buffer
		code := RunCLIWithIO(workDir, CommitPushArgs(CommitPushOptions{
			Branch:               "hatchery/sac-536-proposal",
			CreateBranch:         true,
			Message:              "docs(SAC-536): proposal",
			AllowedPaths:         []string{"openspec/changes/sac-536/proposal.md", "openspec/changes/sac-536/.openspec.yaml"},
			AllowEmptyAnchorBase: "main",
			SetUpstream:          true,
		}), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("CommitPush CLI exited %d: stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "PUSHED=true") {
			t.Fatalf("missing PUSHED=true:\n%s", stdout.String())
		}
		files := mustGit(t, workDir, "diff", "--name-only", "origin/main..HEAD")
		if files != "openspec/changes/sac-536/proposal.md" {
			t.Fatalf("staged files = %q, want only proposal.md", files)
		}
		// Clean up unrelated untracked file before subsequent subtests.
		_ = os.Remove(filepath.Join(workDir, "unrelated.txt"))
	})

	t.Run("clean tree is a clean no-op commit that still pushes", func(t *testing.T) {
		beforeSHA := mustGit(t, workDir, "rev-parse", "HEAD")
		res, err := r.CommitPush(CommitPushOptions{
			Branch:             "hatchery/sac-536-proposal",
			Message:            "docs(SAC-536): no-op",
			ReportChangedFiles: true,
		})
		if err != nil {
			t.Fatalf("clean CommitPush failed: %v", err)
		}
		if res.Committed || !res.Pushed || res.HeadSHA != beforeSHA || len(res.ChangedFiles) != 0 {
			t.Fatalf("unexpected clean CommitPush result: %+v", res)
		}
	})

	t.Run("require-ahead-of fails closed with zero commits ahead", func(t *testing.T) {
		mustGit(t, workDir, "checkout", "hatchery/sac-536-test")
		_, err := r.CommitPush(CommitPushOptions{
			Branch:             "hatchery/sac-536-test",
			Message:            "fix(SAC-536): empty",
			RequireAheadOf:     "origin/main",
			ZeroCommitsMessage: "bug-flow fix-bug produced zero commits ahead of origin/main",
			ForceWithLease:     true,
			SetUpstream:        true,
		})
		if err == nil || !strings.Contains(err.Error(), "produced zero commits ahead of origin/main") {
			t.Fatalf("expected zero-commits error, got %v", err)
		}
	})

	t.Run("no-push commits locally and force-with-lease pushes cleanly", func(t *testing.T) {
		writeTestFile(t, workDir, "fix.go", "package fix\n")
		res, err := r.CommitPush(CommitPushOptions{
			Branch:  "hatchery/sac-536-test",
			Message: "fix(SAC-536): local commit",
			NoPush:  true,
		})
		if err != nil {
			t.Fatalf("NoPush CommitPush failed: %v", err)
		}
		if !res.Committed || res.Pushed || res.HeadSHA == seedSHA {
			t.Fatalf("unexpected NoPush result: %+v", res)
		}

		pushRes, err := r.CommitPush(CommitPushOptions{
			Branch:         "hatchery/sac-536-test",
			NoStage:        true,
			ForceWithLease: true,
			SetUpstream:    true,
		})
		if err != nil {
			t.Fatalf("ForceWithLease push failed: %v", err)
		}
		if !pushRes.Pushed || pushRes.HeadSHA != res.HeadSHA {
			t.Fatalf("unexpected pushRes: %+v", pushRes)
		}
	})

	t.Run("push failure propagates non-zero exit code via CLI", func(t *testing.T) {
		// Point origin at a nonexistent path so git push deterministically fails.
		mustGit(t, workDir, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "does-not-exist.git"))
		writeTestFile(t, workDir, "broken-push.txt", "data\n")
		var stdout, stderr bytes.Buffer
		code := RunCLIWithIO(workDir, CommitPushArgs(CommitPushOptions{
			Branch:  "hatchery/sac-536-test",
			Message: "feat: will fail to push",
		}), &stdout, &stderr)
		if code != 1 {
			t.Fatalf("expected exit code 1 on push failure, got %d (stdout=%s stderr=%s)", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "git push failed") {
			t.Fatalf("expected git push error in stderr, got:\n%s", stderr.String())
		}
	})
}

func TestSyncOpenSpecAndArchiveLifecycle(t *testing.T) {
	bareDir, _ := setupBareAndSeedRepo(t, map[string]string{
		"openspec/config.yaml":             "schema: spec-driven\nversion: v1\n",
		"openspec/specs/auth/spec.md":      "# Auth v1\n",
		"openspec/changes/sac-536/task.md": "- [ ] 1.1\n",
	})
	scratchDir := t.TempDir()
	workDir := t.TempDir()
	siblingDir := t.TempDir()
	t.Setenv(microvm.EnvScratchDir, scratchDir)

	r := Runner{Dir: workDir}
	if _, err := r.Clone(CloneOptions{
		URL:         bareDir,
		BaseBranch:  "main",
		Branch:      "hatchery/sac-536-proposal",
		AuthorName:  "Bot",
		AuthorEmail: "bot@local",
	}); err != nil {
		t.Fatalf("Clone: %v", err)
	}

	// Simulate local edits in active change + stale sibling change & stale config.
	writeTestFile(t, workDir, "openspec/config.yaml", "schema: spec-driven\nversion: stale-local\n")
	writeTestFile(t, workDir, "openspec/changes/sac-536/.openspec.yaml", "schema: spec-driven\n")
	writeTestFile(t, workDir, "openspec/changes/sac-536/design.md", "# Design\n")
	writeTestFile(t, workDir, "openspec/changes/sac-999/proposal.md", "stale sibling\n")

	// Sibling advances origin/main with new config.yaml and new spec.
	if _, err := (Runner{Dir: siblingDir}).Clone(CloneOptions{
		URL:         bareDir,
		BaseBranch:  "main",
		AuthorName:  "Sibling",
		AuthorEmail: "sibling@local",
	}); err != nil {
		t.Fatalf("sibling clone: %v", err)
	}
	writeTestFile(t, siblingDir, "openspec/config.yaml", "schema: spec-driven\nversion: v2-main\n")
	writeTestFile(t, siblingDir, "openspec/specs/auth/spec.md", "# Auth v2\n")
	mustGit(t, siblingDir, "add", "-A")
	mustGit(t, siblingDir, "commit", "-m", "sibling update")
	mustGit(t, siblingDir, "push", "origin", "main")

	// SyncOpenSpec with CommitPush should preserve origin/main config.yaml & auth spec,
	// carry ONLY openspec/changes/sac-536/**, and push cleanly.
	var stdout, stderr bytes.Buffer
	code := RunCLIWithIO(workDir, SyncOpenSpecArgs(SyncOpenSpecOptions{
		BaseBranch: "main",
		Branch:     "hatchery/sac-536",
		ChangeID:   "sac-536",
		CommitPush: true,
		Message:    "chore(SAC-536): openspec",
	}), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("sync-openspec CLI failed (%d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "PUSHED=true") {
		t.Fatalf("expected PUSHED=true:\n%s", stdout.String())
	}
	cfgBytes, err := os.ReadFile(filepath.Join(workDir, "openspec/config.yaml"))
	if err != nil || string(cfgBytes) != "schema: spec-driven\nversion: v2-main\n" {
		t.Fatalf("config.yaml = %q (err=%v), want v2-main", string(cfgBytes), err)
	}
	if _, statErr := os.Stat(filepath.Join(workDir, "openspec/changes/sac-999")); !os.IsNotExist(statErr) {
		t.Fatalf("unrelated sibling change sac-999 should not have been carried over")
	}
	if _, statErr := os.Stat(filepath.Join(workDir, "openspec/changes/sac-536/.openspec.yaml")); statErr != nil {
		t.Fatalf("dotfile .openspec.yaml was not carried over: %v", statErr)
	}

	// ArchiveCheckout resets onto origin/main.
	stdout.Reset()
	stderr.Reset()
	if code := RunCLIWithIO(workDir, ArchiveCheckoutArgs(ArchiveCheckoutOptions{BaseBranch: "main"}), &stdout, &stderr); code != 0 {
		t.Fatalf("archive-checkout failed (%d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "HEAD_SHA=") {
		t.Fatalf("archive-checkout missing HEAD_SHA:\n%s", stdout.String())
	}

	// ArchivePush fails if openspec/changes/sac-536 still exists (with openspec absent from PATH).
	t.Setenv("PATH", filepath.Dir(mustLookGit(t)))
	if _, err := r.ArchivePush(ArchivePushOptions{
		BaseBranch: "main",
		ChangeID:   "sac-536",
		Message:    "chore(openspec): archive sac-536",
	}); err == nil || !strings.Contains(err.Error(), "still exists after archive") {
		t.Fatalf("expected active change dir error, got %v", err)
	}

	// Simulate archiver agent moving change to archive directory, then ArchivePush commits & pushes.
	if err := os.RemoveAll(filepath.Join(workDir, "openspec/changes/sac-536")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, workDir, "openspec/changes/archive/2026-12-16-sac-536/proposal.md", "# Archived\n")

	stdout.Reset()
	stderr.Reset()
	code = RunCLIWithIO(workDir, ArchivePushArgs(ArchivePushOptions{
		BaseBranch: "main",
		ChangeID:   "sac-536",
		Message:    "chore(openspec): archive sac-536 (SAC-536)",
	}), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("archive-push CLI failed (%d): %s", code, stderr.String())
	}
	outStr := stdout.String()
	for _, want := range []string{
		"ARCHIVE_PUSHED=true",
		"HEAD_SHA=",
		"ARCHIVED_DIR=openspec/changes/archive/2026-12-16-sac-536",
	} {
		if !strings.Contains(outStr, want) {
			t.Fatalf("archive-push output missing %q:\n%s", want, outStr)
		}
	}

	// Second ArchivePush with nothing new emits ARCHIVE_PUSHED=false.
	stdout.Reset()
	stderr.Reset()
	code = RunCLIWithIO(workDir, ArchivePushArgs(ArchivePushOptions{
		BaseBranch: "main",
		ChangeID:   "sac-536",
		Message:    "chore(openspec): archive sac-536 (SAC-536)",
	}), &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "ARCHIVE_PUSHED=false") {
		t.Fatalf("second archive-push expected ARCHIVE_PUSHED=false (code=%d):\n%s\n%s", code, stdout.String(), stderr.String())
	}
}

func TestMergeBaseAndPushMergedConflictAndAllowedPaths(t *testing.T) {
	bareDir, _ := setupBareAndSeedRepo(t, map[string]string{
		"pkg/routes.go": "package pkg\n\nfunc Routes() []string { return []string{\"health\"} }\n",
	})
	scratchDir := t.TempDir()
	sliceADir := t.TempDir()
	sliceBDir := t.TempDir()
	t.Setenv(microvm.EnvScratchDir, scratchDir)

	if _, err := (Runner{Dir: sliceBDir}).Clone(CloneOptions{
		URL:         bareDir,
		BaseBranch:  "main",
		Branch:      "hatchery/sac-536-b",
		AuthorName:  "Bot",
		AuthorEmail: "bot@local",
	}); err != nil {
		t.Fatalf("clone B: %v", err)
	}
	writeTestFile(t, sliceBDir, "pkg/routes.go", "package pkg\n\nfunc Routes() []string { return []string{\"health\", \"metrics\"} }\n")
	if _, err := (Runner{Dir: sliceBDir}).CommitPush(CommitPushOptions{
		Branch:      "hatchery/sac-536-b",
		Message:     "feat: metrics",
		SetUpstream: true,
	}); err != nil {
		t.Fatalf("push B: %v", err)
	}

	// Sibling A lands conflicting change on main.
	if _, err := (Runner{Dir: sliceADir}).Clone(CloneOptions{
		URL:         bareDir,
		BaseBranch:  "main",
		AuthorName:  "Bot",
		AuthorEmail: "bot@local",
	}); err != nil {
		t.Fatalf("clone A: %v", err)
	}
	writeTestFile(t, sliceADir, "pkg/routes.go", "package pkg\n\nfunc Routes() []string { return []string{\"health\", \"epic\"} }\n")
	mustGit(t, sliceADir, "add", "-A")
	mustGit(t, sliceADir, "commit", "-m", "feat: epic")
	mustGit(t, sliceADir, "push", "origin", "main")

	// MergeBase detects conflict cleanly via CLI.
	var stdout, stderr bytes.Buffer
	code := RunCLIWithIO(sliceBDir, MergeBaseArgs(MergeBaseOptions{
		BaseBranch:  "main",
		Branch:      "hatchery/sac-536-b",
		AuthorName:  "Bot",
		AuthorEmail: "bot@local",
	}), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("merge-base failed (%d): %s", code, stderr.String())
	}
	for _, want := range []string{"MERGE_STATUS=conflict", ConflictFilesBeginMarker, "pkg/routes.go", ConflictFilesEndMarker} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("merge-base stdout missing %q:\n%s", want, stdout.String())
		}
	}

	// PushMerged fails closed while unmerged.
	if _, err := (Runner{Dir: sliceBDir}).PushMerged(PushMergedOptions{
		BaseBranch: "main",
		Branch:     "hatchery/sac-536-b",
		Message:    "chore: merge",
		GuardPaths: []string{"pkg/routes.go"},
	}); err == nil || !strings.Contains(err.Error(), "unresolved merge conflict paths remain") {
		t.Fatalf("expected unmerged paths error, got %v", err)
	}

	// Staging without removing conflict markers fails closed.
	mustGit(t, sliceBDir, "add", "pkg/routes.go")
	if _, err := (Runner{Dir: sliceBDir}).PushMerged(PushMergedOptions{
		BaseBranch: "main",
		Branch:     "hatchery/sac-536-b",
		Message:    "chore: merge",
		GuardPaths: []string{"pkg/routes.go"},
	}); err == nil || !strings.Contains(err.Error(), "unresolved git conflict markers remain") {
		t.Fatalf("expected conflict marker error, got %v", err)
	}

	// Resolve cleanly and stage; PushMerged fails if AllowedPaths forbids pkg/routes.go.
	writeTestFile(t, sliceBDir, "pkg/routes.go", "package pkg\n\nfunc Routes() []string { return []string{\"health\", \"epic\", \"metrics\"} }\n")
	mustGit(t, sliceBDir, "add", "pkg/routes.go")
	if _, err := (Runner{Dir: sliceBDir}).PushMerged(PushMergedOptions{
		BaseBranch:   "main",
		Branch:       "hatchery/sac-536-b",
		Message:      "chore: merge",
		GuardPaths:   []string{"pkg/routes.go"},
		AllowedPaths: []string{"openspec/changes/sac-536/proposal.md"},
	}); err == nil || !strings.Contains(err.Error(), "disallowed path modified") {
		t.Fatalf("expected disallowed path error, got %v", err)
	}

	// PushMerged without AllowedPaths restriction succeeds via CLI.
	stdout.Reset()
	stderr.Reset()
	code = RunCLIWithIO(sliceBDir, PushMergedArgs(PushMergedOptions{
		BaseBranch: "main",
		Branch:     "hatchery/sac-536-b",
		Message:    "chore: merge",
		GuardPaths: []string{"pkg/routes.go"},
	}), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("push-merged CLI failed (%d): %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "HEAD_SHA=") || !strings.Contains(stdout.String(), "PUSHED=true") {
		t.Fatalf("unexpected push-merged stdout:\n%s", stdout.String())
	}

	// Re-running MergeBase when already up to date reports clean with matching BEFORE_SHA and HEAD_SHA.
	stdout.Reset()
	stderr.Reset()
	code = RunCLIWithIO(sliceBDir, MergeBaseArgs(MergeBaseOptions{
		BaseBranch: "main",
		Branch:     "hatchery/sac-536-b",
	}), &stdout, &stderr)
	if code != 0 || !strings.Contains(stdout.String(), "MERGE_STATUS=clean") {
		t.Fatalf("expected clean merge-base (code=%d):\n%s\n%s", code, stdout.String(), stderr.String())
	}
}

func TestRunCLIUsageErrorsAndValidation(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := RunCLIWithIO("", nil, &stdout, &stderr); code != 2 {
		t.Fatalf("empty args exit code = %d, want 2", code)
	}
	if code := RunCLIWithIO("", []string{"bogus"}, &stdout, &stderr); code != 2 {
		t.Fatalf("unknown subcommand exit code = %d, want 2", code)
	}
	for _, bad := range []string{"", ".", "..", "archive", "../etc", "a/b", `a\b`} {
		if dir, ok := ValidateScopedOpenSpecChangeDir(bad); ok || dir != "" {
			t.Fatalf("ValidateScopedOpenSpecChangeDir(%q) = (%q, %v), want empty/false", bad, dir, ok)
		}
	}
}

func mustLookGit(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not found in PATH: %v", err)
	}
	return p
}
