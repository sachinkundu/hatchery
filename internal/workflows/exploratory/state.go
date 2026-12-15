package exploratory

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"hatchery/internal/forge"
	"hatchery/internal/workflowrt"
)

const (
	exploratoryStateFilename    = "exploratory-state.json"
	exploratoryCommitLookback   = 30
	maxExploratorySummaryLines  = 15
	exploratoryCapabilitiesFile = "openspec/capabilities.md"
)

var (
	exploratoryStateMu     sync.Mutex
	reBugFlowCommitSubject = regexp.MustCompile(`(?i)^fix\([a-z][a-z0-9]*-[0-9]+\):`)
	reOpenSpecDocsSubject  = regexp.MustCompile(`(?i)^docs\([a-z][a-z0-9]*-[0-9]+\):\s+(?:add|update)\s+openspec\b`)
)

type exploratoryProjectCursor struct {
	LastExploredSHA string    `json:"last_explored_sha,omitempty"`
	LastExploredAt  time.Time `json:"last_explored_at,omitzero"`
}

type exploratoryPersistedState struct {
	Projects map[string]exploratoryProjectCursor `json:"projects,omitempty"`
}

type exploratoryCommitDelta struct {
	HeadSHA        string
	SinceSHA       string
	SkipReason     string
	ChangesSummary string
}

func exploratoryStatePath(trajectoryDir string) string {
	dir := strings.TrimSpace(trajectoryDir)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, exploratoryStateFilename)
}

func normalizeExploratoryProjectKey(projectName string) string {
	return strings.ToLower(strings.TrimSpace(projectName))
}

func loadExploratoryProjectCursor(trajectoryDir, projectName string) exploratoryProjectCursor {
	path := exploratoryStatePath(trajectoryDir)
	key := normalizeExploratoryProjectKey(projectName)
	if path == "" || key == "" {
		return exploratoryProjectCursor{}
	}
	exploratoryStateMu.Lock()
	defer exploratoryStateMu.Unlock()

	raw, err := os.ReadFile(path) //nolint:gosec // controlled state path under HATCHERY_TRAJECTORY_DIR
	if err != nil {
		return exploratoryProjectCursor{}
	}
	var persisted exploratoryPersistedState
	if err := json.Unmarshal(raw, &persisted); err != nil || len(persisted.Projects) == 0 {
		return exploratoryProjectCursor{}
	}
	return persisted.Projects[key]
}

func saveExploratoryProjectCursor(trajectoryDir, projectName, sha string, now time.Time) error {
	path := exploratoryStatePath(trajectoryDir)
	key := normalizeExploratoryProjectKey(projectName)
	trimmedSHA := strings.TrimSpace(sha)
	if path == "" || key == "" || trimmedSHA == "" {
		return nil
	}
	exploratoryStateMu.Lock()
	defer exploratoryStateMu.Unlock()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create exploratory state dir: %w", err)
	}
	persisted := exploratoryPersistedState{
		Projects: make(map[string]exploratoryProjectCursor),
	}
	if raw, err := os.ReadFile(path); err == nil { //nolint:gosec // controlled state path under HATCHERY_TRAJECTORY_DIR
		_ = json.Unmarshal(raw, &persisted)
		if persisted.Projects == nil {
			persisted.Projects = make(map[string]exploratoryProjectCursor)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read exploratory state: %w", err)
	}

	persisted.Projects[key] = exploratoryProjectCursor{
		LastExploredSHA: trimmedSHA,
		LastExploredAt:  now.UTC(),
	}
	encoded, err := json.MarshalIndent(persisted, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal exploratory state: %w", err)
	}
	encoded = append(encoded, '\n')

	tmp, err := os.CreateTemp(filepath.Dir(path), ".exploratory-state-*.tmp")
	if err != nil {
		return fmt.Errorf("create exploratory state temp file: %w", err)
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("chmod exploratory state temp file: %w", err)
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write exploratory state temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close exploratory state temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename exploratory state file: %w", err)
	}
	return nil
}

func isNonSubstantiveExploratoryCommit(message string) bool {
	subject := strings.TrimSpace(firstCommitLine(message))
	if subject == "" {
		return false
	}
	lower := strings.ToLower(subject)
	if reBugFlowCommitSubject.MatchString(subject) || reOpenSpecDocsSubject.MatchString(subject) {
		return true
	}
	if strings.HasPrefix(lower, "chore(openspec): archive ") {
		return true
	}
	if strings.HasPrefix(lower, "merge pull request ") {
		return strings.Contains(lower, "[bug]") ||
			strings.Contains(lower, "[proposal]") ||
			strings.Contains(lower, "[design]")
	}
	return false
}

func firstCommitLine(message string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(message), "\n")
	return strings.TrimSpace(line)
}

func shortCommitSHA(sha string) string {
	trimmed := strings.TrimSpace(sha)
	if len(trimmed) > 8 {
		return trimmed[:8]
	}
	return trimmed
}

func classifyExploratoryCommitDelta(commits []forge.BranchCommit, lastExploredSHA string) exploratoryCommitDelta {
	last := strings.TrimSpace(lastExploredSHA)
	if len(commits) == 0 {
		return exploratoryCommitDelta{SinceSHA: last}
	}
	head := strings.TrimSpace(commits[0].SHA)
	if last == "" {
		return exploratoryCommitDelta{
			HeadSHA:        head,
			ChangesSummary: formatExploratoryCommitSummary(commits),
		}
	}
	if strings.EqualFold(head, last) {
		return exploratoryCommitDelta{
			HeadSHA:    head,
			SinceSHA:   last,
			SkipReason: "unchanged-head",
		}
	}

	var delta []forge.BranchCommit
	foundLast := false
	for _, c := range commits {
		if strings.EqualFold(strings.TrimSpace(c.SHA), last) {
			foundLast = true
			break
		}
		delta = append(delta, c)
	}
	if !foundLast {
		return exploratoryCommitDelta{
			HeadSHA:        head,
			SinceSHA:       last,
			ChangesSummary: formatExploratoryCommitSummary(delta),
		}
	}

	hasSubstantive := false
	for _, c := range delta {
		if !isNonSubstantiveExploratoryCommit(c.Message) {
			hasSubstantive = true
			break
		}
	}
	if !hasSubstantive {
		return exploratoryCommitDelta{
			HeadSHA:    head,
			SinceSHA:   last,
			SkipReason: "no-substantive-changes",
		}
	}
	return exploratoryCommitDelta{
		HeadSHA:        head,
		SinceSHA:       last,
		ChangesSummary: formatExploratoryCommitSummary(delta),
	}
}

func formatExploratoryCommitSummary(commits []forge.BranchCommit) string {
	if len(commits) == 0 {
		return ""
	}
	limit := min(len(commits), maxExploratorySummaryLines)
	lines := make([]string, 0, limit)
	for _, c := range commits[:limit] {
		subject := firstCommitLine(c.Message)
		if subject == "" {
			subject = "(no commit message)"
		}
		lines = append(lines, fmt.Sprintf("- `%s`: %s", shortCommitSHA(c.SHA), workflowrt.TruncateText(subject, 160)))
	}
	return strings.Join(lines, "\n")
}

func evaluateExploratorySkipGuard(
	ctx context.Context,
	rt workflowrt.Runtime,
	in workflowrt.ExploratoryFlowInput,
	sel selectedExploratoryProject,
	projState *exploratoryProjectState,
) (exploratoryCommitDelta, bool) {
	cursor := loadExploratoryProjectCursor(rt.TrajectoryDir, sel.Name)
	delta := exploratoryCommitDelta{
		SinceSHA: cursor.LastExploredSHA,
	}
	if rt.Forge == nil || strings.TrimSpace(sel.Config.Repo) == "" {
		return delta, false
	}
	provider, err := rt.Forge(sel.Config.GitProvider, sel.Config.GitRemote)
	if err != nil {
		return delta, false
	}
	lister, ok := provider.(forge.BranchCommitLister)
	if !ok {
		return delta, false
	}
	baseBranch := cmp.Or(strings.TrimSpace(projState.BaseBranch), strings.TrimSpace(sel.Config.BaseBranch), "main")
	commits, err := lister.ListBranchCommits(ctx, sel.Config.Repo, baseBranch, exploratoryCommitLookback)
	if err != nil {
		return delta, false
	}
	delta = classifyExploratoryCommitDelta(commits, cursor.LastExploredSHA)
	if delta.HeadSHA != "" && projState.HeadSHA == "" {
		projState.HeadSHA = delta.HeadSHA
	}
	if in.ForceExplore {
		delta.SkipReason = ""
		return delta, false
	}
	return delta, delta.SkipReason != ""
}
