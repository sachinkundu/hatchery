package workflowrt

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"hatchery/internal/gitctrl"
	"hatchery/internal/microvm"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "git" {
		os.Exit(gitctrl.RunCLI(os.Args[2:]))
	}
	if exe, err := os.Executable(); err == nil {
		_ = os.Setenv(EnvGitBin, exe)
	}
	os.Exit(m.Run())
}

func TestBaseFlowGitCommandBuildersAndAgentTurnEnv(t *testing.T) {
	bf := NewBaseFlow(Runtime{})

	cloneCmd := bf.GitCloneCommand(gitctrl.CloneOptions{
		URL:         "https://git.local/o'hare/repo.git",
		BaseBranch:  "main",
		Branch:      "hatchery/sac-536",
		AuthorName:  "O'Hare",
		AuthorEmail: "bot@local",
	}, "make deps")
	for _, want := range []string{
		`"${HATCHERY_GIT_BIN:?HATCHERY_GIT_BIN must be set}" git 'clone'`,
		`'--url' 'https://git.local/o'\''hare/repo.git'`,
		`'--base' 'main'`,
		`'--branch' 'hatchery/sac-536'`,
		`'--author-name' 'O'\''Hare'`,
		"make deps",
	} {
		if !strings.Contains(cloneCmd, want) {
			t.Fatalf("GitCloneCommand missing %q:\n%s", want, cloneCmd)
		}
	}

	pushCmd := bf.GitCommitPushCommand(gitctrl.CommitPushOptions{
		Branch:             "hatchery/sac-536",
		Message:            "feat(SAC-536): typed git",
		ReportChangedFiles: true,
	})
	if !strings.Contains(pushCmd, `"${HATCHERY_GIT_BIN:?HATCHERY_GIT_BIN must be set}" git 'commit-push'`) ||
		!strings.Contains(pushCmd, "'--report-changed-files'") {
		t.Fatalf("unexpected GitCommitPushCommand:\n%s", pushCmd)
	}

	archiveCheckout := bf.GitArchiveCheckoutCommand("main")
	if !strings.Contains(archiveCheckout, "git 'archive-checkout' '--base' 'main'") {
		t.Fatalf("unexpected GitArchiveCheckoutCommand:\n%s", archiveCheckout)
	}

	archivePush := bf.GitArchivePushCommand("main", "SAC-536", "sac-536")
	if !strings.Contains(archivePush, "git 'archive-push'") || !strings.Contains(archivePush, "'--change-id' 'sac-536'") {
		t.Fatalf("unexpected GitArchivePushCommand:\n%s", archivePush)
	}

	mergeBase := bf.GitMergeBaseCommand(gitctrl.MergeBaseOptions{BaseBranch: "main", Branch: "hatchery/sac-536"})
	if !strings.Contains(mergeBase, "git 'merge-base'") {
		t.Fatalf("unexpected GitMergeBaseCommand:\n%s", mergeBase)
	}

	pushMerged := bf.GitPushMergedCommand(gitctrl.PushMergedOptions{
		BaseBranch:   "main",
		Branch:       "hatchery/sac-536",
		Message:      "chore: merge",
		AllowedPaths: []string{"openspec/changes/sac-536/proposal.md"},
	})
	if !strings.Contains(pushMerged, "git 'push-merged'") || !strings.Contains(pushMerged, "'--allowed-path' 'openspec/changes/sac-536/proposal.md'") {
		t.Fatalf("unexpected GitPushMergedCommand:\n%s", pushMerged)
	}

	// Agent commands MUST set HATCHERY_AGENT_TURN=1; controller git commands MUST NOT.
	agyCmd := buildAgyCommand("implement", AgyModeAuto, "")
	ocCmd := BuildOpenCodeCommand("review", AgyModePlan, "")
	if !strings.Contains(agyCmd, EnvAgentTurn+`=1 agy "$@"`) {
		t.Fatalf("buildAgyCommand missing %s=1:\n%s", EnvAgentTurn, agyCmd)
	}
	if !strings.Contains(ocCmd, EnvAgentTurn+`=1 opencode "$@"`) {
		t.Fatalf("BuildOpenCodeCommand missing %s=1:\n%s", EnvAgentTurn, ocCmd)
	}
	for name, cmd := range map[string]string{
		"clone":            cloneCmd,
		"commit-push":      pushCmd,
		"archive-checkout": archiveCheckout,
		"archive-push":     archivePush,
		"merge-base":       mergeBase,
		"push-merged":      pushMerged,
	} {
		if strings.Contains(cmd, EnvAgentTurn) {
			t.Fatalf("%s controller command must not set %s:\n%s", name, EnvAgentTurn, cmd)
		}
		if strings.Contains(cmd, "git add") || strings.Contains(cmd, "git commit") {
			t.Fatalf("%s controller command must not contain inline bash git add/commit:\n%s", name, cmd)
		}
	}

	// Verify RunGitStep fails closed when Sandbox is nil or Command is empty.
	if _, err := bf.RunGitStep(nil, "push-pr", 1, microvm.Request{Command: pushCmd}); err == nil {
		t.Fatal("expected error when Sandbox is nil")
	}
}

func TestBaseFlowGitCommandEndToEndViaHATCHERY_GIT_BIN(t *testing.T) {
	tmp := t.TempDir()
	bareDir := filepath.Join(tmp, "remote.git")
	seedDir := filepath.Join(tmp, "seed")
	workDir := filepath.Join(tmp, "work")
	scratchDir := filepath.Join(tmp, "scratch")
	for _, d := range []string{bareDir, seedDir, workDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(EnvScratchDir, scratchDir)

	runTestShell(t, bareDir, "git init --bare --initial-branch=main")
	runTestShell(t, seedDir, "git init --initial-branch=main && git remote add origin "+ShellQuote(bareDir))
	writeRepoFile(t, seedDir, "README.md", "# Seed\n")
	runTestShell(t, seedDir, "git add -A && git commit -m 'init' && git push -u origin main")

	// Clone via BuildCloneCommand -> installs pre-commit hook.
	cloneOut := runTestShell(t, workDir, BuildCloneCommand(bareDir, "main", "hatchery/sac-536", "Hatchery", "bot@local"))
	if ParseHeadSHA(cloneOut) == "" {
		t.Fatalf("BuildCloneCommand missing HEAD_SHA:\n%s", cloneOut)
	}

	// Agent commit attempt with HATCHERY_AGENT_TURN=1 is rejected by installed pre-commit hook.
	writeRepoFile(t, workDir, "feature.go", "package feature\n")
	agentCommit := exec.Command("sh", "-c", "git add -A && HATCHERY_AGENT_TURN=1 git commit -m 'rogue'")
	agentCommit.Dir = workDir
	if out, err := agentCommit.CombinedOutput(); err == nil || !strings.Contains(string(out), "Hatchery owns git commits") {
		t.Fatalf("expected pre-commit hook to reject agent commit, err=%v out=%s", err, string(out))
	}

	// Controller BuildPushPRCommand commits and pushes cleanly without HATCHERY_AGENT_TURN.
	pushOut := runTestShell(t, workDir, BuildPushPRCommand("hatchery/sac-536", "SAC-536", "Typed git controller"))
	if !ParsePushed(pushOut) || ParseHeadSHA(pushOut) == "" {
		t.Fatalf("BuildPushPRCommand unexpected output:\n%s", pushOut)
	}
	if got := ParseChangedFiles(pushOut); len(got) != 1 || got[0] != "feature.go" {
		t.Fatalf("ParseChangedFiles = %v, want [feature.go]", got)
	}

	// Verify HATCHERY_GIT_BIN unset fails closed cleanly.
	unsetCmd := exec.Command("sh", "-c", BuildPushPRCommand("hatchery/sac-536", "SAC-536", "Unset"))
	unsetCmd.Dir = workDir
	unsetCmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	if out, err := unsetCmd.CombinedOutput(); err == nil || !strings.Contains(string(out), EnvGitBin) {
		t.Fatalf("expected fail-closed error when %s unset, err=%v out=%s", EnvGitBin, err, string(out))
	}
}
