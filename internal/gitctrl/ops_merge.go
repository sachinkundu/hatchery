package gitctrl

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	MergeStatusClean         = "clean"
	MergeStatusConflict      = "conflict"
	ConflictFilesBeginMarker = "CONFLICT_FILES_BEGIN"
	ConflictFilesEndMarker   = "CONFLICT_FILES_END"
)

// MergeBaseOptions configures Runner.MergeBase.
type MergeBaseOptions struct {
	BaseBranch  string
	Branch      string
	AuthorName  string
	AuthorEmail string
}

// MergeBaseResult captures the output of Runner.MergeBase.
type MergeBaseResult struct {
	Status        string
	BeforeSHA     string
	HeadSHA       string
	ConflictFiles []string
}

// MergeBase fetches origin/<BaseBranch> and origin/<Branch>, resets <Branch> to
// origin/<Branch>, and attempts a non-interactive merge of origin/<BaseBranch>.
// If merge conflicts occur, it reports MergeStatusConflict and the unmerged paths
// without failing so the caller can invoke conflict resolution.
func (r Runner) MergeBase(opts MergeBaseOptions) (MergeBaseResult, error) {
	baseBranch := strings.TrimSpace(opts.BaseBranch)
	branch := strings.TrimSpace(opts.Branch)
	if baseBranch == "" {
		return MergeBaseResult{}, errors.New("merge-base: base branch is required")
	}
	if branch == "" {
		return MergeBaseResult{}, errors.New("merge-base: branch is required")
	}
	if err := r.ensureGitIdentity(opts.AuthorName, opts.AuthorEmail); err != nil {
		return MergeBaseResult{}, err
	}
	if r.hasMergeHead() {
		if _, err := r.runGit("merge", "--abort"); err != nil {
			return MergeBaseResult{}, err
		}
	}
	if _, err := r.runGit("fetch", "origin", baseBranch, branch); err != nil {
		return MergeBaseResult{}, err
	}
	if _, err := r.runGit("checkout", "-B", branch, "origin/"+branch); err != nil {
		return MergeBaseResult{}, err
	}
	beforeSHA, err := r.headSHA()
	if err != nil {
		return MergeBaseResult{}, err
	}

	code, stdout, stderr, err := r.runGitExitCode("merge", "--no-edit", "origin/"+baseBranch)
	if err != nil {
		return MergeBaseResult{}, err
	}
	if code == 0 {
		afterSHA, shaErr := r.headSHA()
		if shaErr != nil {
			return MergeBaseResult{}, shaErr
		}
		return MergeBaseResult{
			Status:    MergeStatusClean,
			BeforeSHA: beforeSHA,
			HeadSHA:   afterSHA,
		}, nil
	}

	unmerged, unmergedErr := r.unmergedPaths()
	if unmergedErr != nil {
		return MergeBaseResult{}, unmergedErr
	}
	if len(unmerged) > 0 {
		return MergeBaseResult{
			Status:        MergeStatusConflict,
			BeforeSHA:     beforeSHA,
			ConflictFiles: unmerged,
		}, nil
	}
	return MergeBaseResult{}, fmt.Errorf("git merge exited with status %d without unmerged conflict paths: %s", code, cmp.Or(stderr, stdout))
}

func (r Runner) ensureGitIdentity(authorName, authorEmail string) error {
	if err := r.ensureGitConfigKey("user.name", authorName, "Hatchery"); err != nil {
		return err
	}
	return r.ensureGitConfigKey("user.email", authorEmail, "hatchery@noreply.local")
}

func (r Runner) ensureGitConfigKey(key, explicit, fallback string) error {
	if val := strings.TrimSpace(explicit); val != "" {
		_, err := r.runGit("config", key, val)
		return err
	}
	code, existing, _, err := r.runGitExitCode("config", key)
	if err != nil {
		return err
	}
	if code == 0 && strings.TrimSpace(existing) != "" {
		return nil
	}
	_, err = r.runGit("config", key, fallback)
	return err
}

func (r Runner) hasMergeHead() bool {
	code, path, _, err := r.runGitExitCode("rev-parse", "--git-path", "MERGE_HEAD")
	if err != nil || code != 0 || strings.TrimSpace(path) == "" {
		_, statErr := os.Stat(filepath.Join(r.workDir(), ".git", "MERGE_HEAD"))
		return statErr == nil
	}
	target := strings.TrimSpace(path)
	if !filepath.IsAbs(target) {
		target = filepath.Join(r.workDir(), target)
	}
	_, statErr := os.Stat(target)
	return statErr == nil
}

func (r Runner) unmergedPaths() ([]string, error) {
	out, err := r.runGit("diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil, err
	}
	var paths []string
	for line := range strings.SplitSeq(out, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" && !slices.Contains(paths, trimmed) {
			paths = append(paths, trimmed)
		}
	}
	return paths, nil
}

// PushMergedOptions configures Runner.PushMerged.
type PushMergedOptions struct {
	BaseBranch   string
	Branch       string
	Message      string
	GuardPaths   []string
	AllowedPaths []string
}

// PushMergedResult captures the output of Runner.PushMerged.
type PushMergedResult struct {
	HeadSHA string
	Pushed  bool
}

// PushMerged verifies there are no unresolved merge paths or conflict markers,
// completes any pending merge commit (or dirty edits), verifies origin/<BaseBranch>
// is an ancestor of HEAD, enforces optional AllowedPaths relative to origin/<BaseBranch>,
// and pushes HEAD to refs/heads/<Branch>.
func (r Runner) PushMerged(opts PushMergedOptions) (PushMergedResult, error) {
	baseBranch := strings.TrimSpace(opts.BaseBranch)
	branch := strings.TrimSpace(opts.Branch)
	msg := strings.TrimSpace(opts.Message)
	if baseBranch == "" {
		return PushMergedResult{}, errors.New("push-merged: base branch is required")
	}
	if branch == "" {
		return PushMergedResult{}, errors.New("push-merged: branch is required")
	}

	if err := r.verifyNoUnresolvedConflicts(opts.GuardPaths); err != nil {
		return PushMergedResult{}, err
	}
	if err := r.ensureOnBranch(branch); err != nil {
		return PushMergedResult{}, err
	}
	if err := r.finalizeMergeCommit(msg); err != nil {
		return PushMergedResult{}, err
	}
	if err := r.verifyMergeAncestor(baseBranch); err != nil {
		return PushMergedResult{}, err
	}
	if err := r.verifyAllowedPaths(baseBranch, opts.AllowedPaths); err != nil {
		return PushMergedResult{}, err
	}
	if _, err := r.runGit("push", "origin", "HEAD:refs/heads/"+branch); err != nil {
		return PushMergedResult{}, err
	}
	sha, err := r.headSHA()
	if err != nil {
		return PushMergedResult{}, err
	}
	return PushMergedResult{HeadSHA: sha, Pushed: true}, nil
}

func (r Runner) verifyNoUnresolvedConflicts(guardPaths []string) error {
	unmerged, err := r.unmergedPaths()
	if err != nil {
		return err
	}
	if len(unmerged) > 0 {
		return fmt.Errorf("unresolved merge conflict paths remain:\n%s", strings.Join(unmerged, "\n"))
	}
	for _, raw := range guardPaths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		hasMarkers, checkErr := fileHasConflictMarkers(filepath.Join(r.workDir(), filepath.FromSlash(p)))
		if checkErr != nil {
			return checkErr
		}
		if hasMarkers {
			return fmt.Errorf("unresolved git conflict markers remain in %s", p)
		}
	}
	return nil
}

func fileHasConflictMarkers(path string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if info.IsDir() {
		return false, nil
	}
	f, err := os.Open(path) //nolint:gosec // scans guarded workspace files for leftover git conflict markers
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "<<<<<<< ") || strings.HasPrefix(line, ">>>>>>> ") {
			return true, nil
		}
	}
	return false, scanner.Err()
}

func (r Runner) ensureOnBranch(branch string) error {
	code, current, _, err := r.runGitExitCode("symbolic-ref", "--short", "HEAD")
	if err != nil {
		return err
	}
	if code == 0 && strings.TrimSpace(current) == branch {
		return nil
	}
	_, err = r.runGit("checkout", branch)
	return err
}

func (r Runner) finalizeMergeCommit(msg string) error {
	if r.hasMergeHead() {
		if _, err := r.runGit("add", "-A"); err != nil {
			return err
		}
		code, _, _, err := r.runGitExitCode("commit", "--no-edit")
		if err != nil {
			return err
		}
		if code == 0 {
			return nil
		}
		if msg == "" {
			return errors.New("push-merged: git commit --no-edit failed and no fallback commit message provided")
		}
		_, err = r.runGit("commit", "-m", msg)
		return err
	}
	dirty, err := r.isDirty()
	if err != nil {
		return err
	}
	if !dirty {
		return nil
	}
	if _, err := r.runGit("add", "-A"); err != nil {
		return err
	}
	_, err = r.commitIfStaged(msg)
	return err
}

func (r Runner) verifyMergeAncestor(baseBranch string) error {
	originBase := "origin/" + baseBranch
	code, _, _, err := r.runGitExitCode("merge-base", "--is-ancestor", originBase, "HEAD")
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("HEAD does not include %s as merge parent", originBase)
	}
	return nil
}

func (r Runner) verifyAllowedPaths(baseBranch string, allowedPaths []string) error {
	allowed := make(map[string]struct{}, len(allowedPaths))
	for _, raw := range allowedPaths {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			allowed[trimmed] = struct{}{}
		}
	}
	if len(allowed) == 0 {
		return nil
	}
	changed, err := r.diffNameOnly("origin/"+baseBranch, "HEAD")
	if err != nil {
		return err
	}
	for _, f := range changed {
		if _, ok := allowed[f]; !ok {
			return fmt.Errorf("disallowed path modified relative to origin/%s on artifact PR: %s", baseBranch, f)
		}
	}
	return nil
}
