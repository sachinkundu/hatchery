package forge

import (
	"context"
	"time"
)

// CIState represents the aggregate CI outcome for a commit SHA.
type CIState string

const (
	CIStatePending CIState = "pending"
	CIStateSuccess CIState = "success"
	CIStateFailure CIState = "failure"
	CIStateError   CIState = "error"
)

// PullRequest describes a pull request on a Git forge.
type PullRequest struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	HTMLURL string `json:"html_url"`
	Head    string `json:"head"`
	Base    string `json:"base"`
	Draft   bool   `json:"draft"`
	State   string `json:"state"`
	Merged  bool   `json:"merged"`
}

// CreatePRInput configures opening a pull request.
type CreatePRInput struct {
	Repo  string
	Head  string
	Base  string
	Title string
	Body  string
	Draft bool
}

// CheckJob describes an individual CI job or commit status check.
type CheckJob struct {
	ID          int64  `json:"id,omitempty"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	Conclusion  string `json:"conclusion,omitempty"`
	HTMLURL     string `json:"html_url,omitempty"`
	Description string `json:"description,omitempty"`
}

// CIStatus summarizes CI checks for a specific commit SHA.
type CIStatus struct {
	SHA     string     `json:"sha"`
	State   CIState    `json:"state"`
	Jobs    []CheckJob `json:"jobs,omitempty"`
	Summary string     `json:"summary,omitempty"`
}

// WaitCIOptions controls polling behavior for WaitForCI.
type WaitCIOptions struct {
	PollInterval       time.Duration
	Timeout            time.Duration
	InitialGracePeriod time.Duration
}

// Provider is a Git-host-agnostic interface for PR lifecycle and CI observation.
// Implementations exist for Forgejo (and can be added for GitHub or other hosts).
type Provider interface {
	CreateDraftPR(ctx context.Context, input CreatePRInput) (PullRequest, error)
	MarkPRReady(ctx context.Context, repo string, number int) (PullRequest, error)
	GetCIStatus(ctx context.Context, repo, sha string) (CIStatus, error)
	WaitForCI(ctx context.Context, repo, sha string, opts WaitCIOptions) (CIStatus, error)
	GetFailingJobLogs(ctx context.Context, repo, sha string) (string, error)
}
