package feedback

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const feedbackSeenSubdir = "feedback-seen"

// SeenEntry records an already-processed feedback submission in the local durable seen-ledger.
type SeenEntry struct {
	Project      string `json:"project"`
	Source       string `json:"source"`
	SubmissionID string `json:"submission_id"`
	Disposition  string `json:"disposition,omitempty"`
	IssueID      string `json:"issue_id,omitempty"`
	IssueURL     string `json:"issue_url,omitempty"`
	ProcessedAt  string `json:"processed_at,omitempty"`
}

// CheckSeen looks up whether (project, source, submissionID) has already been recorded
// under <trajectoryDir>/feedback-seen/<sha256>.json. When trajectoryDir is empty or the
// ledger file does not exist, CheckSeen returns (nil, false, nil).
func CheckSeen(trajectoryDir, project, source, submissionID string) (*SeenEntry, bool, error) {
	baseDir := strings.TrimSpace(trajectoryDir)
	if baseDir == "" {
		return nil, false, nil
	}
	ledgerPath, err := seenEntryPath(baseDir, project, source, submissionID)
	if err != nil {
		return nil, false, err
	}
	raw, err := os.ReadFile(ledgerPath) //nolint:gosec // path is a fixed sha256 hex filename under operator-configured trajectoryDir
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("feedback: read seen-ledger %q: %w", ledgerPath, err)
	}
	var entry SeenEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, false, fmt.Errorf("feedback: decode seen-ledger %q: %w", ledgerPath, err)
	}
	return &entry, true, nil
}

// RecordSeen atomically persists entry as 0600 JSON under <trajectoryDir>/feedback-seen/<sha256>.json.
// When trajectoryDir is empty, RecordSeen is a no-op.
func RecordSeen(trajectoryDir string, entry SeenEntry) error {
	baseDir := strings.TrimSpace(trajectoryDir)
	if baseDir == "" {
		return nil
	}
	entry.Project = strings.TrimSpace(entry.Project)
	entry.Source = strings.TrimSpace(entry.Source)
	entry.SubmissionID = strings.TrimSpace(entry.SubmissionID)
	entry.Disposition = strings.TrimSpace(entry.Disposition)
	entry.IssueID = strings.TrimSpace(entry.IssueID)
	entry.IssueURL = strings.TrimSpace(entry.IssueURL)
	entry.ProcessedAt = strings.TrimSpace(entry.ProcessedAt)
	if entry.ProcessedAt == "" {
		entry.ProcessedAt = time.Now().UTC().Format(time.RFC3339)
	}

	targetPath, err := seenEntryPath(baseDir, entry.Project, entry.Source, entry.SubmissionID)
	if err != nil {
		return err
	}
	payload, err := json.MarshalIndent(entry, "", "  ")
	if err != nil {
		return fmt.Errorf("feedback: encode seen-ledger entry: %w", err)
	}
	payload = append(payload, '\n')

	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("feedback: create seen-ledger directory %q: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".seen-*.tmp")
	if err != nil {
		return fmt.Errorf("feedback: create seen-ledger temp file in %q: %w", dir, err)
	}
	tmpPath := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()

	_, writeErr := tmp.Write(payload)
	chmodErr := tmp.Chmod(0o600)
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if joinErr := errors.Join(writeErr, chmodErr, syncErr, closeErr); joinErr != nil {
		return fmt.Errorf("feedback: write seen-ledger temp file %q: %w", tmpPath, joinErr)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return fmt.Errorf("feedback: commit seen-ledger file %q: %w", targetPath, err)
	}
	renamed = true
	return nil
}

func seenEntryPath(baseDir, project, source, submissionID string) (string, error) {
	proj := strings.ToLower(strings.TrimSpace(project))
	src := strings.ToLower(strings.TrimSpace(source))
	subID := strings.TrimSpace(submissionID)
	if proj == "" || src == "" || subID == "" {
		return "", errors.New("feedback: project, source, and submission_id are required for seen-ledger")
	}
	key := proj + ":" + src + ":" + subID
	sum := sha256.Sum256([]byte(key))
	filename := hex.EncodeToString(sum[:]) + ".json"
	return filepath.Join(baseDir, feedbackSeenSubdir, filename), nil
}
