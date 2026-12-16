package gitctrl

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"hatchery/internal/microvm"
)

const (
	// EnvGitBin is exported into every Linux Firecracker and macOS sandbox step
	// pointing to the Hatchery binary that implements the `git` subcommand CLI.
	EnvGitBin = "HATCHERY_GIT_BIN"

	// EnvAgentTurn is set to "1" exclusively during agent turns (agy / opencode)
	// so the installed pre-commit hook mechanically rejects agent git commits
	// while Hatchery's own Go git controller commits without restriction.
	EnvAgentTurn = "HATCHERY_AGENT_TURN"

	// PreCommitHookScript is installed at $HATCHERY_SCRATCH_DIR/hooks/pre-commit
	// and configured via `git config core.hooksPath` during clone.
	PreCommitHookScript = "#!/bin/sh\n" +
		"if [ \"${HATCHERY_AGENT_TURN:-}\" = \"1\" ]; then\n" +
		"  echo \"error: Hatchery owns git commits. Leave your edits in the working tree; do not run git commit.\" >&2\n" +
		"  exit 1\n" +
		"fi\n"
)

// Runner executes git commands directly via exec.Command without a shell.
type Runner struct {
	Dir string
	Env []string
}

func (r Runner) workDir() string {
	return cmp.Or(strings.TrimSpace(r.Dir), ".")
}

func (r Runner) command(bin string, args ...string) *exec.Cmd {
	cmd := exec.Command(bin, args...) //nolint:gosec // gitctrl intentionally invokes git/openspec with explicit argv slices (no shell)
	cmd.Dir = r.workDir()
	if len(r.Env) > 0 {
		cmd.Env = r.Env
	}
	return cmd
}

func (r Runner) runGit(args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := r.command("git", args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return strings.TrimSpace(stdout.String()), formatCmdError("git", args, err, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stdout.String()), nil
}

func (r Runner) runGitExitCode(args ...string) (int, string, string, error) {
	var stdout, stderr bytes.Buffer
	cmd := r.command("git", args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return 0, strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()), nil
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode(), strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()), nil
	}
	return -1, strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()),
		formatCmdError("git", args, err, stdout.String(), stderr.String())
}

func formatCmdError(bin string, args []string, err error, stdout, stderr string) error {
	detail := strings.TrimSpace(stderr)
	if detail == "" {
		detail = strings.TrimSpace(stdout)
	}
	cmdLabel := bin
	if len(args) > 0 {
		cmdLabel = bin + " " + args[0]
	}
	if detail != "" {
		return fmt.Errorf("%s failed: %w: %s", cmdLabel, err, detail)
	}
	return fmt.Errorf("%s failed: %w", cmdLabel, err)
}

func (r Runner) headSHA() (string, error) {
	sha, err := r.runGit("rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if sha == "" {
		return "", errors.New("git rev-parse HEAD returned empty SHA")
	}
	return sha, nil
}

func (r Runner) isDirty() (bool, error) {
	status, err := r.runGit("status", "--porcelain")
	if err != nil {
		return false, err
	}
	return status != "", nil
}

func (r Runner) hasStagedChanges() (bool, error) {
	code, stdout, stderr, err := r.runGitExitCode("diff", "--cached", "--quiet")
	if err != nil {
		return false, err
	}
	switch code {
	case 0:
		return false, nil
	case 1:
		return true, nil
	default:
		return false, fmt.Errorf("git diff --cached --quiet exited with status %d: %s", code, cmp.Or(stderr, stdout))
	}
}

func (r Runner) revListCount(revRange string) (int, error) {
	raw, err := r.runGit("rev-list", "--count", revRange)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("parse git rev-list --count %s output %q: %w", revRange, raw, err)
	}
	return n, nil
}

func (r Runner) envLookup(key string) string {
	prefix := key + "="
	if len(r.Env) > 0 {
		for _, kv := range r.Env {
			if val, ok := strings.CutPrefix(kv, prefix); ok {
				return val
			}
		}
		return ""
	}
	return os.Getenv(key)
}

// InstallPreCommitHook writes the portable agent-turn pre-commit hook to
// <scratchDir>/hooks/pre-commit (mode 0755) and configures git core.hooksPath.
func (r Runner) InstallPreCommitHook(scratchDir string) (string, error) {
	dir := strings.TrimSpace(scratchDir)
	if dir == "" {
		dir = strings.TrimSpace(r.envLookup(microvm.EnvScratchDir))
	}
	if dir == "" {
		return "", fmt.Errorf("%s must be set to install git pre-commit hook", microvm.EnvScratchDir)
	}
	hooksDir := filepath.Join(dir, microvm.ScratchSubpathHooks)
	if err := os.MkdirAll(hooksDir, 0o755); err != nil { //nolint:gosec // hooks directory must be traversable by git subprocesses
		return "", fmt.Errorf("create git hooks dir %s: %w", hooksDir, err)
	}
	hookPath := filepath.Join(hooksDir, "pre-commit")
	if err := os.WriteFile(hookPath, []byte(PreCommitHookScript), 0o755); err != nil { //nolint:gosec // pre-commit hook must be executable (0755)
		return "", fmt.Errorf("write pre-commit hook %s: %w", hookPath, err)
	}
	if err := os.Chmod(hookPath, 0o755); err != nil { //nolint:gosec // ensure executable bit regardless of process umask
		return "", fmt.Errorf("chmod pre-commit hook %s: %w", hookPath, err)
	}
	if _, err := r.runGit("config", "core.hooksPath", hooksDir); err != nil {
		return "", fmt.Errorf("configure core.hooksPath: %w", err)
	}
	return hookPath, nil
}

// CloneOptions configures Runner.Clone.
type CloneOptions struct {
	URL         string
	BaseBranch  string
	Branch      string
	FetchOrigin bool
	FetchBranch string
	StartPoint  string
	AuthorName  string
	AuthorEmail string
	ScratchDir  string
}

// CloneResult captures the output of Runner.Clone.
type CloneResult struct {
	HeadSHA  string
	HookPath string
}

// Clone clones the repository into r.Dir, optionally creates/checks out a branch,
// configures git author identity, and installs the agent read-only pre-commit hook.
func (r Runner) Clone(opts CloneOptions) (CloneResult, error) {
	url := strings.TrimSpace(opts.URL)
	baseBranch := strings.TrimSpace(opts.BaseBranch)
	if url == "" {
		return CloneResult{}, errors.New("clone: url is required")
	}
	if baseBranch == "" {
		return CloneResult{}, errors.New("clone: base branch is required")
	}
	if _, err := r.runGit("clone", "--branch", baseBranch, url, "."); err != nil {
		return CloneResult{}, err
	}
	if err := r.checkoutClonedBranch(opts); err != nil {
		return CloneResult{}, err
	}
	if err := r.configureAuthor(opts.AuthorName, opts.AuthorEmail); err != nil {
		return CloneResult{}, err
	}
	hookPath, err := r.InstallPreCommitHook(opts.ScratchDir)
	if err != nil {
		return CloneResult{}, err
	}
	sha, err := r.headSHA()
	if err != nil {
		return CloneResult{}, err
	}
	return CloneResult{HeadSHA: sha, HookPath: hookPath}, nil
}

func (r Runner) checkoutClonedBranch(opts CloneOptions) error {
	if opts.FetchOrigin {
		if _, err := r.runGit("fetch", "origin"); err != nil {
			return err
		}
	}
	fetchBranch := strings.TrimSpace(opts.FetchBranch)
	if fetchBranch != "" {
		if _, err := r.runGit("fetch", "origin", fetchBranch); err != nil {
			return err
		}
	}
	branch := strings.TrimSpace(opts.Branch)
	if branch == "" {
		return nil
	}
	startPoint := strings.TrimSpace(opts.StartPoint)
	if startPoint == "" && fetchBranch != "" {
		startPoint = "origin/" + fetchBranch
	}
	checkoutArgs := []string{"checkout", "-B", branch}
	if startPoint != "" {
		checkoutArgs = append(checkoutArgs, startPoint)
	}
	_, err := r.runGit(checkoutArgs...)
	return err
}

func (r Runner) configureAuthor(authorName, authorEmail string) error {
	if name := strings.TrimSpace(authorName); name != "" {
		if _, err := r.runGit("config", "user.name", name); err != nil {
			return err
		}
	}
	if email := strings.TrimSpace(authorEmail); email != "" {
		if _, err := r.runGit("config", "user.email", email); err != nil {
			return err
		}
	}
	return nil
}

// CommitPushOptions configures Runner.CommitPush.
type CommitPushOptions struct {
	Branch               string
	CreateBranch         bool
	FetchBase            string
	StartPoint           string
	Message              string
	AllowedPaths         []string
	NoStage              bool
	AllowEmptyAnchorBase string
	RequireAheadOf       string
	ZeroCommitsMessage   string
	SetUpstream          bool
	ForceWithLease       bool
	NoPush               bool
	ReportChangedFiles   bool
}

// CommitPushResult captures the output of Runner.CommitPush.
type CommitPushResult struct {
	HeadSHA      string
	Pushed       bool
	Committed    bool
	ChangedFiles []string
}

// CommitPush checks out the target branch, stages and commits changes (either
// all changes or explicit AllowedPaths), enforces optional anchor/ahead checks,
// and pushes to origin with explicit Go error checking on every git command.
func (r Runner) CommitPush(opts CommitPushOptions) (CommitPushResult, error) {
	branch := strings.TrimSpace(opts.Branch)
	if branch == "" {
		return CommitPushResult{}, errors.New("commit-push: branch is required")
	}
	if err := r.checkoutForCommitPush(opts, branch); err != nil {
		return CommitPushResult{}, err
	}
	prevSHA, err := r.headSHA()
	if err != nil {
		return CommitPushResult{}, err
	}
	committed, err := r.stageAndCommit(opts)
	if err != nil {
		return CommitPushResult{}, err
	}
	if err := r.ensureAnchorAndAhead(opts, &committed); err != nil {
		return CommitPushResult{}, err
	}
	pushed, err := r.pushBranch(opts, branch)
	if err != nil {
		return CommitPushResult{}, err
	}
	newSHA, err := r.headSHA()
	if err != nil {
		return CommitPushResult{}, err
	}
	var changedFiles []string
	if opts.ReportChangedFiles && prevSHA != newSHA {
		changedFiles, err = r.diffNameOnly(prevSHA, newSHA)
		if err != nil {
			return CommitPushResult{}, err
		}
	}
	return CommitPushResult{
		HeadSHA:      newSHA,
		Pushed:       pushed,
		Committed:    committed,
		ChangedFiles: changedFiles,
	}, nil
}

func (r Runner) checkoutForCommitPush(opts CommitPushOptions, branch string) error {
	if fetchBase := strings.TrimSpace(opts.FetchBase); fetchBase != "" {
		if _, err := r.runGit("fetch", "origin", fetchBase); err != nil {
			return err
		}
	}
	args := []string{"checkout"}
	if opts.CreateBranch {
		args = append(args, "-B", branch)
		if sp := strings.TrimSpace(opts.StartPoint); sp != "" {
			args = append(args, sp)
		}
	} else {
		args = append(args, branch)
	}
	_, err := r.runGit(args...)
	return err
}

func (r Runner) stageAndCommit(opts CommitPushOptions) (bool, error) {
	if opts.NoStage {
		return false, nil
	}
	if len(opts.AllowedPaths) > 0 {
		if err := r.stageAllowedPaths(opts.AllowedPaths); err != nil {
			return false, err
		}
		return r.commitIfStaged(opts.Message)
	}
	dirty, err := r.isDirty()
	if err != nil {
		return false, err
	}
	if !dirty {
		return false, nil
	}
	if _, err := r.runGit("add", "-A"); err != nil {
		return false, err
	}
	return r.commitIfStaged(opts.Message)
}

func (r Runner) stageAllowedPaths(paths []string) error {
	for _, raw := range paths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		full := filepath.Join(r.workDir(), filepath.FromSlash(p))
		if _, err := os.Stat(full); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("stat allowed path %s: %w", p, err)
		}
		if _, err := r.runGit("add", "--", p); err != nil {
			return err
		}
	}
	return nil
}

func (r Runner) commitIfStaged(msg string) (bool, error) {
	hasStaged, err := r.hasStagedChanges()
	if err != nil {
		return false, err
	}
	if !hasStaged {
		return false, nil
	}
	trimmedMsg := strings.TrimSpace(msg)
	if trimmedMsg == "" {
		return false, errors.New("commit-push: commit message is required when changes are staged")
	}
	if _, err := r.runGit("commit", "-m", trimmedMsg); err != nil {
		return false, err
	}
	return true, nil
}

func (r Runner) ensureAnchorAndAhead(opts CommitPushOptions, committed *bool) error {
	if err := r.ensureEmptyAnchor(opts.AllowEmptyAnchorBase, opts.Message, committed); err != nil {
		return err
	}
	return r.verifyCommitsAhead(opts.RequireAheadOf, opts.ZeroCommitsMessage)
}

func (r Runner) ensureEmptyAnchor(anchorBase, msg string, committed *bool) error {
	base := strings.TrimSpace(anchorBase)
	if base == "" {
		return nil
	}
	count, err := r.revListCount("origin/" + base + "..HEAD")
	if err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	trimmedMsg := strings.TrimSpace(msg)
	if trimmedMsg == "" {
		return errors.New("commit-push: commit message is required for empty anchor commit")
	}
	if _, err := r.runGit("commit", "--allow-empty", "-m", trimmedMsg); err != nil {
		return err
	}
	*committed = true
	return nil
}

func (r Runner) verifyCommitsAhead(reqAhead, zeroMsg string) error {
	ref := strings.TrimSpace(reqAhead)
	if ref == "" {
		return nil
	}
	count, err := r.revListCount(ref + "..HEAD")
	if err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	msg := strings.TrimSpace(zeroMsg)
	if msg == "" {
		msg = fmt.Sprintf("produced zero commits ahead of %s", ref)
	}
	return errors.New(msg)
}

func (r Runner) pushBranch(opts CommitPushOptions, branch string) (bool, error) {
	if opts.NoPush {
		return false, nil
	}
	if opts.ForceWithLease {
		if err := r.fetchRemoteBranchIfExists(branch); err != nil {
			return false, err
		}
	}
	args := []string{"push"}
	if opts.ForceWithLease {
		args = append(args, "--force-with-lease")
	}
	if opts.SetUpstream {
		args = append(args, "-u")
	}
	args = append(args, "origin", branch)
	if _, err := r.runGit(args...); err != nil {
		return false, err
	}
	return true, nil
}

func (r Runner) fetchRemoteBranchIfExists(branch string) error {
	out, err := r.runGit("ls-remote", "--heads", "origin", branch)
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) == "" {
		return nil
	}
	_, err = r.runGit("fetch", "origin", branch)
	return err
}

func (r Runner) diffNameOnly(fromRef, toRef string) ([]string, error) {
	out, err := r.runGit("diff", "--name-only", fromRef, toRef)
	if err != nil {
		return nil, err
	}
	var files []string
	for line := range strings.SplitSeq(out, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			files = append(files, trimmed)
		}
	}
	return files, nil
}

func writeMarker(w io.Writer, key, val string) {
	_, _ = fmt.Fprintf(w, "%s=%s\n", key, val)
}
