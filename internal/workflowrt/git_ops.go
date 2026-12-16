package workflowrt

import (
	"errors"
	"fmt"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/gitctrl"
	"hatchery/internal/microvm"
)

const (
	// EnvGitBin is the sandbox env var pointing to the binary implementing `git <subcommand>`.
	EnvGitBin = gitctrl.EnvGitBin

	// EnvAgentTurn is exported exclusively during agent turns so pre-commit blocks agent commits.
	EnvAgentTurn = gitctrl.EnvAgentTurn
)

// GitControllerLine formats a single POSIX-safe invocation of the Hatchery Go git
// controller CLI (`"${HATCHERY_GIT_BIN:?HATCHERY_GIT_BIN must be set}" git ...`).
func GitControllerLine(args ...string) string {
	parts := make([]string, 0, len(args)+2)
	parts = append(parts, fmt.Sprintf(`"${%s:?%s must be set}"`, EnvGitBin, EnvGitBin), "git")
	for _, arg := range args {
		parts = append(parts, ShellQuote(arg))
	}
	return strings.Join(parts, " ")
}

// GitControllerCommand wraps GitControllerLine with `set -eu` for standalone sandbox steps.
func GitControllerCommand(args ...string) string {
	return "set -eu\n" + GitControllerLine(args...)
}

// BuildGitCloneCommand builds a sandbox command that clones/checks out via gitctrl
// (installing the agent read-only pre-commit hook) and optionally runs setupCmd.
func BuildGitCloneCommand(opts gitctrl.CloneOptions, setupCmd string) string {
	lines := []string{
		"set -eu",
		GitControllerLine(gitctrl.CloneArgs(opts)...),
	}
	if trimmed := strings.TrimSpace(setupCmd); trimmed != "" {
		lines = append(lines, trimmed)
	}
	return strings.Join(lines, "\n")
}

// BuildGitCommitPushCommand builds a sandbox command invoking `gitctrl commit-push`.
func BuildGitCommitPushCommand(opts gitctrl.CommitPushOptions) string {
	return GitControllerCommand(gitctrl.CommitPushArgs(opts)...)
}

// BuildGitSyncOpenSpecCommand builds a sandbox command invoking `gitctrl sync-openspec`.
func BuildGitSyncOpenSpecCommand(opts gitctrl.SyncOpenSpecOptions) string {
	return GitControllerCommand(gitctrl.SyncOpenSpecArgs(opts)...)
}

// BuildGitArchiveCheckoutCommand builds a sandbox command invoking `gitctrl archive-checkout`.
func BuildGitArchiveCheckoutCommand(baseBranch string) string {
	return GitControllerCommand(gitctrl.ArchiveCheckoutArgs(gitctrl.ArchiveCheckoutOptions{
		BaseBranch: baseBranch,
	})...)
}

// BuildGitArchivePushCommand builds a sandbox command invoking `gitctrl archive-push`.
func BuildGitArchivePushCommand(baseBranch, issueID, changeID string) string {
	msg := fmt.Sprintf("chore(openspec): archive %s (%s)", changeID, issueID)
	return GitControllerCommand(gitctrl.ArchivePushArgs(gitctrl.ArchivePushOptions{
		BaseBranch: baseBranch,
		ChangeID:   changeID,
		Message:    msg,
	})...)
}

// BuildGitMergeBaseCommand builds a sandbox command invoking `gitctrl merge-base`.
func BuildGitMergeBaseCommand(opts gitctrl.MergeBaseOptions) string {
	return GitControllerCommand(gitctrl.MergeBaseArgs(opts)...)
}

// BuildGitPushMergedCommand builds a sandbox command invoking `gitctrl push-merged`.
func BuildGitPushMergedCommand(opts gitctrl.PushMergedOptions) string {
	return GitControllerCommand(gitctrl.PushMergedArgs(opts)...)
}

// ParsePushed parses the `PUSHED=true|false` marker emitted by gitctrl.
func ParsePushed(stdout string) bool {
	return ParseBoolMarker(stdout, "PUSHED=")
}

// GitCloneCommand builds a typed gitctrl clone command via BaseFlow.
func (b BaseFlow) GitCloneCommand(opts gitctrl.CloneOptions, setupCmd string) string {
	return BuildGitCloneCommand(opts, setupCmd)
}

// GitCommitPushCommand builds a typed gitctrl commit-push command via BaseFlow.
func (b BaseFlow) GitCommitPushCommand(opts gitctrl.CommitPushOptions) string {
	return BuildGitCommitPushCommand(opts)
}

// GitSyncOpenSpecCommand builds a typed gitctrl sync-openspec command via BaseFlow.
func (b BaseFlow) GitSyncOpenSpecCommand(opts gitctrl.SyncOpenSpecOptions) string {
	return BuildGitSyncOpenSpecCommand(opts)
}

// GitArchiveCheckoutCommand builds a typed gitctrl archive-checkout command via BaseFlow.
func (b BaseFlow) GitArchiveCheckoutCommand(baseBranch string) string {
	return BuildGitArchiveCheckoutCommand(baseBranch)
}

// GitArchivePushCommand builds a typed gitctrl archive-push command via BaseFlow.
func (b BaseFlow) GitArchivePushCommand(baseBranch, issueID, changeID string) string {
	return BuildGitArchivePushCommand(baseBranch, issueID, changeID)
}

// GitMergeBaseCommand builds a typed gitctrl merge-base command via BaseFlow.
func (b BaseFlow) GitMergeBaseCommand(opts gitctrl.MergeBaseOptions) string {
	return BuildGitMergeBaseCommand(opts)
}

// GitPushMergedCommand builds a typed gitctrl push-merged command via BaseFlow.
func (b BaseFlow) GitPushMergedCommand(opts gitctrl.PushMergedOptions) string {
	return BuildGitPushMergedCommand(opts)
}

// RunGitStep executes a git controller sandbox step through BaseFlow's Sandbox runner.
func (b BaseFlow) RunGitStep(ctx hatchet.Context, stage string, cycle int, req microvm.Request) (microvm.Result, error) {
	if b.Sandbox == nil {
		return microvm.Result{}, fmt.Errorf("%s: sandbox runner is not configured", stage)
	}
	if strings.TrimSpace(req.Command) == "" {
		return microvm.Result{}, errors.New("git step command is required")
	}
	return b.Sandbox.RunStep(ctx, stage, cycle, req)
}
