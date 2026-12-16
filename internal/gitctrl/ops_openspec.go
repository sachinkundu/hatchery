package gitctrl

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// ValidateScopedOpenSpecChangeDir validates changeID and returns the relative
// path openspec/changes/<changeID> if safe.
func ValidateScopedOpenSpecChangeDir(changeID string) (string, bool) {
	id := strings.TrimSpace(changeID)
	if id == "" || id == "." || id == ".." || id == "archive" || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return "", false
	}
	return "openspec/changes/" + id, true
}

// SyncOpenSpecOptions configures Runner.SyncOpenSpec.
type SyncOpenSpecOptions struct {
	BaseBranch string
	Branch     string
	ChangeID   string
	CommitPush bool
	Message    string
}

// SyncOpenSpecResult captures the output of Runner.SyncOpenSpec.
type SyncOpenSpecResult struct {
	HeadSHA string
	Pushed  bool
}

// SyncOpenSpec fetches origin/<BaseBranch>, resets the workspace cleanly onto
// <Branch>, carries over ONLY openspec/changes/<ChangeID> (plus
// openspec/config.yaml strictly when absent on origin/<BaseBranch>), and
// optionally commits and pushes the scoped OpenSpec branch.
func (r Runner) SyncOpenSpec(opts SyncOpenSpecOptions) (SyncOpenSpecResult, error) {
	baseBranch := strings.TrimSpace(opts.BaseBranch)
	branch := strings.TrimSpace(opts.Branch)
	if baseBranch == "" {
		return SyncOpenSpecResult{}, errors.New("sync-openspec: base branch is required")
	}
	if branch == "" {
		return SyncOpenSpecResult{}, errors.New("sync-openspec: branch is required")
	}

	changeDir, hasChangeDir := ValidateScopedOpenSpecChangeDir(opts.ChangeID)
	carryRoot, err := os.MkdirTemp("", "hatchery-openspec-carry-*")
	if err != nil {
		return SyncOpenSpecResult{}, fmt.Errorf("create openspec carry temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(carryRoot) }()

	carriedChange, carriedConfig, err := r.stashOpenSpecCarry(carryRoot, changeDir, hasChangeDir)
	if err != nil {
		return SyncOpenSpecResult{}, err
	}

	if err := r.resetToOriginBranch(baseBranch, branch); err != nil {
		return SyncOpenSpecResult{}, err
	}

	if err := r.restoreOpenSpecCarry(carryRoot, changeDir, carriedChange, carriedConfig); err != nil {
		return SyncOpenSpecResult{}, err
	}

	pushed := false
	if opts.CommitPush {
		if err := r.commitAndPushOpenSpec(baseBranch, branch, changeDir, hasChangeDir, opts.Message); err != nil {
			return SyncOpenSpecResult{}, err
		}
		pushed = true
	}

	sha, err := r.headSHA()
	if err != nil {
		return SyncOpenSpecResult{}, err
	}
	return SyncOpenSpecResult{HeadSHA: sha, Pushed: pushed}, nil
}

func (r Runner) stashOpenSpecCarry(carryRoot, changeDir string, hasChangeDir bool) (carriedChange, carriedConfig bool, err error) {
	if hasChangeDir {
		srcChange := filepath.Join(r.workDir(), filepath.FromSlash(changeDir))
		if info, statErr := os.Stat(srcChange); statErr == nil && info.IsDir() {
			if err := copyDirRecursive(srcChange, filepath.Join(carryRoot, "change")); err != nil {
				return false, false, fmt.Errorf("carry over %s: %w", changeDir, err)
			}
			carriedChange = true
		}
	}
	srcCfg := filepath.Join(r.workDir(), "openspec", "config.yaml")
	if info, statErr := os.Stat(srcCfg); statErr == nil && !info.IsDir() {
		if err := copyFile(srcCfg, filepath.Join(carryRoot, "config.yaml")); err != nil {
			return false, false, fmt.Errorf("carry over openspec/config.yaml: %w", err)
		}
		carriedConfig = true
	}
	return carriedChange, carriedConfig, nil
}

func (r Runner) restoreOpenSpecCarry(carryRoot, changeDir string, carriedChange, carriedConfig bool) error {
	if carriedChange {
		dstChange := filepath.Join(r.workDir(), filepath.FromSlash(changeDir))
		if err := copyDirRecursive(filepath.Join(carryRoot, "change"), dstChange); err != nil {
			return fmt.Errorf("restore %s: %w", changeDir, err)
		}
	}
	if !carriedConfig {
		return nil
	}
	return r.restoreOpenSpecConfigIfMissing(carryRoot)
}

func (r Runner) restoreOpenSpecConfigIfMissing(carryRoot string) error {
	dstCfg := filepath.Join(r.workDir(), "openspec", "config.yaml")
	if _, statErr := os.Stat(dstCfg); !errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dstCfg), 0o750); err != nil {
		return fmt.Errorf("create openspec dir: %w", err)
	}
	if err := copyFile(filepath.Join(carryRoot, "config.yaml"), dstCfg); err != nil {
		return fmt.Errorf("restore openspec/config.yaml: %w", err)
	}
	return nil
}

func (r Runner) resetToOriginBranch(baseBranch, targetBranch string) error {
	if _, err := r.runGit("fetch", "origin", baseBranch); err != nil {
		return err
	}
	if _, err := r.runGit("reset", "--hard"); err != nil {
		return err
	}
	if _, err := r.runGit("clean", "-fd"); err != nil {
		return err
	}
	_, err := r.runGit("checkout", "-B", targetBranch, "origin/"+baseBranch)
	return err
}

func (r Runner) commitAndPushOpenSpec(baseBranch, branch, changeDir string, hasChangeDir bool, msg string) error {
	var paths []string
	if hasChangeDir {
		paths = append(paths, changeDir)
	}
	paths = append(paths, "openspec/config.yaml")
	if err := r.stageAllowedPaths(paths); err != nil {
		return err
	}
	if _, err := r.commitIfStaged(msg); err != nil {
		return err
	}
	count, err := r.revListCount("origin/" + baseBranch + "..HEAD")
	if err != nil {
		return err
	}
	if count == 0 {
		trimmedMsg := strings.TrimSpace(msg)
		if trimmedMsg == "" {
			return errors.New("sync-openspec: commit message is required for empty anchor commit")
		}
		if _, err := r.runGit("commit", "--allow-empty", "-m", trimmedMsg); err != nil {
			return err
		}
	}
	_, err = r.runGit("push", "-u", "origin", branch)
	return err
}

// ArchiveCheckoutOptions configures Runner.ArchiveCheckout.
type ArchiveCheckoutOptions struct {
	BaseBranch string
}

// ArchiveCheckoutResult captures the output of Runner.ArchiveCheckout.
type ArchiveCheckoutResult struct {
	HeadSHA string
}

// ArchiveCheckout fetches origin/<BaseBranch>, resets the workspace cleanly, and
// checks out <BaseBranch> at origin/<BaseBranch>.
func (r Runner) ArchiveCheckout(opts ArchiveCheckoutOptions) (ArchiveCheckoutResult, error) {
	baseBranch := strings.TrimSpace(opts.BaseBranch)
	if baseBranch == "" {
		return ArchiveCheckoutResult{}, errors.New("archive-checkout: base branch is required")
	}
	if err := r.resetToOriginBranch(baseBranch, baseBranch); err != nil {
		return ArchiveCheckoutResult{}, err
	}
	sha, err := r.headSHA()
	if err != nil {
		return ArchiveCheckoutResult{}, err
	}
	return ArchiveCheckoutResult{HeadSHA: sha}, nil
}

// ArchivePushOptions configures Runner.ArchivePush.
type ArchivePushOptions struct {
	BaseBranch string
	ChangeID   string
	Message    string
}

// ArchivePushResult captures the output of Runner.ArchivePush.
type ArchivePushResult struct {
	HeadSHA       string
	ArchivePushed bool
	ArchivedDir   string
}

// ArchivePush ensures the OpenSpec change is archived, stages openspec/, commits
// if staged changes exist, pushes <BaseBranch> when ahead of origin/<BaseBranch>,
// and locates the archived directory.
func (r Runner) ArchivePush(opts ArchivePushOptions) (ArchivePushResult, error) {
	baseBranch := strings.TrimSpace(opts.BaseBranch)
	changeID := strings.TrimSpace(opts.ChangeID)
	if baseBranch == "" {
		return ArchivePushResult{}, errors.New("archive-push: base branch is required")
	}
	changeDir, ok := ValidateScopedOpenSpecChangeDir(changeID)
	if !ok {
		return ArchivePushResult{}, fmt.Errorf("archive-push: invalid change ID %q", opts.ChangeID)
	}
	if _, err := r.runGit("checkout", baseBranch); err != nil {
		return ArchivePushResult{}, err
	}
	if err := r.ensureOpenSpecChangeArchived(changeID, changeDir); err != nil {
		return ArchivePushResult{}, err
	}
	if err := r.stageOpenSpecDir(); err != nil {
		return ArchivePushResult{}, err
	}
	if _, err := r.commitIfStaged(opts.Message); err != nil {
		return ArchivePushResult{}, err
	}

	pushed, err := r.pushIfAhead(baseBranch)
	if err != nil {
		return ArchivePushResult{}, err
	}
	sha, err := r.headSHA()
	if err != nil {
		return ArchivePushResult{}, err
	}
	return ArchivePushResult{
		HeadSHA:       sha,
		ArchivePushed: pushed,
		ArchivedDir:   r.findLatestArchivedDir(changeID),
	}, nil
}

func (r Runner) ensureOpenSpecChangeArchived(changeID, changeDir string) error {
	fullChangeDir := filepath.Join(r.workDir(), filepath.FromSlash(changeDir))
	info, err := os.Stat(fullChangeDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return nil
	}
	if openspecBin, lookErr := exec.LookPath("openspec"); lookErr == nil {
		var stdout, stderr bytes.Buffer
		cmd := r.command(openspecBin, "archive", changeID, "--yes")
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if runErr := cmd.Run(); runErr != nil {
			return formatCmdError("openspec", []string{"archive", changeID, "--yes"}, runErr, stdout.String(), stderr.String())
		}
	}
	if stillInfo, statErr := os.Stat(fullChangeDir); statErr == nil && stillInfo.IsDir() {
		return fmt.Errorf("active change directory %s still exists after archive", changeDir)
	}
	return nil
}

func (r Runner) stageOpenSpecDir() error {
	openspecRoot := filepath.Join(r.workDir(), "openspec")
	info, err := os.Stat(openspecRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return nil
	}
	_, err = r.runGit("add", "-A", "--", "openspec")
	return err
}

func (r Runner) pushIfAhead(baseBranch string) (bool, error) {
	ahead, err := r.revListCount("origin/" + baseBranch + "..HEAD")
	if err != nil {
		return false, err
	}
	if ahead == 0 {
		return false, nil
	}
	if _, err := r.runGit("push", "origin", baseBranch); err != nil {
		return false, err
	}
	return true, nil
}

func (r Runner) findLatestArchivedDir(changeID string) string {
	pattern := filepath.Join(r.workDir(), "openspec", "changes", "archive", "*-"+changeID)
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return ""
	}
	var dirs []string
	for _, m := range matches {
		if info, statErr := os.Stat(m); statErr == nil && info.IsDir() {
			if rel, relErr := filepath.Rel(r.workDir(), m); relErr == nil {
				dirs = append(dirs, filepath.ToSlash(rel))
			}
		}
	}
	if len(dirs) == 0 {
		return ""
	}
	sort.Strings(dirs)
	return dirs[len(dirs)-1]
}

func copyDirRecursive(src, dst string) error {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dst, srcInfo.Mode().Perm()|0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		if entry.IsDir() {
			if err := copyDirRecursive(srcPath, dstPath); err != nil {
				return err
			}
			continue
		}
		if err := copyFile(srcPath, dstPath); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	in, err := os.Open(src) //nolint:gosec // copies validated workspace openspec files
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm()) //nolint:gosec // restores validated workspace openspec files
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
