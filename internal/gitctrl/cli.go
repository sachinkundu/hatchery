package gitctrl

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(val string) error {
	*s = append(*s, val)
	return nil
}

// RunCLI executes a gitctrl CLI subcommand against os.Stdout and os.Stderr,
// returning a POSIX process exit code (0 on success, 1 on failure, 2 on usage error).
func RunCLI(args []string) int {
	return RunCLIWithIO("", args, os.Stdout, os.Stderr)
}

// RunCLIWithIO executes a gitctrl CLI subcommand in dir (defaulting to current
// working directory when empty) and writes output/errors to stdout/stderr.
func RunCLIWithIO(dir string, args []string, stdout, stderr io.Writer) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: git <clone|commit-push|sync-openspec|archive-checkout|archive-push|merge-base|push-merged> [flags]")
		return 2
	}
	r := Runner{Dir: dir}
	sub := strings.TrimSpace(args[0])
	subArgs := args[1:]

	var err error
	switch sub {
	case "clone":
		err = runCloneCLI(r, subArgs, stdout, stderr)
	case "commit-push":
		err = runCommitPushCLI(r, subArgs, stdout, stderr)
	case "sync-openspec":
		err = runSyncOpenSpecCLI(r, subArgs, stdout, stderr)
	case "archive-checkout":
		err = runArchiveCheckoutCLI(r, subArgs, stdout, stderr)
	case "archive-push":
		err = runArchivePushCLI(r, subArgs, stdout, stderr)
	case "merge-base":
		err = runMergeBaseCLI(r, subArgs, stdout, stderr)
	case "push-merged":
		err = runPushMergedCLI(r, subArgs, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "gitctrl: unknown subcommand %q\n", sub)
		return 2
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 2
		}
		_, _ = fmt.Fprintf(stderr, "gitctrl %s: %v\n", sub, err)
		return 1
	}
	return 0
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// CloneArgs formats CloneOptions as CLI arguments starting with "clone".
func CloneArgs(opts CloneOptions) []string {
	args := []string{"clone", "--url", opts.URL, "--base", opts.BaseBranch}
	if strings.TrimSpace(opts.Branch) != "" {
		args = append(args, "--branch", opts.Branch)
	}
	if opts.FetchOrigin {
		args = append(args, "--fetch-origin")
	}
	if strings.TrimSpace(opts.FetchBranch) != "" {
		args = append(args, "--fetch-branch", opts.FetchBranch)
	}
	if strings.TrimSpace(opts.StartPoint) != "" {
		args = append(args, "--start-point", opts.StartPoint)
	}
	if strings.TrimSpace(opts.AuthorName) != "" {
		args = append(args, "--author-name", strings.TrimSpace(opts.AuthorName))
	}
	if strings.TrimSpace(opts.AuthorEmail) != "" {
		args = append(args, "--author-email", strings.TrimSpace(opts.AuthorEmail))
	}
	if strings.TrimSpace(opts.ScratchDir) != "" {
		args = append(args, "--scratch-dir", opts.ScratchDir)
	}
	return args
}

func runCloneCLI(r Runner, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("clone", stderr)
	var opts CloneOptions
	fs.StringVar(&opts.URL, "url", "", "git clone URL")
	fs.StringVar(&opts.BaseBranch, "base", "", "base branch to clone")
	fs.StringVar(&opts.Branch, "branch", "", "optional branch to create/checkout")
	fs.BoolVar(&opts.FetchOrigin, "fetch-origin", false, "run git fetch origin after clone")
	fs.StringVar(&opts.FetchBranch, "fetch-branch", "", "optional remote branch to fetch from origin")
	fs.StringVar(&opts.StartPoint, "start-point", "", "optional start point for branch checkout")
	fs.StringVar(&opts.AuthorName, "author-name", "", "git user.name")
	fs.StringVar(&opts.AuthorEmail, "author-email", "", "git user.email")
	fs.StringVar(&opts.ScratchDir, "scratch-dir", "", "override HATCHERY_SCRATCH_DIR for hooks")
	if err := fs.Parse(args); err != nil {
		return err
	}
	res, err := r.Clone(opts)
	if err != nil {
		return err
	}
	writeMarker(stdout, "HEAD_SHA", res.HeadSHA)
	return nil
}

// CommitPushArgs formats CommitPushOptions as CLI arguments starting with "commit-push".
func CommitPushArgs(opts CommitPushOptions) []string {
	args := []string{"commit-push", "--branch", opts.Branch}
	if opts.CreateBranch {
		args = append(args, "--create-branch")
	}
	if strings.TrimSpace(opts.FetchBase) != "" {
		args = append(args, "--fetch-base", opts.FetchBase)
	}
	if strings.TrimSpace(opts.StartPoint) != "" {
		args = append(args, "--start-point", opts.StartPoint)
	}
	if strings.TrimSpace(opts.Message) != "" {
		args = append(args, "--message", opts.Message)
	}
	for _, p := range opts.AllowedPaths {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			args = append(args, "--path", trimmed)
		}
	}
	if opts.NoStage {
		args = append(args, "--no-stage")
	}
	if strings.TrimSpace(opts.AllowEmptyAnchorBase) != "" {
		args = append(args, "--allow-empty-anchor-base", opts.AllowEmptyAnchorBase)
	}
	if strings.TrimSpace(opts.RequireAheadOf) != "" {
		args = append(args, "--require-ahead-of", opts.RequireAheadOf)
	}
	if strings.TrimSpace(opts.ZeroCommitsMessage) != "" {
		args = append(args, "--zero-commits-message", opts.ZeroCommitsMessage)
	}
	if opts.SetUpstream {
		args = append(args, "--set-upstream")
	}
	if opts.ForceWithLease {
		args = append(args, "--force-with-lease")
	}
	if opts.NoPush {
		args = append(args, "--no-push")
	}
	if opts.ReportChangedFiles {
		args = append(args, "--report-changed-files")
	}
	return args
}

func runCommitPushCLI(r Runner, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("commit-push", stderr)
	var opts CommitPushOptions
	var paths stringSliceFlag
	fs.StringVar(&opts.Branch, "branch", "", "branch to checkout and push")
	fs.BoolVar(&opts.CreateBranch, "create-branch", false, "create/reset branch via checkout -B")
	fs.StringVar(&opts.FetchBase, "fetch-base", "", "fetch origin <base> before checkout")
	fs.StringVar(&opts.StartPoint, "start-point", "", "start point for checkout -B")
	fs.StringVar(&opts.Message, "message", "", "commit message")
	fs.Var(&paths, "path", "repeatable allowed path to stage (defaults to git add -A)")
	fs.BoolVar(&opts.NoStage, "no-stage", false, "skip staging and committing")
	fs.StringVar(&opts.AllowEmptyAnchorBase, "allow-empty-anchor-base", "", "create empty anchor commit if 0 commits ahead of origin/<base>")
	fs.StringVar(&opts.RequireAheadOf, "require-ahead-of", "", "fail if 0 commits ahead of ref")
	fs.StringVar(&opts.ZeroCommitsMessage, "zero-commits-message", "", "error message when require-ahead-of fails")
	fs.BoolVar(&opts.SetUpstream, "set-upstream", false, "pass -u to git push")
	fs.BoolVar(&opts.ForceWithLease, "force-with-lease", false, "pass --force-with-lease to git push")
	fs.BoolVar(&opts.NoPush, "no-push", false, "commit locally without pushing")
	fs.BoolVar(&opts.ReportChangedFiles, "report-changed-files", false, "emit CHANGED_FILES marker when HEAD advances")
	if err := fs.Parse(args); err != nil {
		return err
	}
	opts.AllowedPaths = []string(paths)
	res, err := r.CommitPush(opts)
	if err != nil {
		return err
	}
	writeMarker(stdout, "HEAD_SHA", res.HeadSHA)
	writeMarker(stdout, "PUSHED", strconv.FormatBool(res.Pushed))
	if len(res.ChangedFiles) > 0 {
		writeMarker(stdout, "CHANGED_FILES", strings.Join(res.ChangedFiles, ","))
	}
	return nil
}

// SyncOpenSpecArgs formats SyncOpenSpecOptions as CLI arguments starting with "sync-openspec".
func SyncOpenSpecArgs(opts SyncOpenSpecOptions) []string {
	args := []string{"sync-openspec", "--base", opts.BaseBranch, "--branch", opts.Branch}
	if strings.TrimSpace(opts.ChangeID) != "" {
		args = append(args, "--change-id", opts.ChangeID)
	}
	if opts.CommitPush {
		args = append(args, "--commit-push")
	}
	if strings.TrimSpace(opts.Message) != "" {
		args = append(args, "--message", opts.Message)
	}
	return args
}

func runSyncOpenSpecCLI(r Runner, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("sync-openspec", stderr)
	var opts SyncOpenSpecOptions
	fs.StringVar(&opts.BaseBranch, "base", "", "base branch to sync from")
	fs.StringVar(&opts.Branch, "branch", "", "target branch to checkout")
	fs.StringVar(&opts.ChangeID, "change-id", "", "OpenSpec change ID to carry over")
	fs.BoolVar(&opts.CommitPush, "commit-push", false, "stage scoped OpenSpec files, commit, and push")
	fs.StringVar(&opts.Message, "message", "", "commit message when --commit-push is set")
	if err := fs.Parse(args); err != nil {
		return err
	}
	res, err := r.SyncOpenSpec(opts)
	if err != nil {
		return err
	}
	writeMarker(stdout, "HEAD_SHA", res.HeadSHA)
	if opts.CommitPush {
		writeMarker(stdout, "PUSHED", strconv.FormatBool(res.Pushed))
	}
	return nil
}

// ArchiveCheckoutArgs formats ArchiveCheckoutOptions as CLI arguments starting with "archive-checkout".
func ArchiveCheckoutArgs(opts ArchiveCheckoutOptions) []string {
	return []string{"archive-checkout", "--base", opts.BaseBranch}
}

func runArchiveCheckoutCLI(r Runner, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("archive-checkout", stderr)
	var opts ArchiveCheckoutOptions
	fs.StringVar(&opts.BaseBranch, "base", "", "base branch to checkout for archiving")
	if err := fs.Parse(args); err != nil {
		return err
	}
	res, err := r.ArchiveCheckout(opts)
	if err != nil {
		return err
	}
	writeMarker(stdout, "HEAD_SHA", res.HeadSHA)
	return nil
}

// ArchivePushArgs formats ArchivePushOptions as CLI arguments starting with "archive-push".
func ArchivePushArgs(opts ArchivePushOptions) []string {
	return []string{
		"archive-push",
		"--base", opts.BaseBranch,
		"--change-id", opts.ChangeID,
		"--message", opts.Message,
	}
}

func runArchivePushCLI(r Runner, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("archive-push", stderr)
	var opts ArchivePushOptions
	fs.StringVar(&opts.BaseBranch, "base", "", "base branch to commit and push archived OpenSpec changes to")
	fs.StringVar(&opts.ChangeID, "change-id", "", "OpenSpec change ID being archived")
	fs.StringVar(&opts.Message, "message", "", "commit message")
	if err := fs.Parse(args); err != nil {
		return err
	}
	res, err := r.ArchivePush(opts)
	if err != nil {
		return err
	}
	writeMarker(stdout, "ARCHIVE_PUSHED", strconv.FormatBool(res.ArchivePushed))
	writeMarker(stdout, "PUSHED", strconv.FormatBool(res.ArchivePushed))
	writeMarker(stdout, "HEAD_SHA", res.HeadSHA)
	if res.ArchivedDir != "" {
		writeMarker(stdout, "ARCHIVED_DIR", res.ArchivedDir)
	}
	return nil
}

// MergeBaseArgs formats MergeBaseOptions as CLI arguments starting with "merge-base".
func MergeBaseArgs(opts MergeBaseOptions) []string {
	args := []string{"merge-base", "--base", opts.BaseBranch, "--branch", opts.Branch}
	if strings.TrimSpace(opts.AuthorName) != "" {
		args = append(args, "--author-name", strings.TrimSpace(opts.AuthorName))
	}
	if strings.TrimSpace(opts.AuthorEmail) != "" {
		args = append(args, "--author-email", strings.TrimSpace(opts.AuthorEmail))
	}
	return args
}

func runMergeBaseCLI(r Runner, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("merge-base", stderr)
	var opts MergeBaseOptions
	fs.StringVar(&opts.BaseBranch, "base", "", "base branch to merge from")
	fs.StringVar(&opts.Branch, "branch", "", "PR branch to merge into")
	fs.StringVar(&opts.AuthorName, "author-name", "", "git user.name")
	fs.StringVar(&opts.AuthorEmail, "author-email", "", "git user.email")
	if err := fs.Parse(args); err != nil {
		return err
	}
	res, err := r.MergeBase(opts)
	if err != nil {
		return err
	}
	writeMarker(stdout, "MERGE_STATUS", res.Status)
	if res.Status == MergeStatusConflict {
		_, _ = fmt.Fprintln(stdout, ConflictFilesBeginMarker)
		for _, f := range res.ConflictFiles {
			_, _ = fmt.Fprintln(stdout, f)
		}
		_, _ = fmt.Fprintln(stdout, ConflictFilesEndMarker)
		return nil
	}
	writeMarker(stdout, "BEFORE_SHA", res.BeforeSHA)
	writeMarker(stdout, "HEAD_SHA", res.HeadSHA)
	return nil
}

// PushMergedArgs formats PushMergedOptions as CLI arguments starting with "push-merged".
func PushMergedArgs(opts PushMergedOptions) []string {
	args := []string{
		"push-merged",
		"--base", opts.BaseBranch,
		"--branch", opts.Branch,
		"--message", opts.Message,
	}
	for _, p := range opts.GuardPaths {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			args = append(args, "--guard-path", trimmed)
		}
	}
	for _, p := range opts.AllowedPaths {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			args = append(args, "--allowed-path", trimmed)
		}
	}
	return args
}

func runPushMergedCLI(r Runner, args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("push-merged", stderr)
	var opts PushMergedOptions
	var guardPaths, allowedPaths stringSliceFlag
	fs.StringVar(&opts.BaseBranch, "base", "", "base branch that must be merged into HEAD")
	fs.StringVar(&opts.Branch, "branch", "", "PR branch to push")
	fs.StringVar(&opts.Message, "message", "", "fallback commit message")
	fs.Var(&guardPaths, "guard-path", "repeatable path to check for leftover conflict markers")
	fs.Var(&allowedPaths, "allowed-path", "repeatable allowed path relative to origin/<base>")
	if err := fs.Parse(args); err != nil {
		return err
	}
	opts.GuardPaths = []string(guardPaths)
	opts.AllowedPaths = []string(allowedPaths)
	res, err := r.PushMerged(opts)
	if err != nil {
		return err
	}
	writeMarker(stdout, "HEAD_SHA", res.HeadSHA)
	writeMarker(stdout, "PUSHED", strconv.FormatBool(res.Pushed))
	return nil
}
