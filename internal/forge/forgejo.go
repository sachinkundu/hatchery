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
	defaultPollInterval       = 5 * time.Second
	defaultWaitTimeout        = 20 * time.Minute
	defaultInitialGracePeriod = 20 * time.Second
	defaultMaxLogBytes        = 64 * 1024
	maxAPIResponseBytes       = 4 * 1024 * 1024
	wipTitlePrefix            = "WIP: "
)

// ForgejoConfig configures a Forgejo API v1 Provider client.
type ForgejoConfig struct {
	BaseURL     string
	Token       string
	HTTPClient  *http.Client
	MaxLogBytes int
	Now         func() time.Time
}

// ForgejoClient implements Provider against a Forgejo instance.
type ForgejoClient struct {
	baseURL     string
	token       string
	httpClient  *http.Client
	maxLogBytes int
	now         func() time.Time
}

// NewForgejoClient constructs a Forgejo API client.
func NewForgejoClient(cfg ForgejoConfig) (*ForgejoClient, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, errors.New("forge: base_url is required")
	}
	if _, err := url.ParseRequestURI(base); err != nil {
		return nil, fmt.Errorf("forge: invalid base_url %q: %w", base, err)
	}
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return nil, errors.New("forge: api token is required")
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	maxLog := cfg.MaxLogBytes
	if maxLog <= 0 {
		maxLog = defaultMaxLogBytes
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &ForgejoClient{
		baseURL:     base,
		token:       token,
		httpClient:  httpClient,
		maxLogBytes: maxLog,
		now:         nowFn,
	}, nil
}

type forgejoPR struct {
	Number         int    `json:"number"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	HTMLURL        string `json:"html_url"`
	Draft          bool   `json:"draft"`
	State          string `json:"state"`
	Merged         bool   `json:"merged"`
	MergeCommitSHA string `json:"merge_commit_sha"`
	Head           struct {
		Ref   string `json:"ref"`
		Label string `json:"label"`
		SHA   string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// resolveForgejoHeadBranch extracts the logical head branch name for a Forgejo PR.
// When Forgejo merges a PR and deletes its head branch (default_delete_branch_after_merge),
// it rewrites head.ref to "refs/pull/<N>/head" while preserving the original branch name
// in head.label ("branch" for same-repo PRs, or "owner:branch").
func resolveForgejoHeadBranch(ref, label, repoOwner string) string {
	trimmedRef := strings.TrimSpace(ref)
	if trimmedRef != "" && !strings.HasPrefix(strings.ToLower(trimmedRef), "refs/pull/") {
		return trimmedRef
	}
	trimmedLabel := strings.TrimSpace(label)
	if trimmedLabel == "" {
		return trimmedRef
	}
	prefix, rest, hasOwner := strings.Cut(trimmedLabel, ":")
	if !hasOwner {
		return trimmedLabel
	}
	if repoOwner != "" && strings.EqualFold(strings.TrimSpace(prefix), strings.TrimSpace(repoOwner)) {
		if branch := strings.TrimSpace(rest); branch != "" {
			return branch
		}
	}
	return trimmedRef
}

func (p forgejoPR) toPullRequest() PullRequest {
	return p.toPullRequestForOwner("")
}

func (p forgejoPR) toPullRequestForOwner(repoOwner string) PullRequest {
	return PullRequest{
		Number:         p.Number,
		Title:          p.Title,
		Body:           p.Body,
		HTMLURL:        p.HTMLURL,
		Head:           resolveForgejoHeadBranch(p.Head.Ref, p.Head.Label, repoOwner),
		HeadSHA:        p.Head.SHA,
		MergeCommitSHA: strings.TrimSpace(p.MergeCommitSHA),
		Base:           p.Base.Ref,
		Draft:          p.Draft || hasWIPPrefix(p.Title),
		State:          p.State,
		Merged:         p.Merged,
	}
}

// CreateDraftPR opens a pull request on Forgejo. When input.Draft is true, it
// ensures the Forgejo WIP title prefix is present.
func (c *ForgejoClient) CreateDraftPR(ctx context.Context, input CreatePRInput) (PullRequest, error) {
	owner, name, err := splitRepo(input.Repo)
	if err != nil {
		return PullRequest{}, err
	}
	head := strings.TrimSpace(input.Head)
	base := strings.TrimSpace(input.Base)
	title := strings.TrimSpace(input.Title)
	if head == "" || base == "" || title == "" {
		return PullRequest{}, errors.New("forge: head, base, and title are required")
	}

	if input.Draft && !hasWIPPrefix(title) {
		title = wipTitlePrefix + title
	}

	body := map[string]any{
		"head":  head,
		"base":  base,
		"title": title,
		"body":  input.Body,
	}
	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls", c.baseURL, url.PathEscape(owner), url.PathEscape(name))

	var pr forgejoPR
	if err := c.doJSON(ctx, http.MethodPost, endpoint, body, &pr); err != nil {
		if existing, found, findErr := c.FindOpenPR(ctx, input.Repo, head, base); findErr == nil && found {
			return existing, nil
		}
		return PullRequest{}, fmt.Errorf("forge: create draft PR: %w", err)
	}
	return pr.toPullRequest(), nil
}

// FindOpenPR looks up an already-open pull request matching head -> base on Forgejo.
func (c *ForgejoClient) FindOpenPR(ctx context.Context, repo, head, base string) (PullRequest, bool, error) {
	prs, err := c.findPRsByState(ctx, repo, head, base, "open")
	if err != nil {
		return PullRequest{}, false, err
	}
	if len(prs) == 0 {
		return PullRequest{}, false, nil
	}
	return prs[0], true, nil
}

// FindPRsForBranch returns all Forgejo pull requests matching head -> base across
// all states (open, merged, closed), ordered newest first (highest PR number first).
func (c *ForgejoClient) FindPRsForBranch(ctx context.Context, repo, head, base string) ([]PullRequest, error) {
	return c.findPRsByState(ctx, repo, head, base, "all")
}

func (c *ForgejoClient) findPRsByState(ctx context.Context, repo, head, base, state string) ([]PullRequest, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return nil, err
	}
	wantHead := strings.TrimSpace(head)
	wantBase := strings.TrimSpace(base)
	if wantHead == "" || wantBase == "" {
		return nil, errors.New("forge: head and base are required")
	}
	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls?state=%s&limit=50", c.baseURL, url.PathEscape(owner), url.PathEscape(name), url.QueryEscape(state))
	var items []forgejoPR
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &items); err != nil {
		return nil, fmt.Errorf("forge: list %s PRs: %w", state, err)
	}
	var matches []PullRequest
	for _, item := range items {
		headBranch := resolveForgejoHeadBranch(item.Head.Ref, item.Head.Label, owner)
		if strings.EqualFold(headBranch, wantHead) &&
			strings.EqualFold(strings.TrimSpace(item.Base.Ref), wantBase) {
			matches = append(matches, item.toPullRequestForOwner(owner))
		}
	}
	slices.SortFunc(matches, func(a, b PullRequest) int {
		return cmp.Compare(b.Number, a.Number)
	})
	return matches, nil
}

// GetPR fetches the current pull request metadata from Forgejo.
func (c *ForgejoClient) GetPR(ctx context.Context, repo string, number int) (PullRequest, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return PullRequest{}, err
	}
	if number <= 0 {
		return PullRequest{}, errors.New("forge: pull request number must be positive")
	}

	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls/%d", c.baseURL, url.PathEscape(owner), url.PathEscape(name), number)
	var current forgejoPR
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &current); err != nil {
		return PullRequest{}, fmt.Errorf("forge: fetch PR #%d: %w", number, err)
	}
	return current.toPullRequestForOwner(owner), nil
}

// UpdatePRBody updates the Markdown description of an existing Forgejo pull request.
func (c *ForgejoClient) UpdatePRBody(ctx context.Context, repo string, number int, body string) (PullRequest, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return PullRequest{}, err
	}
	if number <= 0 {
		return PullRequest{}, errors.New("forge: pull request number must be positive")
	}

	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls/%d", c.baseURL, url.PathEscape(owner), url.PathEscape(name), number)
	var updated forgejoPR
	if err := c.doJSON(ctx, http.MethodPatch, endpoint, map[string]any{"body": body}, &updated); err != nil {
		return PullRequest{}, fmt.Errorf("forge: update PR #%d body: %w", number, err)
	}
	return updated.toPullRequest(), nil
}

// UpdatePR updates the title and Markdown description of an existing Forgejo pull request.
func (c *ForgejoClient) UpdatePR(ctx context.Context, repo string, number int, title, body string) (PullRequest, error) {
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
	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls/%d", c.baseURL, url.PathEscape(owner), url.PathEscape(name), number)
	var updated forgejoPR
	if err := c.doJSON(ctx, http.MethodPatch, endpoint, payload, &updated); err != nil {
		return PullRequest{}, fmt.Errorf("forge: update PR #%d: %w", number, err)
	}
	return updated.toPullRequest(), nil
}

// RequestPRReviewers requests review from the specified Forgejo usernames on a pull request.
func (c *ForgejoClient) RequestPRReviewers(ctx context.Context, repo string, number int, reviewers []string) error {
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
	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls/%d/requested_reviewers", c.baseURL, url.PathEscape(owner), url.PathEscape(name), number)
	if err := c.doJSON(ctx, http.MethodPost, endpoint, map[string]any{"reviewers": cleaned}, nil); err != nil {
		return fmt.Errorf("forge: request reviewers on PR #%d: %w", number, err)
	}
	return nil
}

func normalizeReviewers(reviewers []string) []string {
	seen := make(map[string]bool, len(reviewers))
	out := make([]string, 0, len(reviewers))
	for _, r := range reviewers {
		trimmed := strings.TrimSpace(r)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, trimmed)
	}
	return out
}

// MarkPRReady transitions a Forgejo draft pull request to ready for review by removing its WIP prefix.
func (c *ForgejoClient) MarkPRReady(ctx context.Context, repo string, number int) (PullRequest, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return PullRequest{}, err
	}
	if number <= 0 {
		return PullRequest{}, errors.New("forge: pull request number must be positive")
	}

	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls/%d", c.baseURL, url.PathEscape(owner), url.PathEscape(name), number)
	var current forgejoPR
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &current); err != nil {
		return PullRequest{}, fmt.Errorf("forge: fetch PR #%d: %w", number, err)
	}

	cleanTitle := stripWIPPrefix(current.Title)
	if !current.Draft && cleanTitle == current.Title {
		return current.toPullRequestForOwner(owner), nil
	}

	var updated forgejoPR
	if err := c.doJSON(ctx, http.MethodPatch, endpoint, map[string]any{"title": cleanTitle}, &updated); err != nil {
		return PullRequest{}, fmt.Errorf("forge: mark PR #%d ready: %w", number, err)
	}
	return updated.toPullRequest(), nil
}

// MergePR merges an open pull request on Forgejo. It is idempotent if the PR is already merged.
func (c *ForgejoClient) MergePR(ctx context.Context, repo string, number int) error {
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

	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls/%d/merge", c.baseURL, url.PathEscape(owner), url.PathEscape(name), number)
	if err := c.doJSON(ctx, http.MethodPost, endpoint, map[string]any{"Do": "merge"}, nil); err != nil {
		return fmt.Errorf("forge: merge PR #%d: %w", number, err)
	}
	return nil
}

type forgejoUser struct {
	Login string `json:"login"`
}

type forgejoPRReview struct {
	ID            int64        `json:"id"`
	User          *forgejoUser `json:"user,omitempty"`
	State         string       `json:"state"`
	Body          string       `json:"body"`
	CommitID      string       `json:"commit_id"`
	CommentsCount int64        `json:"comments_count"`
	Dismissed     bool         `json:"dismissed"`
	Stale         bool         `json:"stale"`
	SubmittedAt   time.Time    `json:"submitted_at"`
	HTMLURL       string       `json:"html_url"`
}

type forgejoPRReviewComment struct {
	ID               int64        `json:"id"`
	ReviewID         int64        `json:"pull_request_review_id"`
	CommitID         string       `json:"commit_id"`
	User             *forgejoUser `json:"user,omitempty"`
	Path             string       `json:"path"`
	Position         uint64       `json:"position"`
	OriginalPosition uint64       `json:"original_position"`
	DiffHunk         string       `json:"diff_hunk"`
	Body             string       `json:"body"`
	CreatedAt        time.Time    `json:"created_at"`
	UpdatedAt        time.Time    `json:"updated_at"`
	HTMLURL          string       `json:"html_url"`
}

type forgejoIssueComment struct {
	ID        int64        `json:"id"`
	User      *forgejoUser `json:"user,omitempty"`
	Body      string       `json:"body"`
	CreatedAt time.Time    `json:"created_at"`
	UpdatedAt time.Time    `json:"updated_at"`
	HTMLURL   string       `json:"html_url"`
}

func normalizeReviewState(raw string) ReviewState {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "APPROVED":
		return ReviewStateApproved
	case "REQUEST_CHANGES", "CHANGES_REQUESTED":
		return ReviewStateRequestChanges
	case "COMMENT", "COMMENTED":
		return ReviewStateComment
	case "PENDING":
		return ReviewStatePending
	case "DISMISSED":
		return ReviewStateDismissed
	default:
		return ReviewState(strings.ToUpper(strings.TrimSpace(raw)))
	}
}

func forgejoLogin(u *forgejoUser) string {
	if u == nil {
		return ""
	}
	return strings.TrimSpace(u.Login)
}

// ListPRReviews lists all formal reviews on a pull request and attaches any inline diff comments.
func (c *ForgejoClient) ListPRReviews(ctx context.Context, repo string, number int) ([]PRReview, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return nil, err
	}
	if number <= 0 {
		return nil, errors.New("forge: pull request number must be positive")
	}

	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls/%d/reviews", c.baseURL, url.PathEscape(owner), url.PathEscape(name), number)
	var rawReviews []forgejoPRReview
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &rawReviews); err != nil {
		return nil, fmt.Errorf("forge: list reviews for PR #%d: %w", number, err)
	}

	reviews := make([]PRReview, 0, len(rawReviews))
	for _, rr := range rawReviews {
		state := normalizeReviewState(rr.State)
		review := PRReview{
			ID:          rr.ID,
			Author:      forgejoLogin(rr.User),
			State:       state,
			Body:        rr.Body,
			CommitID:    rr.CommitID,
			SubmittedAt: rr.SubmittedAt,
			Dismissed:   rr.Dismissed,
			Stale:       rr.Stale,
			HTMLURL:     rr.HTMLURL,
		}
		if rr.CommentsCount > 0 && !rr.Dismissed && state != ReviewStatePending {
			inline, err := c.listReviewComments(ctx, owner, name, number, rr.ID, rr.CommitID)
			if err != nil {
				return nil, err
			}
			review.Comments = inline
		}
		reviews = append(reviews, review)
	}
	return reviews, nil
}

func (c *ForgejoClient) listReviewComments(ctx context.Context, owner, name string, number int, reviewID int64, fallbackCommitID string) ([]PRReviewComment, error) {
	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls/%d/reviews/%s/comments",
		c.baseURL, url.PathEscape(owner), url.PathEscape(name), number, strconv.FormatInt(reviewID, 10))
	var raw []forgejoPRReviewComment
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &raw); err != nil {
		return nil, fmt.Errorf("forge: list inline comments for PR #%d review %d: %w", number, reviewID, err)
	}
	out := make([]PRReviewComment, 0, len(raw))
	for _, rc := range raw {
		commitID := strings.TrimSpace(rc.CommitID)
		if commitID == "" {
			commitID = strings.TrimSpace(fallbackCommitID)
		}
		out = append(out, PRReviewComment{
			ID:           rc.ID,
			ReviewID:     rc.ReviewID,
			CommitID:     commitID,
			Author:       forgejoLogin(rc.User),
			Path:         rc.Path,
			Line:         rc.Position,
			OriginalLine: rc.OriginalPosition,
			DiffHunk:     rc.DiffHunk,
			Body:         rc.Body,
			CreatedAt:    rc.CreatedAt,
			UpdatedAt:    rc.UpdatedAt,
			HTMLURL:      rc.HTMLURL,
		})
	}
	return out, nil
}

// ReplyToReviewComments posts threaded replies directly on existing Forgejo inline review comment
// threads (grouped by commit_id) without resolving any thread.
func (c *ForgejoClient) ReplyToReviewComments(ctx context.Context, repo string, number int, replies []ReviewCommentReply) error {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return err
	}
	if number <= 0 {
		return errors.New("forge: pull request number must be positive")
	}
	groups := groupReviewRepliesByCommit(replies)
	if len(groups) == 0 {
		return nil
	}
	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls/%d/reviews",
		c.baseURL, url.PathEscape(owner), url.PathEscape(name), number)
	var errs []error
	for _, g := range groups {
		if err := c.postForgejoReplyBatch(ctx, endpoint, g.commitID, g.comments); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type forgejoReplyGroup struct {
	commitID string
	comments []map[string]any
}

func groupReviewRepliesByCommit(replies []ReviewCommentReply) []forgejoReplyGroup {
	var groups []forgejoReplyGroup
	idxByCommit := make(map[string]int)
	for _, r := range replies {
		item, ok := buildForgejoInlineReplyItem(r)
		if !ok {
			continue
		}
		cid := strings.TrimSpace(r.CommitID)
		if idx, exists := idxByCommit[cid]; exists {
			groups[idx].comments = append(groups[idx].comments, item)
			continue
		}
		idxByCommit[cid] = len(groups)
		groups = append(groups, forgejoReplyGroup{commitID: cid, comments: []map[string]any{item}})
	}
	return groups
}

func buildForgejoInlineReplyItem(r ReviewCommentReply) (map[string]any, bool) {
	p := strings.TrimSpace(r.Path)
	body := strings.TrimSpace(r.Body)
	if p == "" || body == "" || (r.Line == 0 && r.OldLine == 0) {
		return nil, false
	}
	item := map[string]any{
		"path": p,
		"body": body,
	}
	if r.Line > 0 {
		item["new_position"] = r.Line
	} else {
		item["old_position"] = r.OldLine
	}
	return item, true
}

func (c *ForgejoClient) postForgejoReplyBatch(ctx context.Context, endpoint, commitID string, comments []map[string]any) error {
	payload := map[string]any{
		"event":    string(ReviewStateComment),
		"body":     "",
		"comments": comments,
	}
	if commitID != "" {
		payload["commit_id"] = commitID
	}
	var rr forgejoPRReview
	if err := c.doJSON(ctx, http.MethodPost, endpoint, payload, &rr); err == nil {
		return nil
	} else if len(comments) == 1 {
		return fmt.Errorf("forge: reply inline comment: %w", err)
	}
	var errs []error
	for _, cm := range comments {
		single := map[string]any{
			"event":    string(ReviewStateComment),
			"body":     "",
			"comments": []map[string]any{cm},
		}
		if commitID != "" {
			single["commit_id"] = commitID
		}
		var singleResp forgejoPRReview
		if err := c.doJSON(ctx, http.MethodPost, endpoint, single, &singleResp); err != nil {
			errs = append(errs, fmt.Errorf("forge: reply inline comment on %v: %w", cm["path"], err))
		}
	}
	return errors.Join(errs...)
}

// SubmitPRReview posts a formal review (with optional inline file/line diff comments) on a Forgejo pull request.
func (c *ForgejoClient) SubmitPRReview(ctx context.Context, input SubmitPRReviewInput) (PRReview, error) {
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
				"path":         strings.TrimSpace(cm.Path),
				"new_position": cm.Line,
				"body":         cm.Body,
			})
		}
		if len(comments) > 0 {
			payload["comments"] = comments
		}
	}

	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls/%d/reviews",
		c.baseURL, url.PathEscape(owner), url.PathEscape(name), input.Number)
	var rr forgejoPRReview
	if err := c.doJSON(ctx, http.MethodPost, endpoint, payload, &rr); err != nil {
		return PRReview{}, fmt.Errorf("forge: submit review for PR #%d: %w", input.Number, err)
	}
	return PRReview{
		ID:          rr.ID,
		Author:      forgejoLogin(rr.User),
		State:       normalizeReviewState(rr.State),
		Body:        rr.Body,
		CommitID:    rr.CommitID,
		SubmittedAt: rr.SubmittedAt,
		HTMLURL:     rr.HTMLURL,
	}, nil
}

// ListPRComments lists general conversation comments on a pull request.
func (c *ForgejoClient) ListPRComments(ctx context.Context, repo string, number int) ([]PRComment, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return nil, err
	}
	if number <= 0 {
		return nil, errors.New("forge: pull request number must be positive")
	}

	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/issues/%d/comments", c.baseURL, url.PathEscape(owner), url.PathEscape(name), number)
	var raw []forgejoIssueComment
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &raw); err != nil {
		return nil, fmt.Errorf("forge: list comments for PR #%d: %w", number, err)
	}

	out := make([]PRComment, 0, len(raw))
	for _, rc := range raw {
		out = append(out, PRComment{
			ID:        rc.ID,
			Author:    forgejoLogin(rc.User),
			Body:      rc.Body,
			CreatedAt: rc.CreatedAt,
			UpdatedAt: rc.UpdatedAt,
			HTMLURL:   rc.HTMLURL,
		})
	}
	return out, nil
}

// CreatePRComment posts a general conversation comment on a pull request.
func (c *ForgejoClient) CreatePRComment(ctx context.Context, repo string, number int, body string) (PRComment, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return PRComment{}, err
	}
	if number <= 0 {
		return PRComment{}, errors.New("forge: pull request number must be positive")
	}
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return PRComment{}, errors.New("forge: comment body is required")
	}

	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/issues/%d/comments", c.baseURL, url.PathEscape(owner), url.PathEscape(name), number)
	var created forgejoIssueComment
	if err := c.doJSON(ctx, http.MethodPost, endpoint, map[string]any{"body": trimmed}, &created); err != nil {
		return PRComment{}, fmt.Errorf("forge: create comment on PR #%d: %w", number, err)
	}
	return PRComment{
		ID:        created.ID,
		Author:    forgejoLogin(created.User),
		Body:      created.Body,
		CreatedAt: created.CreatedAt,
		UpdatedAt: created.UpdatedAt,
		HTMLURL:   created.HTMLURL,
	}, nil
}

type forgejoCombinedStatus struct {
	State    string `json:"state"`
	SHA      string `json:"sha"`
	Statuses []struct {
		ID          int64  `json:"id"`
		Context     string `json:"context"`
		Status      string `json:"status"`
		TargetURL   string `json:"target_url"`
		Description string `json:"description"`
	} `json:"statuses"`
}

type forgejoActionsRun struct {
	ID        int64  `json:"id"`
	Title     string `json:"title"`
	Status    string `json:"status"`
	CommitSHA string `json:"commit_sha"`
	HeadSHA   string `json:"head_sha"`
	HTMLURL   string `json:"html_url"`
}

func (r forgejoActionsRun) sha() string {
	if r.CommitSHA != "" {
		return r.CommitSHA
	}
	return r.HeadSHA
}

type forgejoActionsRunsResponse struct {
	WorkflowRuns []forgejoActionsRun `json:"workflow_runs"`
}

type forgejoActionsJob struct {
	ID      int64  `json:"id"`
	RunID   int64  `json:"run_id"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	HTMLURL string `json:"html_url"`
}

// GetCIStatus inspects Forgejo commit statuses and Actions jobs for sha.
func (c *ForgejoClient) GetCIStatus(ctx context.Context, repo, sha string) (CIStatus, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return CIStatus{}, err
	}
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return CIStatus{}, errors.New("forge: commit sha is required")
	}

	statusURL := fmt.Sprintf("%s/api/v1/repos/%s/%s/commits/%s/status", c.baseURL, url.PathEscape(owner), url.PathEscape(name), url.PathEscape(sha))
	var combined forgejoCombinedStatus
	if err := c.doJSON(ctx, http.MethodGet, statusURL, nil, &combined); err != nil {
		return CIStatus{}, fmt.Errorf("forge: get commit status: %w", err)
	}

	jobs, _ := c.listActionsJobsForSHA(ctx, owner, name, sha)
	return aggregateCIStatus(sha, combined, jobs), nil
}

// WaitForCI polls GetCIStatus until CI reaches a terminal state (success, failure, error) or times out.
func (c *ForgejoClient) WaitForCI(ctx context.Context, repo, sha string, opts WaitCIOptions) (CIStatus, error) {
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultWaitTimeout
	}
	grace := opts.InitialGracePeriod
	if grace <= 0 {
		grace = defaultInitialGracePeriod
	}

	start := c.now()
	deadline := start.Add(timeout)

	for {
		status, err := c.GetCIStatus(ctx, repo, sha)
		if err != nil {
			return CIStatus{}, err
		}
		if status.State != CIStatePending {
			return status, nil
		}
		if len(status.Jobs) == 0 && c.now().Sub(start) > grace && status.Summary == "no checks reported" {
			return status, fmt.Errorf("forge: no CI checks reported for %s after %s", shortSHA(sha), grace)
		}
		if !c.now().Before(deadline) {
			return status, fmt.Errorf("forge: timed out waiting for CI on %s after %s", shortSHA(sha), timeout)
		}

		timer := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return CIStatus{}, ctx.Err()
		case <-timer.C:
		}
	}
}

// GetFailingJobLogs fetches stdout logs for failing Forgejo Actions jobs (falling back to commit status descriptions).
func (c *ForgejoClient) GetFailingJobLogs(ctx context.Context, repo, sha string) (string, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return "", err
	}
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return "", errors.New("forge: commit sha is required")
	}

	jobs, err := c.listActionsJobsForSHA(ctx, owner, name, sha)
	if err != nil {
		return "", err
	}

	var sections []string
	for _, job := range jobs {
		if !isFailureState(job.Status) {
			continue
		}
		jobLog, logErr := c.fetchJobLog(ctx, owner, name, job.ID)
		if logErr != nil {
			sections = append(sections, fmt.Sprintf("=== Job %s (#%d) [%s] ===\n(unable to fetch log: %v)", job.Name, job.ID, job.Status, logErr))
			continue
		}
		sections = append(sections, fmt.Sprintf("=== Job %s (#%d) [%s] ===\n%s", job.Name, job.ID, job.Status, strings.TrimSpace(jobLog)))
	}

	if len(sections) == 0 {
		status, statusErr := c.GetCIStatus(ctx, repo, sha)
		if statusErr != nil {
			return "", statusErr
		}
		for _, job := range status.Jobs {
			if isFailureState(job.Status) {
				sections = append(sections, fmt.Sprintf("=== Check %s [%s] ===\n%s", job.Name, job.Status, job.Description))
			}
		}
	}

	combined := strings.Join(sections, "\n\n")
	return tailTruncate(combined, c.maxLogBytes), nil
}

func (c *ForgejoClient) listActionsJobsForSHA(ctx context.Context, owner, name, sha string) ([]forgejoActionsJob, error) {
	runsURL := fmt.Sprintf("%s/api/v1/repos/%s/%s/actions/runs?limit=50", c.baseURL, url.PathEscape(owner), url.PathEscape(name))
	var runsResp forgejoActionsRunsResponse
	if err := c.doJSON(ctx, http.MethodGet, runsURL, nil, &runsResp); err != nil {
		return nil, fmt.Errorf("forge: list actions runs: %w", err)
	}

	var jobs []forgejoActionsJob
	for _, run := range runsResp.WorkflowRuns {
		runSHA := run.sha()
		if !matchesSHA(runSHA, sha) {
			continue
		}
		jobsURL := fmt.Sprintf("%s/api/v1/repos/%s/%s/actions/runs/%s/jobs",
			c.baseURL, url.PathEscape(owner), url.PathEscape(name), strconv.FormatInt(run.ID, 10))
		var runJobs []forgejoActionsJob
		if err := c.doJSON(ctx, http.MethodGet, jobsURL, nil, &runJobs); err != nil {
			return nil, fmt.Errorf("forge: list jobs for run %d: %w", run.ID, err)
		}
		jobs = append(jobs, runJobs...)
	}
	return jobs, nil
}

func (c *ForgejoClient) fetchJobLog(ctx context.Context, owner, name string, jobID int64) (string, error) {
	logURL := fmt.Sprintf("%s/api/v1/repos/%s/%s/actions/jobs/%s/logs",
		c.baseURL, url.PathEscape(owner), url.PathEscape(name), strconv.FormatInt(jobID, 10))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, logURL, http.NoBody)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "text/plain, */*")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return string(body), nil
}

type forgejoBranchCommit struct {
	SHA    string `json:"sha"`
	Commit struct {
		Message string `json:"message"`
		Author  struct {
			Name string `json:"name"`
		} `json:"author"`
	} `json:"commit"`
}

// ListBranchCommits returns up to limit recent commits on branch in reverse chronological order.
func (c *ForgejoClient) ListBranchCommits(ctx context.Context, repo, branch string, limit int) ([]BranchCommit, error) {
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
	q.Set("limit", strconv.Itoa(limit))
	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/commits?%s",
		c.baseURL, url.PathEscape(owner), url.PathEscape(name), q.Encode())

	var raw []forgejoBranchCommit
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &raw); err != nil {
		return nil, fmt.Errorf("forge: list branch commits for %s (%s): %w", repo, branch, err)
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

func (c *ForgejoClient) doJSON(ctx context.Context, method, endpoint string, reqBody, out any) error {
	var bodyReader io.Reader = http.NoBody
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawResp)))
	}
	if out != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		if err := json.Unmarshal(rawResp, out); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

func aggregateCIStatus(sha string, combined forgejoCombinedStatus, actionsJobs []forgejoActionsJob) CIStatus {
	jobs := make([]CheckJob, 0, len(actionsJobs)+len(combined.Statuses))
	var hasPending, hasFailure, hasSuccess bool

	for _, aj := range actionsJobs {
		jobs = append(jobs, CheckJob{
			ID:      aj.ID,
			Name:    aj.Name,
			Status:  aj.Status,
			HTMLURL: aj.HTMLURL,
		})
		switch {
		case isPendingState(aj.Status):
			hasPending = true
		case isFailureState(aj.Status):
			hasFailure = true
		case isSuccessState(aj.Status):
			hasSuccess = true
		}
	}

	for _, st := range combined.Statuses {
		jobs = append(jobs, CheckJob{
			ID:          st.ID,
			Name:        st.Context,
			Status:      st.Status,
			HTMLURL:     st.TargetURL,
			Description: st.Description,
		})
		switch {
		case isPendingState(st.Status):
			hasPending = true
		case isFailureState(st.Status):
			hasFailure = true
		case isSuccessState(st.Status):
			hasSuccess = true
		}
	}

	switch {
	case len(jobs) == 0:
		return CIStatus{SHA: sha, State: CIStatePending, Summary: "no checks reported"}
	case hasPending:
		return CIStatus{SHA: sha, State: CIStatePending, Jobs: jobs, Summary: "checks in progress"}
	case hasFailure:
		return CIStatus{SHA: sha, State: CIStateFailure, Jobs: jobs, Summary: "one or more checks failed"}
	case hasSuccess:
		return CIStatus{SHA: sha, State: CIStateSuccess, Jobs: jobs, Summary: "all checks passed"}
	default:
		return CIStatus{SHA: sha, State: CIStateError, Jobs: jobs, Summary: "unknown check state"}
	}
}

func isPendingState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "pending", "waiting", "running", "queued", "in_progress", "blocked":
		return true
	default:
		return false
	}
}

func isFailureState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "failure", "failed", "error", "cancelled", "canceled", "timed_out":
		return true
	default:
		return false
	}
}

func isSuccessState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "success", "passed", "skipped":
		return true
	default:
		return false
	}
}

func splitRepo(repo string) (string, string, error) {
	parts := strings.Split(strings.Trim(strings.TrimSpace(repo), "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("forge: repo %q must be in owner/name format", repo)
	}
	return parts[0], strings.TrimSuffix(parts[1], ".git"), nil
}

func hasWIPPrefix(title string) bool {
	lower := strings.ToLower(strings.TrimSpace(title))
	return strings.HasPrefix(lower, "wip:") || strings.HasPrefix(lower, "[wip]") || strings.HasPrefix(lower, "draft:")
}

func stripWIPPrefix(title string) string {
	trimmed := strings.TrimSpace(title)
	for _, prefix := range []string{"WIP:", "wip:", "[WIP]", "[wip]", "Draft:", "draft:"} {
		if after, ok := strings.CutPrefix(trimmed, prefix); ok {
			return strings.TrimSpace(after)
		}
	}
	return trimmed
}

func tailTruncate(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	return "...(truncated)...\n" + s[len(s)-maxBytes:]
}

func matchesSHA(fullSHA, query string) bool {
	if strings.EqualFold(fullSHA, query) {
		return true
	}
	return len(query) >= 7 && strings.HasPrefix(strings.ToLower(fullSHA), strings.ToLower(query))
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
