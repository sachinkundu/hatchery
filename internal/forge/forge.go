package forge

import (
	"context"
	"errors"
	"time"
)

// ErrAttachmentsUnsupported is returned when a Git forge provider does not support
// native pull request binary attachment uploads.
var ErrAttachmentsUnsupported = errors.New("forge: pull request attachments are not supported by this provider")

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
	Number         int    `json:"number"`
	Title          string `json:"title"`
	Body           string `json:"body,omitempty"`
	HTMLURL        string `json:"html_url"`
	Head           string `json:"head"`
	HeadSHA        string `json:"head_sha,omitempty"`
	MergeCommitSHA string `json:"merge_commit_sha,omitempty"`
	Base           string `json:"base"`
	Draft          bool   `json:"draft"`
	State          string `json:"state"`
	Merged         bool   `json:"merged"`
}

// ReviewState represents the outcome of a pull request review on a Git forge.
type ReviewState string

const (
	ReviewStateApproved       ReviewState = "APPROVED"
	ReviewStateRequestChanges ReviewState = "REQUEST_CHANGES"
	ReviewStateComment        ReviewState = "COMMENT"
	ReviewStatePending        ReviewState = "PENDING"
	ReviewStateDismissed      ReviewState = "DISMISSED"
)

// PRReviewComment describes an inline diff comment attached to a PR review.
type PRReviewComment struct {
	ID           int64     `json:"id"`
	ReviewID     int64     `json:"review_id,omitempty"`
	CommitID     string    `json:"commit_id,omitempty"`
	Author       string    `json:"author,omitempty"`
	Path         string    `json:"path,omitempty"`
	Line         uint64    `json:"line,omitempty"`
	OriginalLine uint64    `json:"original_line,omitempty"`
	DiffHunk     string    `json:"diff_hunk,omitempty"`
	Body         string    `json:"body"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	HTMLURL      string    `json:"html_url,omitempty"`
}

// PRReview describes a formal review (approval, change request, or inline comment review) on a PR.
type PRReview struct {
	ID          int64             `json:"id"`
	Author      string            `json:"author,omitempty"`
	State       ReviewState       `json:"state"`
	Body        string            `json:"body,omitempty"`
	CommitID    string            `json:"commit_id,omitempty"`
	SubmittedAt time.Time         `json:"submitted_at"`
	Dismissed   bool              `json:"dismissed,omitempty"`
	Stale       bool              `json:"stale,omitempty"`
	Comments    []PRReviewComment `json:"comments,omitempty"`
	HTMLURL     string            `json:"html_url,omitempty"`
}

// PRComment describes a general conversation comment on a PR.
type PRComment struct {
	ID        int64     `json:"id"`
	Author    string    `json:"author,omitempty"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	HTMLURL   string    `json:"html_url,omitempty"`
}

// PRActivity is a snapshot of a pull request's state, formal reviews (with inline diff comments),
// and general conversation comments.
type PRActivity struct {
	PR       PullRequest `json:"pr"`
	Reviews  []PRReview  `json:"reviews,omitempty"`
	Comments []PRComment `json:"comments,omitempty"`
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

// DraftReviewComment describes an inline file/line comment to submit as part of a PR review.
type DraftReviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Body string `json:"body"`
}

// SubmitPRReviewInput configures posting a formal PR review (with optional inline diff comments).
type SubmitPRReviewInput struct {
	Repo     string
	Number   int
	CommitID string
	Event    ReviewState
	Body     string
	Comments []DraftReviewComment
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

// AttachmentInput describes a binary or text asset to upload to a pull request.
type AttachmentInput struct {
	Name string
	Data []byte
}

// Attachment describes an uploaded pull request attachment hosted by the Git forge.
type Attachment struct {
	ID          int64  `json:"id,omitempty"`
	Name        string `json:"name"`
	DownloadURL string `json:"browser_download_url"`
	Size        int64  `json:"size,omitempty"`
	UUID        string `json:"uuid,omitempty"`
}

// Provider is a Git-host-agnostic interface for PR lifecycle, review surface, and CI observation.
// Implementations exist for Forgejo (and can be added for GitHub or other hosts).
type Provider interface {
	CreateDraftPR(ctx context.Context, input CreatePRInput) (PullRequest, error)
	GetPR(ctx context.Context, repo string, number int) (PullRequest, error)
	UpdatePRBody(ctx context.Context, repo string, number int, body string) (PullRequest, error)
	ReplacePRAttachments(ctx context.Context, repo string, number int, assets []AttachmentInput) ([]Attachment, error)
	MarkPRReady(ctx context.Context, repo string, number int) (PullRequest, error)
	MergePR(ctx context.Context, repo string, number int) error
	ListPRReviews(ctx context.Context, repo string, number int) ([]PRReview, error)
	SubmitPRReview(ctx context.Context, input SubmitPRReviewInput) (PRReview, error)
	ListPRComments(ctx context.Context, repo string, number int) ([]PRComment, error)
	CreatePRComment(ctx context.Context, repo string, number int, body string) (PRComment, error)
	GetCIStatus(ctx context.Context, repo, sha string) (CIStatus, error)
	WaitForCI(ctx context.Context, repo, sha string, opts WaitCIOptions) (CIStatus, error)
	GetFailingJobLogs(ctx context.Context, repo, sha string) (string, error)
}

// OpenPRFinder is an optional Provider extension for discovering an already-open
// pull request for (repo, head, base) so durable task replays reattach cleanly
// without creating duplicate PRs or failing with HTTP 409/422.
type OpenPRFinder interface {
	FindOpenPR(ctx context.Context, repo, head, base string) (PullRequest, bool, error)
}

// BranchPRFinder is an optional Provider extension for discovering pull requests
// matching (repo, head, base) across all states (open, merged, closed), ordered
// newest first (highest PR number first). Used by durable PR-gate stages on replay
// so merging or closing a PR across a worker restart reattaches to the original PR
// instead of opening a duplicate PR.
type BranchPRFinder interface {
	FindPRsForBranch(ctx context.Context, repo, head, base string) ([]PullRequest, error)
}

// PRMetadataUpdater is an optional Provider extension for updating both title and
// Markdown body of an existing pull request (used when updating rolling Compound PRs).
type PRMetadataUpdater interface {
	UpdatePR(ctx context.Context, repo string, number int, title, body string) (PullRequest, error)
}

// ReviewerRequester is an optional Provider extension for requesting human reviewers
// on a pull request.
type ReviewerRequester interface {
	RequestPRReviewers(ctx context.Context, repo string, number int, reviewers []string) error
}

// BranchCommit describes a single commit on a repository branch in reverse chronological order.
type BranchCommit struct {
	SHA     string `json:"sha"`
	Message string `json:"message"`
	Author  string `json:"author,omitempty"`
}

// BranchCommitLister is an optional Provider extension for inspecting recent commits on a branch
// without cloning the repository or booting a sandbox VM.
type BranchCommitLister interface {
	ListBranchCommits(ctx context.Context, repo, branch string, limit int) ([]BranchCommit, error)
}

// ReviewCommentReply describes a direct reply to an existing inline PR review comment thread.
type ReviewCommentReply struct {
	CommentID int64  `json:"comment_id"`
	CommitID  string `json:"commit_id,omitempty"`
	Path      string `json:"path,omitempty"`
	Line      uint64 `json:"line,omitempty"`
	OldLine   uint64 `json:"old_line,omitempty"`
	Body      string `json:"body"`
}

// ReviewCommentReplier is an optional Provider extension for posting threaded replies
// directly on existing inline PR review comments without resolving the threads.
type ReviewCommentReplier interface {
	ReplyToReviewComments(ctx context.Context, repo string, number int, replies []ReviewCommentReply) error
}
