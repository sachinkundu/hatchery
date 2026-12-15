package forge

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultGitHubBaseURL = "https://api.github.com"
	githubAPIVersion     = "2022-11-28"
	maxGitHubLogBytes    = 1 << 20
)

// GitHubConfig configures a GitHub API v3 + GraphQL client.
// Provide either TokenSource (recommended, e.g. NewGitHubAppTokenSource) or a static Token.
type GitHubConfig struct {
	BaseURL     string
	Token       string
	TokenSource TokenSource
	HTTPClient  *http.Client
}

// GitHubClient implements Provider against the GitHub REST and GraphQL APIs.
type GitHubClient struct {
	baseURL     string
	tokenSource TokenSource
	httpClient  *http.Client
}

// NewGitHubClient validates cfg and returns a GitHub Provider client.
func NewGitHubClient(cfg GitHubConfig) (*GitHubClient, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultGitHubBaseURL
	}
	tokenSource := cfg.TokenSource
	if tokenSource == nil {
		token := strings.TrimSpace(cfg.Token)
		if token == "" {
			return nil, errors.New("forge: github token or token_source is required")
		}
		tokenSource = StaticTokenSource(token)
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &GitHubClient{
		baseURL:     baseURL,
		tokenSource: tokenSource,
		httpClient:  client,
	}, nil
}

type githubPRPayload struct {
	NodeID         string `json:"node_id"`
	Number         int    `json:"number"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	HTMLURL        string `json:"html_url"`
	Draft          bool   `json:"draft"`
	State          string `json:"state"`
	Merged         bool   `json:"merged"`
	MergedAt       string `json:"merged_at"`
	MergeCommitSHA string `json:"merge_commit_sha"`
	Head           struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

func (p githubPRPayload) toPullRequest() PullRequest {
	return PullRequest{
		Number:         p.Number,
		Title:          p.Title,
		Body:           p.Body,
		HTMLURL:        p.HTMLURL,
		Head:           p.Head.Ref,
		HeadSHA:        p.Head.SHA,
		MergeCommitSHA: strings.TrimSpace(p.MergeCommitSHA),
		Base:           p.Base.Ref,
		Draft:          p.Draft,
		State:          p.State,
		Merged:         p.Merged || strings.TrimSpace(p.MergedAt) != "",
	}
}

func (c *GitHubClient) CreateDraftPR(ctx context.Context, input CreatePRInput) (PullRequest, error) {
	owner, name, err := splitRepo(input.Repo)
	if err != nil {
		return PullRequest{}, err
	}
	body := map[string]any{
		"title": input.Title,
		"head":  input.Head,
		"base":  input.Base,
		"body":  input.Body,
		"draft": input.Draft,
	}
	var out githubPRPayload
	if err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/pulls", owner, name), body, &out); err != nil {
		if existing, found, findErr := c.FindOpenPR(ctx, input.Repo, input.Head, input.Base); findErr == nil && found {
			return existing, nil
		}
		return PullRequest{}, fmt.Errorf("forge: github create PR: %w", err)
	}
	return out.toPullRequest(), nil
}

// FindOpenPR looks up an already-open pull request matching head -> base on GitHub.
func (c *GitHubClient) FindOpenPR(ctx context.Context, repo, head, base string) (PullRequest, bool, error) {
	prs, err := c.findPRsByState(ctx, repo, head, base, "open")
	if err != nil {
		return PullRequest{}, false, err
	}
	if len(prs) == 0 {
		return PullRequest{}, false, nil
	}
	return prs[0], true, nil
}

// FindPRsForBranch returns all GitHub pull requests matching head -> base across
// all states (open, merged, closed), ordered newest first (highest PR number first).
func (c *GitHubClient) FindPRsForBranch(ctx context.Context, repo, head, base string) ([]PullRequest, error) {
	return c.findPRsByState(ctx, repo, head, base, "all")
}

func (c *GitHubClient) findPRsByState(ctx context.Context, repo, head, base, state string) ([]PullRequest, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return nil, err
	}
	wantHead := strings.TrimSpace(head)
	wantBase := strings.TrimSpace(base)
	if wantHead == "" || wantBase == "" {
		return nil, errors.New("forge: head and base are required")
	}
	q := url.Values{}
	q.Set("state", state)
	q.Set("head", owner+":"+wantHead)
	q.Set("base", wantBase)
	q.Set("per_page", "20")
	var items []githubPRPayload
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls?%s", owner, name, q.Encode()), nil, &items); err != nil {
		return nil, fmt.Errorf("forge: github list %s PRs: %w", state, err)
	}
	var matches []PullRequest
	for _, item := range items {
		if strings.EqualFold(strings.TrimSpace(item.Head.Ref), wantHead) &&
			strings.EqualFold(strings.TrimSpace(item.Base.Ref), wantBase) {
			matches = append(matches, item.toPullRequest())
		}
	}
	slices.SortFunc(matches, func(a, b PullRequest) int {
		return cmp.Compare(b.Number, a.Number)
	})
	return matches, nil
}

func (c *GitHubClient) GetPR(ctx context.Context, repo string, number int) (PullRequest, error) {
	pr, err := c.getPRPayload(ctx, repo, number)
	if err != nil {
		return PullRequest{}, err
	}
	return pr.toPullRequest(), nil
}

func (c *GitHubClient) getPRPayload(ctx context.Context, repo string, number int) (githubPRPayload, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return githubPRPayload{}, err
	}
	var out githubPRPayload
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, name, number), nil, &out); err != nil {
		return githubPRPayload{}, fmt.Errorf("forge: github get PR #%d: %w", number, err)
	}
	return out, nil
}

// UpdatePRBody updates the Markdown description of an existing GitHub pull request.
func (c *GitHubClient) UpdatePRBody(ctx context.Context, repo string, number int, body string) (PullRequest, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return PullRequest{}, err
	}
	if number <= 0 {
		return PullRequest{}, errors.New("forge: pull request number must be positive")
	}
	var out githubPRPayload
	if err := c.doJSON(ctx, http.MethodPatch, fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, name, number), map[string]any{"body": body}, &out); err != nil {
		return PullRequest{}, fmt.Errorf("forge: github update PR #%d body: %w", number, err)
	}
	return out.toPullRequest(), nil
}

// UpdatePR updates the title and Markdown description of an existing GitHub pull request.
func (c *GitHubClient) UpdatePR(ctx context.Context, repo string, number int, title, body string) (PullRequest, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return PullRequest{}, err
	}
	if number <= 0 {
		return PullRequest{}, errors.New("forge: pull request number must be positive")
	}
	payload := map[string]any{"body": body}
	if trimmedTitle := strings.TrimSpace(title); trimmedTitle != "" {
		payload["title"] = trimmedTitle
	}
	var out githubPRPayload
	if err := c.doJSON(ctx, http.MethodPatch, fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, name, number), payload, &out); err != nil {
		return PullRequest{}, fmt.Errorf("forge: github update PR #%d: %w", number, err)
	}
	return out.toPullRequest(), nil
}

// RequestPRReviewers requests review from the specified GitHub usernames on a pull request.
func (c *GitHubClient) RequestPRReviewers(ctx context.Context, repo string, number int, reviewers []string) error {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return err
	}
	if number <= 0 {
		return errors.New("forge: pull request number must be positive")
	}
	cleaned := normalizeReviewers(reviewers)
	if len(cleaned) == 0 {
		return nil
	}
	if err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/pulls/%d/requested_reviewers", owner, name, number), map[string]any{"reviewers": cleaned}, nil); err != nil {
		return fmt.Errorf("forge: github request reviewers on PR #%d: %w", number, err)
	}
	return nil
}

// ReplacePRAttachments is not natively supported by the GitHub REST API without
// committing binary assets to a repository branch.
func (c *GitHubClient) ReplacePRAttachments(_ context.Context, repo string, number int, assets []AttachmentInput) ([]Attachment, error) {
	if _, _, err := splitRepo(repo); err != nil {
		return nil, err
	}
	if number <= 0 {
		return nil, errors.New("forge: pull request number must be positive")
	}
	if len(assets) == 0 {
		return nil, nil
	}
	return nil, ErrAttachmentsUnsupported
}

func (c *GitHubClient) MarkPRReady(ctx context.Context, repo string, number int) (PullRequest, error) {
	pr, err := c.getPRPayload(ctx, repo, number)
	if err != nil {
		return PullRequest{}, err
	}
	if !pr.Draft {
		return pr.toPullRequest(), nil
	}
	if strings.TrimSpace(pr.NodeID) == "" {
		return PullRequest{}, fmt.Errorf("forge: github PR #%d missing node_id for markPullRequestReadyForReview", number)
	}
	gql := map[string]any{
		"query": `mutation($id: ID!) { markPullRequestReadyForReview(input: {pullRequestId: $id}) { pullRequest { id isDraft } } }`,
		"variables": map[string]string{
			"id": pr.NodeID,
		},
	}
	var resp struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/graphql", gql, &resp); err != nil {
		return PullRequest{}, fmt.Errorf("forge: github mark PR #%d ready: %w", number, err)
	}
	if len(resp.Errors) > 0 {
		return PullRequest{}, fmt.Errorf("forge: github mark PR #%d ready: %s", number, resp.Errors[0].Message)
	}
	return c.GetPR(ctx, repo, number)
}

func (c *GitHubClient) MergePR(ctx context.Context, repo string, number int) error {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return err
	}
	if number <= 0 {
		return errors.New("forge: pull request number must be positive")
	}
	pr, err := c.GetPR(ctx, repo, number)
	if err != nil {
		return err
	}
	if pr.Merged {
		return nil
	}
	if pr.Draft {
		if _, err := c.MarkPRReady(ctx, repo, number); err != nil {
			return err
		}
	}
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/merge", owner, name, number)
	if err := c.doJSON(ctx, http.MethodPut, path, map[string]any{"merge_method": "merge"}, nil); err != nil {
		return fmt.Errorf("forge: github merge PR #%d: %w", number, err)
	}
	return nil
}

func (c *GitHubClient) ListPRReviews(ctx context.Context, repo string, number int) ([]PRReview, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return nil, err
	}
	var rawReviews []struct {
		ID          int64     `json:"id"`
		State       string    `json:"state"`
		Body        string    `json:"body"`
		CommitID    string    `json:"commit_id"`
		SubmittedAt time.Time `json:"submitted_at"`
		HTMLURL     string    `json:"html_url"`
		User        *struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews?per_page=100", owner, name, number), nil, &rawReviews); err != nil {
		return nil, fmt.Errorf("forge: github list PR #%d reviews: %w", number, err)
	}

	inlineByReview, err := c.listPRInlineComments(ctx, owner, name, number)
	if err != nil {
		return nil, err
	}

	reviews := make([]PRReview, 0, len(rawReviews))
	for _, r := range rawReviews {
		var author string
		if r.User != nil {
			author = r.User.Login
		}
		reviews = append(reviews, PRReview{
			ID:          r.ID,
			Author:      author,
			State:       normalizeGitHubReviewState(r.State),
			Body:        r.Body,
			CommitID:    r.CommitID,
			SubmittedAt: r.SubmittedAt,
			Dismissed:   strings.EqualFold(r.State, "DISMISSED"),
			Comments:    inlineByReview[r.ID],
			HTMLURL:     r.HTMLURL,
		})
	}
	return reviews, nil
}

func (c *GitHubClient) listPRInlineComments(ctx context.Context, owner, name string, number int) (map[int64][]PRReviewComment, error) {
	var rawComments []struct {
		ID                  int64     `json:"id"`
		PullRequestReviewID int64     `json:"pull_request_review_id"`
		CommitID            string    `json:"commit_id"`
		Path                string    `json:"path"`
		Line                uint64    `json:"line"`
		OriginalLine        uint64    `json:"original_line"`
		DiffHunk            string    `json:"diff_hunk"`
		Body                string    `json:"body"`
		CreatedAt           time.Time `json:"created_at"`
		UpdatedAt           time.Time `json:"updated_at"`
		HTMLURL             string    `json:"html_url"`
		User                *struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls/%d/comments?per_page=100", owner, name, number), nil, &rawComments); err != nil {
		return nil, fmt.Errorf("forge: github list PR #%d inline comments: %w", number, err)
	}
	grouped := make(map[int64][]PRReviewComment)
	for _, cm := range rawComments {
		var author string
		if cm.User != nil {
			author = cm.User.Login
		}
		grouped[cm.PullRequestReviewID] = append(grouped[cm.PullRequestReviewID], PRReviewComment{
			ID:           cm.ID,
			ReviewID:     cm.PullRequestReviewID,
			CommitID:     strings.TrimSpace(cm.CommitID),
			Author:       author,
			Path:         cm.Path,
			Line:         cm.Line,
			OriginalLine: cm.OriginalLine,
			DiffHunk:     cm.DiffHunk,
			Body:         cm.Body,
			CreatedAt:    cm.CreatedAt,
			UpdatedAt:    cm.UpdatedAt,
			HTMLURL:      cm.HTMLURL,
		})
	}
	return grouped, nil
}

// ReplyToReviewComments posts threaded replies directly on GitHub inline PR review
// comment threads via /pulls/{number}/comments/{comment_id}/replies without resolving them.
func (c *GitHubClient) ReplyToReviewComments(ctx context.Context, repo string, number int, replies []ReviewCommentReply) error {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return err
	}
	if number <= 0 {
		return errors.New("forge: pull request number must be positive")
	}
	var errs []error
	for _, r := range replies {
		body := strings.TrimSpace(r.Body)
		if r.CommentID <= 0 || body == "" {
			continue
		}
		endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d/comments/%d/replies",
			url.PathEscape(owner), url.PathEscape(name), number, r.CommentID)
		if err := c.doJSON(ctx, http.MethodPost, endpoint, map[string]string{"body": body}, nil); err != nil {
			errs = append(errs, fmt.Errorf("forge: github reply to comment %d: %w", r.CommentID, err))
		}
	}
	return errors.Join(errs...)
}

func normalizeGitHubReviewState(raw string) ReviewState {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "APPROVED":
		return ReviewStateApproved
	case "CHANGES_REQUESTED":
		return ReviewStateRequestChanges
	case "COMMENTED":
		return ReviewStateComment
	case "DISMISSED":
		return ReviewStateDismissed
	case "PENDING":
		return ReviewStatePending
	default:
		return ReviewState(strings.ToUpper(strings.TrimSpace(raw)))
	}
}

func (c *GitHubClient) SubmitPRReview(ctx context.Context, input SubmitPRReviewInput) (PRReview, error) {
	owner, name, err := splitRepo(input.Repo)
	if err != nil {
		return PRReview{}, err
	}
	if input.Number <= 0 {
		return PRReview{}, errors.New("forge: pull request number must be positive")
	}
	event := input.Event
	if strings.TrimSpace(string(event)) == "" {
		event = ReviewStateComment
	}
	payload := map[string]any{
		"event": string(event),
		"body":  input.Body,
	}
	if cid := strings.TrimSpace(input.CommitID); cid != "" {
		payload["commit_id"] = cid
	}
	if len(input.Comments) > 0 {
		comments := make([]map[string]any, 0, len(input.Comments))
		for _, cm := range input.Comments {
			if strings.TrimSpace(cm.Path) == "" || cm.Line <= 0 || strings.TrimSpace(cm.Body) == "" {
				continue
			}
			comments = append(comments, map[string]any{
				"path": strings.TrimSpace(cm.Path),
				"line": cm.Line,
				"side": "RIGHT",
				"body": cm.Body,
			})
		}
		if len(comments) > 0 {
			payload["comments"] = comments
		}
	}

	var out struct {
		ID          int64     `json:"id"`
		State       string    `json:"state"`
		Body        string    `json:"body"`
		CommitID    string    `json:"commit_id"`
		SubmittedAt time.Time `json:"submitted_at"`
		HTMLURL     string    `json:"html_url"`
		User        *struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", owner, name, input.Number)
	if err := c.doJSON(ctx, http.MethodPost, path, payload, &out); err != nil {
		return PRReview{}, fmt.Errorf("forge: github submit PR #%d review: %w", input.Number, err)
	}
	var author string
	if out.User != nil {
		author = out.User.Login
	}
	return PRReview{
		ID:          out.ID,
		Author:      author,
		State:       normalizeGitHubReviewState(out.State),
		Body:        out.Body,
		CommitID:    out.CommitID,
		SubmittedAt: out.SubmittedAt,
		HTMLURL:     out.HTMLURL,
	}, nil
}

func (c *GitHubClient) ListPRComments(ctx context.Context, repo string, number int) ([]PRComment, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		ID        int64     `json:"id"`
		Body      string    `json:"body"`
		CreatedAt time.Time `json:"created_at"`
		UpdatedAt time.Time `json:"updated_at"`
		HTMLURL   string    `json:"html_url"`
		User      *struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/issues/%d/comments?per_page=100", owner, name, number), nil, &raw); err != nil {
		return nil, fmt.Errorf("forge: github list PR #%d comments: %w", number, err)
	}
	comments := make([]PRComment, 0, len(raw))
	for _, cm := range raw {
		var author string
		if cm.User != nil {
			author = cm.User.Login
		}
		comments = append(comments, PRComment{
			ID:        cm.ID,
			Author:    author,
			Body:      cm.Body,
			CreatedAt: cm.CreatedAt,
			UpdatedAt: cm.UpdatedAt,
			HTMLURL:   cm.HTMLURL,
		})
	}
	return comments, nil
}

func (c *GitHubClient) CreatePRComment(ctx context.Context, repo string, number int, body string) (PRComment, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return PRComment{}, err
	}
	var out struct {
		ID        int64     `json:"id"`
		Body      string    `json:"body"`
		CreatedAt time.Time `json:"created_at"`
		UpdatedAt time.Time `json:"updated_at"`
		HTMLURL   string    `json:"html_url"`
		User      *struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	payload := map[string]string{"body": body}
	if err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, name, number), payload, &out); err != nil {
		return PRComment{}, fmt.Errorf("forge: github create PR #%d comment: %w", number, err)
	}
	var author string
	if out.User != nil {
		author = out.User.Login
	}
	return PRComment{
		ID:        out.ID,
		Author:    author,
		Body:      out.Body,
		CreatedAt: out.CreatedAt,
		UpdatedAt: out.UpdatedAt,
		HTMLURL:   out.HTMLURL,
	}, nil
}

func (c *GitHubClient) GetCIStatus(ctx context.Context, repo, sha string) (CIStatus, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return CIStatus{}, err
	}
	ref := url.PathEscape(strings.TrimSpace(sha))
	var checks struct {
		CheckRuns []struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			HTMLURL    string `json:"html_url"`
			Output     struct {
				Title string `json:"title"`
			} `json:"output"`
		} `json:"check_runs"`
	}
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/commits/%s/check-runs?per_page=100", owner, name, ref), nil, &checks); err != nil {
		return CIStatus{}, fmt.Errorf("forge: github list check runs for %s: %w", sha, err)
	}

	jobs := make([]CheckJob, 0, len(checks.CheckRuns))
	hasFailure := false
	hasPending := false
	for _, cr := range checks.CheckRuns {
		jobs = append(jobs, CheckJob{
			ID:          cr.ID,
			Name:        cr.Name,
			Status:      cr.Status,
			Conclusion:  cr.Conclusion,
			HTMLURL:     cr.HTMLURL,
			Description: cr.Output.Title,
		})
		switch {
		case !strings.EqualFold(cr.Status, "completed"):
			hasPending = true
		case isGitHubFailureConclusion(cr.Conclusion):
			hasFailure = true
		}
	}

	if len(jobs) == 0 {
		return c.getCombinedCommitStatus(ctx, owner, name, sha)
	}
	state := CIStateSuccess
	summary := fmt.Sprintf("%d GitHub check run(s) passed", len(jobs))
	if hasFailure {
		state = CIStateFailure
		summary = "one or more GitHub check runs failed"
	} else if hasPending {
		state = CIStatePending
		summary = "GitHub check runs still in progress"
	}
	return CIStatus{SHA: sha, State: state, Jobs: jobs, Summary: summary}, nil
}

func (c *GitHubClient) getCombinedCommitStatus(ctx context.Context, owner, name, sha string) (CIStatus, error) {
	ref := url.PathEscape(strings.TrimSpace(sha))
	var combined struct {
		State    string `json:"state"`
		Statuses []struct {
			ID          int64  `json:"id"`
			Context     string `json:"context"`
			State       string `json:"state"`
			Description string `json:"description"`
			TargetURL   string `json:"target_url"`
		} `json:"statuses"`
	}
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/commits/%s/status", owner, name, ref), nil, &combined); err != nil {
		return CIStatus{}, fmt.Errorf("forge: github commit status for %s: %w", sha, err)
	}
	jobs := make([]CheckJob, 0, len(combined.Statuses))
	for _, st := range combined.Statuses {
		jobs = append(jobs, CheckJob{
			ID:          st.ID,
			Name:        st.Context,
			Status:      st.State,
			Conclusion:  st.State,
			HTMLURL:     st.TargetURL,
			Description: st.Description,
		})
	}
	if len(jobs) == 0 {
		return CIStatus{SHA: sha, State: CIStatePending, Summary: "waiting for GitHub checks to start"}, nil
	}
	return CIStatus{
		SHA:     sha,
		State:   mapGitHubCommitState(combined.State),
		Jobs:    jobs,
		Summary: fmt.Sprintf("GitHub combined commit status: %s", combined.State),
	}, nil
}

func mapGitHubCommitState(raw string) CIState {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "success":
		return CIStateSuccess
	case "failure":
		return CIStateFailure
	case "error":
		return CIStateError
	default:
		return CIStatePending
	}
}

func isGitHubFailureConclusion(conclusion string) bool {
	switch strings.ToLower(strings.TrimSpace(conclusion)) {
	case "failure", "timed_out", "cancelled", "action_required", "startup_failure":
		return true
	default:
		return false
	}
}

func (c *GitHubClient) WaitForCI(ctx context.Context, repo, sha string, opts WaitCIOptions) (CIStatus, error) {
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = 10 * time.Second
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	for {
		status, err := c.GetCIStatus(ctx, repo, sha)
		if err != nil {
			return status, err
		}
		if status.State != CIStatePending {
			return status, nil
		}
		if time.Now().After(deadline) {
			return status, fmt.Errorf("forge: timed out waiting for GitHub CI on %s", sha)
		}
		select {
		case <-ctx.Done():
			return status, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func (c *GitHubClient) GetFailingJobLogs(ctx context.Context, repo, sha string) (string, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return "", err
	}
	status, err := c.GetCIStatus(ctx, repo, sha)
	if err != nil {
		return "", err
	}
	var sections []string
	for _, job := range status.Jobs {
		if !isGitHubFailureConclusion(job.Conclusion) || job.ID == 0 {
			continue
		}
		body, logErr := c.doRaw(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/actions/jobs/%d/logs", owner, name, job.ID))
		if logErr != nil {
			sections = append(sections, fmt.Sprintf("=== %s (job %d) ===\n(unable to fetch logs: %v)", job.Name, job.ID, logErr))
			continue
		}
		sections = append(sections, fmt.Sprintf("=== %s (job %d) ===\n%s", job.Name, job.ID, strings.TrimSpace(body)))
	}
	return strings.Join(sections, "\n\n"), nil
}

type githubBranchCommit struct {
	SHA    string `json:"sha"`
	Commit struct {
		Message string `json:"message"`
		Author  struct {
			Name string `json:"name"`
		} `json:"author"`
	} `json:"commit"`
}

// ListBranchCommits returns up to limit recent commits on branch in reverse chronological order.
func (c *GitHubClient) ListBranchCommits(ctx context.Context, repo, branch string, limit int) ([]BranchCommit, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 30
	}
	q := url.Values{}
	if trimmed := strings.TrimSpace(branch); trimmed != "" {
		q.Set("sha", trimmed)
	}
	q.Set("per_page", strconv.Itoa(limit))
	path := fmt.Sprintf("/repos/%s/%s/commits?%s", owner, name, q.Encode())

	var raw []githubBranchCommit
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &raw); err != nil {
		return nil, fmt.Errorf("forge: github list branch commits for %s (%s): %w", repo, branch, err)
	}
	out := make([]BranchCommit, 0, len(raw))
	for _, item := range raw {
		sha := strings.TrimSpace(item.SHA)
		if sha == "" {
			continue
		}
		out = append(out, BranchCommit{
			SHA:     sha,
			Message: strings.TrimSpace(item.Commit.Message),
			Author:  strings.TrimSpace(item.Commit.Author.Name),
		})
	}
	return out, nil
}

func (c *GitHubClient) doJSON(ctx context.Context, method, path string, reqBody any, dst any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(encoded)
	}
	token, err := c.tokenSource.Token(ctx)
	if err != nil {
		return fmt.Errorf("resolve github token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubLogBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if dst == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func (c *GitHubClient) doRaw(ctx context.Context, method, path string) (string, error) {
	token, err := c.tokenSource.Token(ctx)
	if err != nil {
		return "", fmt.Errorf("resolve github token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubLogBytes))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return string(raw), nil
}

var _ Provider = (*GitHubClient)(nil)
