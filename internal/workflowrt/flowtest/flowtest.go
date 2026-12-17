package flowtest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatchet-dev/hatchet/pkg/client/create" //nolint:staticcheck // required to implement hatchet.Context.ParentOutput
	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/cockpit"
	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/prompts"
)

func MustTestPrompts(t *testing.T) prompts.Store {
	t.Helper()
	dir := "prompts"
	if cwd, err := os.Getwd(); err == nil {
		for cur := cwd; ; cur = filepath.Dir(cur) {
			cand := filepath.Join(cur, "prompts")
			if info, statErr := os.Stat(filepath.Join(cand, "proposer.tmpl")); statErr == nil && !info.IsDir() {
				dir = cand
				break
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
		}
	}
	store, err := prompts.NewDirRenderer(dir)
	if err != nil {
		t.Fatalf("load test prompts: %v", err)
	}
	return store
}

type RecordedSandboxCall struct {
	Stage string
	Cycle int
	Req   microvm.Request
}

type RecordedEnsureImageCall struct {
	WorkspaceJobID string
	Repo           string
	Dockerfile     string
}

type FakeSandboxRunner struct {
	Calls       []RecordedSandboxCall
	RunFn       func(call RecordedSandboxCall) (microvm.Result, error)
	EnsureCalls []RecordedEnsureImageCall
	EnsureFn    func(workspaceJobID, repo, dockerfile string) (string, error)
	Logs        map[string]string
}

func (f *FakeSandboxRunner) RunStep(_ hatchet.Context, stage string, cycle int, req microvm.Request) (microvm.Result, error) {
	call := RecordedSandboxCall{Stage: stage, Cycle: cycle, Req: req}
	f.Calls = append(f.Calls, call)
	if f.RunFn != nil {
		return f.RunFn(call)
	}
	return microvm.Result{
		ID:    fmt.Sprintf("job-%s-%d", stage, cycle),
		State: "completed",
	}, nil
}

func (f *FakeSandboxRunner) EnsureImage(_ context.Context, workspaceJobID, repo, dockerfile string) (string, error) {
	f.EnsureCalls = append(f.EnsureCalls, RecordedEnsureImageCall{
		WorkspaceJobID: workspaceJobID,
		Repo:           repo,
		Dockerfile:     dockerfile,
	})
	if f.EnsureFn != nil {
		return f.EnsureFn(workspaceJobID, repo, dockerfile)
	}
	return "", nil
}

func (f *FakeSandboxRunner) ReadLog(_ context.Context, jobID, name string) (string, error) {
	if f.Logs != nil {
		if body, ok := f.Logs[jobID+"/"+name]; ok {
			return body, nil
		}
	}
	return "", errors.New("log not found")
}

type RecordedLinearMove struct {
	IssueID string
	State   string
	Comment linear.CommentInput
}

type RecordedEnsureState struct {
	TeamID    string
	StateName string
	StateType string
}

type FakeLinearUpload struct {
	Data        []byte
	ContentType string
	Err         error
}

type FakeLinearClient struct {
	Issue             linear.Issue
	IssueContext      *linear.IssueContext
	IssuesByID        map[string]linear.Issue
	IssueContextsByID map[string]linear.IssueContext
	GetErr            error
	GetErrByID        map[string]error
	GetCalls          int
	MoveErr           error
	MoveErrByID       map[string]error
	Moves             []RecordedLinearMove

	Uploads          map[string]FakeLinearUpload
	DownloadUploadFn func(ctx context.Context, rawURL string, maxBytes int64) ([]byte, string, error)
	DownloadedURLs   []string

	ProjectIssuesFn func(filter linear.ListProjectIssuesFilter) ([]linear.Issue, error)
	ListFilters     []linear.ListProjectIssuesFilter

	CommentsByIssue      map[string][]linear.Comment
	ListCommentsErr      error
	CommentQueries       []string
	CreatedComments      []linear.CommentInput
	CreateCommentErr     error
	CreateCommentErrByID map[string]error

	ProjectTargets map[string]linear.ProjectTarget
	ResolveProjErr error
	ResolvedProjs  []string

	EnsuredStates  []RecordedEnsureState
	EnsureStateErr error

	CreatedIssues []linear.CreateIssueInput
	CreateFn      func(idx int, in linear.CreateIssueInput) (linear.Issue, error)
	CreateErr     error
}

func lookupByID[T any](m map[string]T, id string) (T, bool) {
	var zero T
	if len(m) == 0 {
		return zero, false
	}
	if v, ok := m[id]; ok {
		return v, true
	}
	if v, ok := m[strings.ToUpper(strings.TrimSpace(id))]; ok {
		return v, true
	}
	return zero, false
}

func (f *FakeLinearClient) GetIssue(_ context.Context, idOrIdentifier string) (linear.Issue, error) {
	f.GetCalls++
	if err, ok := lookupByID(f.GetErrByID, idOrIdentifier); ok && err != nil {
		return linear.Issue{}, err
	}
	if f.GetErr != nil {
		return linear.Issue{}, f.GetErr
	}
	if iss, ok := lookupByID(f.IssuesByID, idOrIdentifier); ok {
		if iss.Identifier == "" {
			iss.Identifier = idOrIdentifier
		}
		return iss, nil
	}
	if ic, ok := lookupByID(f.IssueContextsByID, idOrIdentifier); ok {
		iss := ic.Issue
		if iss.Identifier == "" {
			iss.Identifier = idOrIdentifier
		}
		return iss, nil
	}
	if f.Issue.Identifier == "" {
		f.Issue.Identifier = idOrIdentifier
	}
	return f.Issue, nil
}

func (f *FakeLinearClient) GetIssueContext(ctx context.Context, idOrIdentifier string) (linear.IssueContext, error) {
	if err, ok := lookupByID(f.GetErrByID, idOrIdentifier); ok && err != nil {
		f.GetCalls++
		return linear.IssueContext{}, err
	}
	if ic, ok := lookupByID(f.IssueContextsByID, idOrIdentifier); ok {
		f.GetCalls++
		if f.GetErr != nil {
			return linear.IssueContext{}, f.GetErr
		}
		if ic.Issue.Identifier == "" {
			ic.Issue.Identifier = idOrIdentifier
		}
		return ic, nil
	}
	if iss, ok := lookupByID(f.IssuesByID, idOrIdentifier); ok {
		f.GetCalls++
		if f.GetErr != nil {
			return linear.IssueContext{}, f.GetErr
		}
		if iss.Identifier == "" {
			iss.Identifier = idOrIdentifier
		}
		return linear.IssueContext{Issue: iss}, nil
	}
	if f.IssueContext != nil {
		f.GetCalls++
		if f.GetErr != nil {
			return linear.IssueContext{}, f.GetErr
		}
		ic := *f.IssueContext
		if ic.Issue.Identifier == "" {
			ic.Issue.Identifier = idOrIdentifier
		}
		return ic, nil
	}
	issue, err := f.GetIssue(ctx, idOrIdentifier)
	if err != nil {
		return linear.IssueContext{}, err
	}
	return linear.IssueContext{Issue: issue}, nil
}

func (f *FakeLinearClient) DownloadUpload(ctx context.Context, rawURL string, maxBytes int64) ([]byte, string, error) {
	f.DownloadedURLs = append(f.DownloadedURLs, rawURL)
	if f.DownloadUploadFn != nil {
		return f.DownloadUploadFn(ctx, rawURL, maxBytes)
	}
	up, ok := f.Uploads[rawURL]
	if !ok {
		return nil, "", fmt.Errorf("linear: upload %q not found", rawURL)
	}
	if up.Err != nil {
		return nil, "", up.Err
	}
	if maxBytes > 0 && int64(len(up.Data)) > maxBytes {
		return nil, "", fmt.Errorf("%w (%d byte limit)", linear.ErrUploadTooLarge, maxBytes)
	}
	return append([]byte(nil), up.Data...), up.ContentType, nil
}

func (f *FakeLinearClient) MoveAndComment(_ context.Context, issueIDOrIdentifier, stateName string, comment linear.CommentInput) error {
	if err, ok := lookupByID(f.MoveErrByID, issueIDOrIdentifier); ok && err != nil {
		return err
	}
	if f.MoveErr != nil {
		return f.MoveErr
	}
	f.Moves = append(f.Moves, RecordedLinearMove{
		IssueID: issueIDOrIdentifier,
		State:   stateName,
		Comment: comment,
	})
	return nil
}

func (f *FakeLinearClient) ListProjectIssues(_ context.Context, filter linear.ListProjectIssuesFilter) ([]linear.Issue, error) {
	f.ListFilters = append(f.ListFilters, filter)
	if f.ProjectIssuesFn != nil {
		return f.ProjectIssuesFn(filter)
	}
	return nil, nil
}

func (f *FakeLinearClient) ListIssueComments(_ context.Context, issueIDOrIdentifier string) ([]linear.Comment, error) {
	f.CommentQueries = append(f.CommentQueries, issueIDOrIdentifier)
	if f.ListCommentsErr != nil {
		return nil, f.ListCommentsErr
	}
	if f.CommentsByIssue != nil {
		return f.CommentsByIssue[issueIDOrIdentifier], nil
	}
	return nil, nil
}

func (f *FakeLinearClient) CreateComment(_ context.Context, input linear.CommentInput) (linear.Comment, error) {
	if err, ok := lookupByID(f.CreateCommentErrByID, input.IssueID); ok && err != nil {
		return linear.Comment{}, err
	}
	if f.CreateCommentErr != nil {
		return linear.Comment{}, f.CreateCommentErr
	}
	f.CreatedComments = append(f.CreatedComments, input)
	return linear.Comment{
		ID:   fmt.Sprintf("comment-%d", len(f.CreatedComments)),
		Body: input.Body,
	}, nil
}

func (f *FakeLinearClient) ResolveProjectTarget(_ context.Context, projectName string) (linear.ProjectTarget, error) {
	f.ResolvedProjs = append(f.ResolvedProjs, projectName)
	if f.ResolveProjErr != nil {
		return linear.ProjectTarget{}, f.ResolveProjErr
	}
	if f.ProjectTargets != nil {
		if t, ok := f.ProjectTargets[projectName]; ok {
			return t, nil
		}
	}
	return linear.ProjectTarget{
		ProjectID:   "proj-id-" + strings.ToLower(projectName),
		ProjectName: projectName,
		TeamID:      "team-id-1",
		TeamKey:     "SAC",
	}, nil
}

func (f *FakeLinearClient) EnsureTeamWorkflowState(_ context.Context, teamID, stateName, stateType string) (linear.WorkflowState, error) {
	f.EnsuredStates = append(f.EnsuredStates, RecordedEnsureState{
		TeamID:    teamID,
		StateName: stateName,
		StateType: stateType,
	})
	if f.EnsureStateErr != nil {
		return linear.WorkflowState{}, f.EnsureStateErr
	}
	return linear.WorkflowState{ID: "state-" + strings.ToLower(stateName), Name: stateName, Type: stateType}, nil
}

func (f *FakeLinearClient) CreateIssue(_ context.Context, in linear.CreateIssueInput) (linear.Issue, error) {
	f.CreatedIssues = append(f.CreatedIssues, in)
	if f.CreateErr != nil {
		return linear.Issue{}, f.CreateErr
	}
	idx := len(f.CreatedIssues)
	if f.CreateFn != nil {
		return f.CreateFn(idx, in)
	}
	ident := fmt.Sprintf("SAC-%d", 500+idx)
	return linear.Issue{
		ID:          "uuid-" + strings.ToLower(ident),
		Identifier:  ident,
		Title:       in.Title,
		Description: in.Description,
		URL:         "https://linear.app/sachin/issue/" + ident,
	}, nil
}

type FakeForgeProvider struct {
	CreatedPRs     []forge.CreatePRInput
	PRResp         forge.PullRequest
	CreateErr      error
	MarkReadyCalls int
	MarkReadyResp  forge.PullRequest
	MarkReadyErr   error
	MergedPRs      []int
	MergeCalls     int
	MergeErr       error
	MergeErrs      []error

	CiResponses []forge.CIStatus
	CiErrs      []error
	CiCall      int
	FailingLogs string

	ActivitySteps          []forge.PRActivity
	ActivityIdx            int
	PRComments             []string
	SubmittedReviews       []forge.SubmitPRReviewInput
	SubmitReviewErrs       []error
	UpdatedPRTitles        []string
	UpdatedPRBodies        []string
	UpdateBodyErr          error
	UploadedAttachments    [][]forge.AttachmentInput
	ReplaceAttachErr       error
	OpenPR                 *forge.PullRequest
	RequestedReviewers     [][]string
	RequestReviewersErr    error
	RepliedReviewComments  [][]forge.ReviewCommentReply
	ReplyReviewCommentsErr error
}

func (f *FakeForgeProvider) CreateDraftPR(_ context.Context, input forge.CreatePRInput) (forge.PullRequest, error) {
	f.CreatedPRs = append(f.CreatedPRs, input)
	if f.CreateErr != nil {
		return forge.PullRequest{}, f.CreateErr
	}
	if f.PRResp.HTMLURL != "" && len(f.CreatedPRs) == 1 {
		return f.PRResp, nil
	}
	num := 41 + len(f.CreatedPRs)
	title := input.Title
	if input.Draft && !strings.HasPrefix(title, "WIP: ") {
		title = "WIP: " + title
	}
	return forge.PullRequest{
		Number:  num,
		Title:   title,
		HTMLURL: fmt.Sprintf("https://forgejo.local/%s/pulls/%d", input.Repo, num),
		Head:    input.Head,
		Base:    input.Base,
		Draft:   input.Draft,
		State:   "open",
	}, nil
}

func (f *FakeForgeProvider) CurrentActivity() forge.PRActivity {
	if len(f.ActivitySteps) == 0 {
		return forge.PRActivity{PR: f.PRResp}
	}
	idx := min(f.ActivityIdx, len(f.ActivitySteps)-1)
	return f.ActivitySteps[idx]
}

func (f *FakeForgeProvider) GetPR(_ context.Context, _ string, _ int) (forge.PullRequest, error) {
	return f.CurrentActivity().PR, nil
}

func (f *FakeForgeProvider) FindOpenPR(_ context.Context, _, head, base string) (forge.PullRequest, bool, error) {
	if f.OpenPR == nil {
		return forge.PullRequest{}, false, nil
	}
	if strings.EqualFold(strings.TrimSpace(f.OpenPR.Head), strings.TrimSpace(head)) &&
		strings.EqualFold(strings.TrimSpace(f.OpenPR.Base), strings.TrimSpace(base)) {
		return *f.OpenPR, true, nil
	}
	return forge.PullRequest{}, false, nil
}

func (f *FakeForgeProvider) UpdatePRBody(_ context.Context, _ string, number int, body string) (forge.PullRequest, error) {
	f.UpdatedPRBodies = append(f.UpdatedPRBodies, body)
	if f.UpdateBodyErr != nil {
		return forge.PullRequest{}, f.UpdateBodyErr
	}
	pr := f.PRResp
	pr.Number = number
	return pr, nil
}

func (f *FakeForgeProvider) UpdatePR(_ context.Context, _ string, number int, title, body string) (forge.PullRequest, error) {
	f.UpdatedPRTitles = append(f.UpdatedPRTitles, title)
	f.UpdatedPRBodies = append(f.UpdatedPRBodies, body)
	if f.UpdateBodyErr != nil {
		return forge.PullRequest{}, f.UpdateBodyErr
	}
	pr := f.PRResp
	if f.OpenPR != nil {
		pr = *f.OpenPR
	}
	pr.Number = number
	if title != "" {
		pr.Title = title
	}
	pr.Body = body
	return pr, nil
}

func (f *FakeForgeProvider) RequestPRReviewers(_ context.Context, _ string, _ int, reviewers []string) error {
	cp := make([]string, len(reviewers))
	copy(cp, reviewers)
	f.RequestedReviewers = append(f.RequestedReviewers, cp)
	return f.RequestReviewersErr
}

func (f *FakeForgeProvider) ReplacePRAttachments(_ context.Context, _ string, _ int, assets []forge.AttachmentInput) ([]forge.Attachment, error) {
	copied := make([]forge.AttachmentInput, len(assets))
	copy(copied, assets)
	f.UploadedAttachments = append(f.UploadedAttachments, copied)
	if f.ReplaceAttachErr != nil {
		return nil, f.ReplaceAttachErr
	}
	out := make([]forge.Attachment, 0, len(assets))
	for i, a := range assets {
		out = append(out, forge.Attachment{
			ID:          int64(500 + i),
			Name:        a.Name,
			DownloadURL: "https://forgejo.local/attachments/" + a.Name,
			Size:        int64(len(a.Data)),
		})
	}
	return out, nil
}

func (f *FakeForgeProvider) MarkPRReady(_ context.Context, _ string, number int) (forge.PullRequest, error) {
	f.MarkReadyCalls++
	if f.MarkReadyErr != nil {
		return forge.PullRequest{}, f.MarkReadyErr
	}
	if f.MarkReadyResp.HTMLURL != "" {
		return f.MarkReadyResp, nil
	}
	pr := f.PRResp
	pr.Number = number
	pr.Draft = false
	if pr.HTMLURL == "" {
		pr.HTMLURL = fmt.Sprintf("https://forgejo.local/repo/pulls/%d", number)
	}
	return pr, nil
}

func (f *FakeForgeProvider) MergePR(_ context.Context, _ string, number int) error {
	idx := f.MergeCalls
	f.MergeCalls++
	if idx < len(f.MergeErrs) {
		if err := f.MergeErrs[idx]; err != nil {
			return err
		}
		f.MergedPRs = append(f.MergedPRs, number)
		return nil
	}
	if f.MergeErr != nil {
		return f.MergeErr
	}
	f.MergedPRs = append(f.MergedPRs, number)
	return nil
}

func (f *FakeForgeProvider) ListPRReviews(_ context.Context, _ string, _ int) ([]forge.PRReview, error) {
	return f.CurrentActivity().Reviews, nil
}

func (f *FakeForgeProvider) SubmitPRReview(_ context.Context, input forge.SubmitPRReviewInput) (forge.PRReview, error) {
	idx := len(f.SubmittedReviews)
	f.SubmittedReviews = append(f.SubmittedReviews, input)
	if idx < len(f.SubmitReviewErrs) && f.SubmitReviewErrs[idx] != nil {
		return forge.PRReview{}, f.SubmitReviewErrs[idx]
	}
	return forge.PRReview{
		ID:       int64(800 + len(f.SubmittedReviews)),
		Author:   "hatchery-bot",
		State:    forge.ReviewStateComment,
		Body:     input.Body,
		CommitID: input.CommitID,
	}, nil
}

func (f *FakeForgeProvider) ListPRComments(_ context.Context, _ string, _ int) ([]forge.PRComment, error) {
	act := f.CurrentActivity()
	if f.ActivityIdx+1 < len(f.ActivitySteps) {
		f.ActivityIdx++
	}
	return act.Comments, nil
}

func (f *FakeForgeProvider) CreatePRComment(_ context.Context, _ string, _ int, body string) (forge.PRComment, error) {
	f.PRComments = append(f.PRComments, body)
	return forge.PRComment{ID: int64(900 + len(f.PRComments)), Author: "hatchery-bot", Body: body}, nil
}

func (f *FakeForgeProvider) ReplyToReviewComments(_ context.Context, _ string, _ int, replies []forge.ReviewCommentReply) error {
	if f.ReplyReviewCommentsErr != nil {
		return f.ReplyReviewCommentsErr
	}
	copied := make([]forge.ReviewCommentReply, len(replies))
	copy(copied, replies)
	f.RepliedReviewComments = append(f.RepliedReviewComments, copied)
	return nil
}

func (f *FakeForgeProvider) GetCIStatus(_ context.Context, _, sha string) (forge.CIStatus, error) {
	idx := f.CiCall
	f.CiCall++
	var err error
	if idx < len(f.CiErrs) {
		err = f.CiErrs[idx]
	}
	if idx < len(f.CiResponses) {
		st := f.CiResponses[idx]
		if st.SHA == "" {
			st.SHA = sha
		}
		return st, err
	}
	return forge.CIStatus{SHA: sha, State: forge.CIStateSuccess, Summary: "all checks passed"}, err
}

func (f *FakeForgeProvider) WaitForCI(ctx context.Context, repo, sha string, _ forge.WaitCIOptions) (forge.CIStatus, error) {
	return f.GetCIStatus(ctx, repo, sha)
}

func (f *FakeForgeProvider) GetFailingJobLogs(_ context.Context, _, _ string) (string, error) {
	if f.FailingLogs != "" {
		return f.FailingLogs, nil
	}
	return "FAIL TestAdd: expected 4, got 5", nil
}

type FakeDurableContext struct {
	hatchet.DurableContext
	Ctx              context.Context
	RunID            string
	ParentState      any
	ParentQueue      []any
	Skipped          bool
	ParentErr        error
	WaitErr          error
	WaitEvents       []string
	WaitExprs        []string
	WaitResults      []any
	ForgeWaitEvents  []string
	ForgeWaitExprs   []string
	ForgeWaitResults []any
	Logs             []string
}

func (f *FakeDurableContext) WaitForForgeEvent(eventKey, expr string, out any) error {
	f.ForgeWaitEvents = append(f.ForgeWaitEvents, eventKey)
	f.ForgeWaitExprs = append(f.ForgeWaitExprs, expr)
	if f.WaitErr != nil {
		return f.WaitErr
	}
	if len(f.ForgeWaitResults) > 0 && out != nil {
		raw, err := json.Marshal(f.ForgeWaitResults[0])
		if err != nil {
			return err
		}
		f.ForgeWaitResults = f.ForgeWaitResults[1:]
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (f *FakeDurableContext) baseCtx() context.Context {
	if f.Ctx != nil {
		return f.Ctx
	}
	return context.Background()
}

func (f *FakeDurableContext) Deadline() (time.Time, bool) { return f.baseCtx().Deadline() }
func (f *FakeDurableContext) Done() <-chan struct{}       { return f.baseCtx().Done() }
func (f *FakeDurableContext) Err() error                  { return f.baseCtx().Err() }
func (f *FakeDurableContext) Value(key any) any           { return f.baseCtx().Value(key) }
func (f *FakeDurableContext) GetContext() context.Context { return f.baseCtx() }

func (f *FakeDurableContext) WorkflowRunId() string { //nolint:revive // implements hatchet.Context
	if f.RunID != "" {
		return f.RunID
	}
	return "00000000-0000-0000-0000-000000000001"
}

func (f *FakeDurableContext) Log(message string) {
	f.Logs = append(f.Logs, message)
}

func (f *FakeDurableContext) ParentOutput(_ create.NamedTask, output any) error {
	if f.ParentErr != nil {
		return f.ParentErr
	}
	var src = f.ParentState
	if len(f.ParentQueue) > 0 {
		src = f.ParentQueue[0]
		f.ParentQueue = f.ParentQueue[1:]
	}
	raw, err := json.Marshal(src)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, output)
}

func (f *FakeDurableContext) WasSkipped(_ create.NamedTask) bool {
	return f.Skipped
}

func (f *FakeDurableContext) WaitForGate(eventKey, expr string, out any) error {
	f.WaitEvents = append(f.WaitEvents, eventKey)
	f.WaitExprs = append(f.WaitExprs, expr)
	if f.WaitErr != nil {
		return f.WaitErr
	}
	if len(f.WaitResults) == 0 {
		return errors.New("unexpected WaitForEvent in unit test")
	}
	raw, err := json.Marshal(f.WaitResults[0])
	if err != nil {
		return err
	}
	f.WaitResults = f.WaitResults[1:]
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func MustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	return string(b)
}

var promptB64Pattern = regexp.MustCompile(`printf '%s' '([^']+)' \| base64 -d > "\$prompt_file"`)

func ExtractDecodedPromptFromAgyCmd(t *testing.T, cmd string) string {
	t.Helper()
	m := promptB64Pattern.FindStringSubmatch(cmd)
	if len(m) != 2 {
		t.Fatalf("could not find base64 prompt in command:\n%s", cmd)
	}
	raw, err := base64.StdEncoding.DecodeString(m[1])
	if err != nil {
		t.Fatalf("decode base64 prompt: %v", err)
	}
	return string(raw)
}

func NewTestHatchetClient(t *testing.T) *hatchet.Client {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	claims := fmt.Sprintf(
		`{"sub":"00000000-0000-0000-0000-000000000000","server_url":"http://127.0.0.1:8091","grpc_broadcast_address":"127.0.0.1:8092","exp":%d}`,
		time.Now().Add(time.Hour).Unix(),
	)
	payload := base64.RawURLEncoding.EncodeToString([]byte(claims))
	client, err := hatchet.NewClient(
		hatchet.WithToken(header+"."+payload+".sig"),
		hatchet.WithTLSConfig(nil),
	)
	if err != nil {
		t.Fatalf("NewTestHatchetClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close(t.Context()) })
	return client
}

func SaveTestModelsConfig(t *testing.T, path string, cfg models.Config, expectedVersion int) models.Config {
	t.Helper()
	saved, err := models.SaveAtomic(path, cfg, expectedVersion)
	if err != nil {
		t.Fatalf("models.SaveAtomic(%s, v=%d): %v", path, expectedVersion, err)
	}
	return saved
}

func DecodePromptFromCommand(t *testing.T, cmd string) string {
	t.Helper()
	const marker = "printf '%s' '"
	_, rest, ok := strings.Cut(cmd, marker)
	if !ok {
		t.Fatalf("command missing base64 prompt payload:\n%s", cmd)
	}
	b64, _, ok := strings.Cut(rest, "'")
	if !ok {
		t.Fatalf("unterminated base64 prompt payload:\n%s", cmd)
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("decode prompt base64: %v", err)
	}
	return string(raw)
}

type FakeHatchetContext struct {
	hatchet.Context
	ctx   context.Context
	runID string
	mu    sync.Mutex
	logs  []string
}

func NewFakeHatchetContext(ctx context.Context, runID string) *FakeHatchetContext {
	return &FakeHatchetContext{ctx: ctx, runID: runID}
}

func (f *FakeHatchetContext) Deadline() (time.Time, bool) { return f.ctx.Deadline() }
func (f *FakeHatchetContext) Done() <-chan struct{}       { return f.ctx.Done() }
func (f *FakeHatchetContext) Err() error                  { return f.ctx.Err() }
func (f *FakeHatchetContext) Value(key any) any           { return f.ctx.Value(key) }
func (f *FakeHatchetContext) GetContext() context.Context { return f.ctx }
func (f *FakeHatchetContext) WorkflowRunId() string       { return f.runID } //nolint:revive // implements hatchet.Context

func (f *FakeHatchetContext) Log(message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs = append(f.logs, message)
}

func (f *FakeHatchetContext) AllLogs() string {
	return strings.Join(f.Logs(), "\n")
}

func (f *FakeHatchetContext) Logs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.logs))
	copy(out, f.logs)
	return out
}

type RecordedCockpitEvent struct {
	Topic string
	Env   cockpit.StreamEnvelope
}

type FakeCockpitPublisher struct {
	mu      sync.Mutex
	events  []RecordedCockpitEvent
	FailErr error
}

func (f *FakeCockpitPublisher) Publish(_ context.Context, topic string, env cockpit.StreamEnvelope) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailErr != nil {
		return f.FailErr
	}
	f.events = append(f.events, RecordedCockpitEvent{Topic: topic, Env: env})
	return nil
}

func (f *FakeCockpitPublisher) Snapshot() []RecordedCockpitEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]RecordedCockpitEvent, len(f.events))
	copy(out, f.events)
	return out
}

func RunTestShell(t *testing.T, dir, script string) string {
	t.Helper()
	cmd := exec.Command("sh", "-c", script) //nolint:gosec // test helper running explicit test shell script
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Hatchery Test",
		"GIT_AUTHOR_EMAIL=hatchery@example.com",
		"GIT_COMMITTER_NAME=Hatchery Test",
		"GIT_COMMITTER_EMAIL=hatchery@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("shell failed in %s:\nscript:\n%s\noutput:\n%s\nerr: %v", dir, script, string(out), err)
	}
	return string(out)
}

func WriteRepoFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func ReadRepoFile(t *testing.T, root, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel))) //nolint:gosec // test helper reading repo fixture file
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(data)
}

type FakeStagingCDDeployer struct {
	Version string
	Err     error
	Calls   []string
	OnCall  func(minSHA string)
}

func (f *FakeStagingCDDeployer) DeployStaging(_ context.Context, minSHA string) (string, error) {
	f.Calls = append(f.Calls, minSHA)
	if f.OnCall != nil {
		f.OnCall(minSHA)
	}
	if f.Err != nil {
		return "", f.Err
	}
	return f.Version, nil
}
