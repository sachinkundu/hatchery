package linear

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultGraphQLEndpoint is Linear's GraphQL API endpoint.
	DefaultGraphQLEndpoint     = "https://api.linear.app/graphql"
	maxGraphQLResponseSize     = 4 * 1024 * 1024
	maxMarkerCommentScanIssues = 25
)

var (
	linearUUIDRe       = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	markerActiveStates = []string{
		"Backlog",
		"Triage",
		"Todo",
		"Ready",
		"Planning",
		"Plan Review",
		"In Progress",
		"CI & Fixing",
		"PR Review",
		"Concluding",
		"Testing",
		"Needs Human",
	}
)

// Actor identifies a Linear user or OAuth application actor.
type Actor struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// WorkflowState represents a state in a Linear team's workflow.
type WorkflowState struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

// Team represents a Linear team.
type Team struct {
	ID   string `json:"id"`
	Key  string `json:"key"`
	Name string `json:"name"`
}

// Project represents a Linear project.
type Project struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// IssueLabel identifies a Linear workspace or team issue label.
type IssueLabel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Issue contains the core fields Hatchery needs from Linear.
type Issue struct {
	ID          string         `json:"id"`
	Identifier  string         `json:"identifier"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	URL         string         `json:"url"`
	UpdatedAt   string         `json:"updatedAt,omitempty"`
	State       WorkflowState  `json:"state"`
	Team        Team           `json:"team"`
	Project     *Project       `json:"project,omitempty"`
	Labels      []IssueLabel   `json:"labels,omitempty"`
	Parent      *RelatedIssue  `json:"parent,omitempty"`
	ChildCount  int            `json:"childCount,omitempty"`
	Blocks      []RelatedIssue `json:"blocks,omitempty"`
	BlockedBy   []RelatedIssue `json:"blockedBy,omitempty"`
}

// HasLabel reports whether the issue carries a label matching target (case-insensitive, trimmed).
func (i Issue) HasLabel(target string) bool {
	want := strings.TrimSpace(target)
	if want == "" {
		return false
	}
	return slices.ContainsFunc(i.Labels, func(l IssueLabel) bool {
		return strings.EqualFold(strings.TrimSpace(l.Name), want)
	})
}

type gqlIssue struct {
	ID          string        `json:"id"`
	Identifier  string        `json:"identifier"`
	Title       string        `json:"title"`
	Description string        `json:"description"`
	URL         string        `json:"url"`
	UpdatedAt   string        `json:"updatedAt"`
	State       WorkflowState `json:"state"`
	Team        Team          `json:"team"`
	Project     *Project      `json:"project"`
	Labels      *struct {
		Nodes []IssueLabel `json:"nodes"`
	} `json:"labels"`
}

func (g gqlIssue) toIssue() Issue {
	iss := Issue{
		ID:          g.ID,
		Identifier:  g.Identifier,
		Title:       g.Title,
		Description: g.Description,
		URL:         g.URL,
		UpdatedAt:   g.UpdatedAt,
		State:       g.State,
		Team:        g.Team,
		Project:     g.Project,
	}
	if g.Labels != nil && len(g.Labels.Nodes) > 0 {
		iss.Labels = g.Labels.Nodes
	}
	return iss
}

// ProjectTarget identifies a resolved Linear project and its primary team.
type ProjectTarget struct {
	ProjectID   string
	ProjectName string
	TeamID      string
	TeamKey     string
}

// ListProjectIssuesFilter scopes project issue queries for exploratory QA and verification.
type ListProjectIssuesFilter struct {
	ProjectName           string
	StateNames            []string
	IncludeCompletedSince *time.Time
	Limit                 int
}

// CreateIssueInput configures a new Linear issue created by Hatchery.
type CreateIssueInput struct {
	TeamID      string
	ProjectID   string
	Title       string
	Description string
	StateName   string
	LabelNames  []string
	Assignee    string
	Priority    int
}

// Comment represents a Linear issue comment.
type Comment struct {
	ID        string `json:"id"`
	Body      string `json:"body"`
	URL       string `json:"url"`
	CreatedAt string `json:"createdAt"`
	User      *Actor `json:"user,omitempty"`
	BotActor  *Actor `json:"botActor,omitempty"`
}

// CommentInput configures commentCreate, including optional actor=app persona attribution.
type CommentInput struct {
	IssueID        string
	Body           string
	CreateAsUser   string
	DisplayIconURL string
}

// ClientConfig configures a Linear GraphQL API client.
type ClientConfig struct {
	Endpoint    string
	TokenSource TokenSource
	HTTPClient  *http.Client
}

// Client calls Linear's GraphQL API using a TokenSource (typically OAuthAppTokenSource).
type Client struct {
	endpoint    string
	tokenSource TokenSource
	httpClient  *http.Client

	viewerMu sync.Mutex
	viewer   *Actor

	uploadAuthMu                 sync.Mutex
	lastUploadAuthInvalidate     time.Time
	uploadAuthInvalidateCooldown time.Duration
}

// NewClient constructs a Linear GraphQL API client.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.TokenSource == nil {
		return nil, errors.New("linear: token source is required")
	}
	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		endpoint = DefaultGraphQLEndpoint
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 20 * time.Second}
	}
	return &Client{
		endpoint:    endpoint,
		tokenSource: cfg.TokenSource,
		httpClient:  httpClient,
	}, nil
}

type graphQLRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables,omitempty"`
}

type graphQLError struct {
	Message string `json:"message"`
}

type graphQLResponse struct {
	Data   json.RawMessage `json:"data"`
	Errors []graphQLError  `json:"errors"`
}

// Viewer returns the authenticated Linear actor (the OAuth app identity when using actor=app).
func (c *Client) Viewer(ctx context.Context) (Actor, error) {
	c.viewerMu.Lock()
	if c.viewer != nil {
		v := *c.viewer
		c.viewerMu.Unlock()
		return v, nil
	}
	c.viewerMu.Unlock()

	const query = `query Viewer { viewer { id name } }`
	var resp struct {
		Viewer Actor `json:"viewer"`
	}
	if err := c.doGraphQL(ctx, query, nil, &resp); err != nil {
		return Actor{}, err
	}
	if resp.Viewer.ID == "" {
		return Actor{}, errors.New("linear: viewer query returned empty id")
	}

	c.viewerMu.Lock()
	c.viewer = &resp.Viewer
	c.viewerMu.Unlock()
	return resp.Viewer, nil
}

// GetIssue fetches an issue by UUID or identifier (e.g. "SAC-297"), including its immediate
// parent, child count, and outbound/inbound blocking relations.
func (c *Client) GetIssue(ctx context.Context, idOrIdentifier string) (Issue, error) {
	idOrIdentifier = strings.TrimSpace(idOrIdentifier)
	if idOrIdentifier == "" {
		return Issue{}, errors.New("linear: issue id is required")
	}

	const query = `query GetIssue($id: String!) {
		issue(id: $id) {
			id
			identifier
			title
			description
			url
			updatedAt
			state { id name type }
			team { id key name }
			project { id name }
			labels { nodes { id name } }
			parent {
				id
				identifier
				title
				description
				url
				state { id name type }
				labels { nodes { id name } }
			}
			children(first: 250) {
				nodes { id identifier }
			}
			relations(first: 100) {
				nodes {
					type
					relatedIssue {
						id
						identifier
						title
						description
						url
						state { id name type }
					}
				}
			}
			inverseRelations(first: 100) {
				nodes {
					type
					issue {
						id
						identifier
						title
						description
						url
						state { id name type }
					}
				}
			}
		}
	}`
	var resp struct {
		Issue *gqlHydratedIssue `json:"issue"`
	}
	if err := c.doGraphQL(ctx, query, map[string]any{"id": idOrIdentifier}, &resp); err != nil {
		return Issue{}, err
	}
	if resp.Issue == nil || resp.Issue.ID == "" {
		return Issue{}, fmt.Errorf("linear: issue %q not found", idOrIdentifier)
	}
	return resp.Issue.toHydratedIssue(), nil
}

// GetIssueWithHierarchy fetches an issue along with its immediate parent, child count,
// and blocking/blocked-by relations in a single GraphQL call.
func (c *Client) GetIssueWithHierarchy(ctx context.Context, idOrIdentifier string) (Issue, error) {
	return c.GetIssue(ctx, idOrIdentifier)
}

// ListTeamStates returns the workflow states configured for a team.
func (c *Client) ListTeamStates(ctx context.Context, teamID string) ([]WorkflowState, error) {
	teamID = strings.TrimSpace(teamID)
	if teamID == "" {
		return nil, errors.New("linear: team id is required")
	}

	const query = `query TeamStates($id: String!) {
		team(id: $id) {
			states {
				nodes { id name type }
			}
		}
	}`
	var resp struct {
		Team *struct {
			States struct {
				Nodes []WorkflowState `json:"nodes"`
			} `json:"states"`
		} `json:"team"`
	}
	if err := c.doGraphQL(ctx, query, map[string]any{"id": teamID}, &resp); err != nil {
		return nil, err
	}
	if resp.Team == nil {
		return nil, fmt.Errorf("linear: team %q not found", teamID)
	}
	return resp.Team.States.Nodes, nil
}

// UpdateIssueState moves an issue (by UUID or identifier) to the named workflow state on its team.
func (c *Client) UpdateIssueState(ctx context.Context, issueIDOrIdentifier, stateName string) error {
	stateName = strings.TrimSpace(stateName)
	if stateName == "" {
		return errors.New("linear: target state name is required")
	}

	issue, err := c.GetIssue(ctx, issueIDOrIdentifier)
	if err != nil {
		return err
	}
	if strings.EqualFold(issue.State.Name, stateName) {
		return nil
	}

	states, err := c.ListTeamStates(ctx, issue.Team.ID)
	if err != nil {
		return err
	}

	var targetID string
	for _, st := range states {
		if strings.EqualFold(strings.TrimSpace(st.Name), stateName) {
			targetID = st.ID
			break
		}
	}
	if targetID == "" && strings.EqualFold(stateName, "Testing") && strings.TrimSpace(issue.Team.ID) != "" {
		created, ensureErr := c.EnsureTeamWorkflowState(ctx, issue.Team.ID, "Testing", "started")
		if ensureErr != nil {
			return ensureErr
		}
		targetID = created.ID
	}
	if targetID == "" {
		return fmt.Errorf("linear: state %q not found on team %s", stateName, issue.Team.Key)
	}

	const mutation = `mutation UpdateIssueState($id: String!, $stateId: String!) {
		issueUpdate(id: $id, input: { stateId: $stateId }) {
			success
		}
	}`
	var resp struct {
		IssueUpdate struct {
			Success bool `json:"success"`
		} `json:"issueUpdate"`
	}
	if err := c.doGraphQL(ctx, mutation, map[string]any{"id": issue.ID, "stateId": targetID}, &resp); err != nil {
		return err
	}
	if !resp.IssueUpdate.Success {
		return fmt.Errorf("linear: issueUpdate returned success=false for %s", issue.Identifier)
	}
	return nil
}

// ListIssueComments returns comments on an issue (by UUID or identifier).
func (c *Client) ListIssueComments(ctx context.Context, issueIDOrIdentifier string) ([]Comment, error) {
	issueIDOrIdentifier = strings.TrimSpace(issueIDOrIdentifier)
	if issueIDOrIdentifier == "" {
		return nil, errors.New("linear: issue id is required")
	}

	const query = `query IssueComments($id: String!) {
		issue(id: $id) {
			comments(first: 100) {
				nodes {
					id
					body
					url
					createdAt
					user { id name }
					botActor { id name }
				}
			}
		}
	}`
	var resp struct {
		Issue *struct {
			Comments struct {
				Nodes []Comment `json:"nodes"`
			} `json:"comments"`
		} `json:"issue"`
	}
	if err := c.doGraphQL(ctx, query, map[string]any{"id": issueIDOrIdentifier}, &resp); err != nil {
		return nil, err
	}
	if resp.Issue == nil {
		return nil, fmt.Errorf("linear: issue %q not found", issueIDOrIdentifier)
	}
	return resp.Issue.Comments.Nodes, nil
}

// CreateComment posts a comment on an issue. When authenticated with an actor=app OAuth token,
// CreateAsUser and DisplayIconURL attribute the comment to a specific sub-agent persona.
func (c *Client) CreateComment(ctx context.Context, input CommentInput) (Comment, error) {
	if strings.TrimSpace(input.IssueID) == "" {
		return Comment{}, errors.New("linear: comment issue_id is required")
	}
	if strings.TrimSpace(input.Body) == "" {
		return Comment{}, errors.New("linear: comment body is required")
	}

	gqlInput := map[string]any{
		"issueId": input.IssueID,
		"body":    input.Body,
	}
	if persona := strings.TrimSpace(input.CreateAsUser); persona != "" {
		gqlInput["createAsUser"] = persona
	}
	if iconURL := strings.TrimSpace(input.DisplayIconURL); iconURL != "" {
		gqlInput["displayIconUrl"] = iconURL
	}

	const mutation = `mutation CreateComment($input: CommentCreateInput!) {
		commentCreate(input: $input) {
			success
			comment { id body url createdAt }
		}
	}`
	var resp struct {
		CommentCreate struct {
			Success bool    `json:"success"`
			Comment Comment `json:"comment"`
		} `json:"commentCreate"`
	}
	if err := c.doGraphQL(ctx, mutation, map[string]any{"input": gqlInput}, &resp); err != nil {
		return Comment{}, err
	}
	if !resp.CommentCreate.Success {
		return Comment{}, fmt.Errorf("linear: commentCreate returned success=false for %s", input.IssueID)
	}
	return resp.CommentCreate.Comment, nil
}

// MoveAndComment transitions an issue to stateName and optionally posts a comment.
func (c *Client) MoveAndComment(ctx context.Context, issueIDOrIdentifier, stateName string, comment CommentInput) error {
	if err := c.UpdateIssueState(ctx, issueIDOrIdentifier, stateName); err != nil {
		return err
	}
	if strings.TrimSpace(comment.Body) == "" {
		return nil
	}
	if strings.TrimSpace(comment.IssueID) == "" {
		comment.IssueID = issueIDOrIdentifier
	}
	_, err := c.CreateComment(ctx, comment)
	return err
}

// EnsureTeamWorkflowState returns the matching workflow state on teamID, creating it if absent.
func (c *Client) EnsureTeamWorkflowState(ctx context.Context, teamID, stateName, stateType string) (WorkflowState, error) {
	teamID = strings.TrimSpace(teamID)
	if teamID == "" {
		return WorkflowState{}, errors.New("linear: team id is required")
	}
	stateName = strings.TrimSpace(stateName)
	if stateName == "" {
		return WorkflowState{}, errors.New("linear: state name is required")
	}
	stateType = strings.TrimSpace(stateType)
	if stateType == "" {
		stateType = "started"
	}

	states, err := c.ListTeamStates(ctx, teamID)
	if err != nil {
		return WorkflowState{}, err
	}
	for _, st := range states {
		if strings.EqualFold(strings.TrimSpace(st.Name), stateName) {
			return st, nil
		}
	}

	const mutation = `mutation CreateWorkflowState($input: WorkflowStateCreateInput!) {
		workflowStateCreate(input: $input) {
			success
			workflowState { id name type }
		}
	}`
	input := map[string]any{
		"teamId": teamID,
		"name":   stateName,
		"type":   stateType,
		"color":  "#26b5ce",
	}
	var resp struct {
		WorkflowStateCreate struct {
			Success       bool          `json:"success"`
			WorkflowState WorkflowState `json:"workflowState"`
		} `json:"workflowStateCreate"`
	}
	if err := c.doGraphQL(ctx, mutation, map[string]any{"input": input}, &resp); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not allowed to take action") {
			return WorkflowState{}, fmt.Errorf(
				"linear: OAuth actor=app token lacks admin scope to create workflow status %q automatically; ask a workspace admin to create %q (%s) under Linear Team Settings -> Workflow (Statuses): %w",
				stateName, stateName, stateType, err,
			)
		}
		return WorkflowState{}, err
	}
	if !resp.WorkflowStateCreate.Success || strings.TrimSpace(resp.WorkflowStateCreate.WorkflowState.ID) == "" {
		return WorkflowState{}, fmt.Errorf("linear: workflowStateCreate failed for state %q on team %s", stateName, teamID)
	}
	return resp.WorkflowStateCreate.WorkflowState, nil
}

// ResolveProjectTarget resolves a Linear project by name (case-insensitive) along with its primary team.
func (c *Client) ResolveProjectTarget(ctx context.Context, projectName string) (ProjectTarget, error) {
	projectName = strings.TrimSpace(projectName)
	if projectName == "" {
		return ProjectTarget{}, errors.New("linear: project name is required")
	}

	const query = `query ResolveProjectTarget($name: String!) {
		projects(filter: { name: { eqIgnoreCase: $name } }) {
			nodes {
				id
				name
				teams(first: 5) {
					nodes { id key name }
				}
			}
		}
	}`
	var resp struct {
		Projects struct {
			Nodes []struct {
				ID    string `json:"id"`
				Name  string `json:"name"`
				Teams struct {
					Nodes []Team `json:"nodes"`
				} `json:"teams"`
			} `json:"nodes"`
		} `json:"projects"`
	}
	if err := c.doGraphQL(ctx, query, map[string]any{"name": projectName}, &resp); err != nil {
		return ProjectTarget{}, err
	}
	if len(resp.Projects.Nodes) == 0 || strings.TrimSpace(resp.Projects.Nodes[0].ID) == "" {
		return ProjectTarget{}, fmt.Errorf("linear: project %q not found", projectName)
	}
	proj := resp.Projects.Nodes[0]
	for _, candidate := range resp.Projects.Nodes {
		if strings.EqualFold(strings.TrimSpace(candidate.Name), projectName) && strings.TrimSpace(candidate.ID) != "" {
			proj = candidate
			break
		}
	}
	if len(proj.Teams.Nodes) == 0 || strings.TrimSpace(proj.Teams.Nodes[0].ID) == "" {
		return ProjectTarget{}, fmt.Errorf("linear: project %q has no associated team", projectName)
	}
	team := proj.Teams.Nodes[0]
	return ProjectTarget{
		ProjectID:   proj.ID,
		ProjectName: proj.Name,
		TeamID:      team.ID,
		TeamKey:     team.Key,
	}, nil
}

// ListProjectIssues lists issues belonging to a project, optionally filtered by workflow state names
// and/or recently updated timestamp (combining both with an OR clause when both are set).
func (c *Client) ListProjectIssues(ctx context.Context, filter ListProjectIssuesFilter) ([]Issue, error) {
	projectName := strings.TrimSpace(filter.ProjectName)
	if projectName == "" {
		return nil, errors.New("linear: project name is required")
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	} else if limit > 100 {
		limit = 100
	}

	gqlFilter := buildProjectIssuesFilter(projectName, filter.StateNames, filter.IncludeCompletedSince)
	const query = `query ListProjectIssues($first: Int!, $filter: IssueFilter!) {
		issues(first: $first, filter: $filter) {
			nodes {
				id
				identifier
				title
				description
				url
				updatedAt
				state { id name type }
				team { id key name }
				project { id name }
				labels { nodes { id name } }
			}
		}
	}`
	var resp struct {
		Issues struct {
			Nodes []gqlIssue `json:"nodes"`
		} `json:"issues"`
	}
	if err := c.doGraphQL(ctx, query, map[string]any{"first": limit, "filter": gqlFilter}, &resp); err != nil {
		return nil, err
	}
	out := make([]Issue, 0, len(resp.Issues.Nodes))
	for _, node := range resp.Issues.Nodes {
		out = append(out, node.toIssue())
	}
	return out, nil
}

func buildProjectIssuesFilter(projectName string, rawStates []string, since *time.Time) map[string]any {
	gqlFilter := map[string]any{
		"project": map[string]any{
			"name": map[string]any{"eqIgnoreCase": projectName},
		},
	}
	var stateNames []string
	for _, s := range rawStates {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			stateNames = append(stateNames, trimmed)
		}
	}
	hasStates := len(stateNames) > 0
	hasSince := since != nil
	switch {
	case hasStates && hasSince:
		gqlFilter["or"] = []map[string]any{
			{"state": map[string]any{"name": map[string]any{"in": stateNames}}},
			{"updatedAt": map[string]any{"gte": since.UTC().Format(time.RFC3339)}},
		}
	case hasStates:
		gqlFilter["state"] = map[string]any{"name": map[string]any{"in": stateNames}}
	case hasSince:
		gqlFilter["updatedAt"] = map[string]any{"gte": since.UTC().Format(time.RFC3339)}
	}
	return gqlFilter
}

// ListIssueLabels returns available issue labels for teamID (when non-empty) merged with
// workspace-level labels, deduplicated by label ID.
func (c *Client) ListIssueLabels(ctx context.Context, teamID string) ([]IssueLabel, error) {
	teamID = strings.TrimSpace(teamID)
	var resp struct {
		Team *struct {
			Labels struct {
				Nodes []IssueLabel `json:"nodes"`
			} `json:"labels"`
		} `json:"team"`
		IssueLabels struct {
			Nodes []IssueLabel `json:"nodes"`
		} `json:"issueLabels"`
	}
	if teamID != "" {
		const query = `query ListTeamAndWorkspaceIssueLabels($teamId: String!) {
			team(id: $teamId) {
				labels(first: 100) {
					nodes { id name }
				}
			}
			issueLabels(first: 100) {
				nodes { id name }
			}
		}`
		if err := c.doGraphQL(ctx, query, map[string]any{"teamId": teamID}, &resp); err != nil {
			return nil, err
		}
	} else {
		const query = `query ListWorkspaceIssueLabels {
			issueLabels(first: 100) {
				nodes { id name }
			}
		}`
		if err := c.doGraphQL(ctx, query, nil, &resp); err != nil {
			return nil, err
		}
	}

	seen := make(map[string]struct{})
	var out []IssueLabel
	appendDedup := func(nodes []IssueLabel) {
		for _, lbl := range nodes {
			id := strings.TrimSpace(lbl.ID)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, lbl)
		}
	}
	if resp.Team != nil {
		appendDedup(resp.Team.Labels.Nodes)
	}
	appendDedup(resp.IssueLabels.Nodes)
	return out, nil
}

// CreateIssue creates a new Linear issue, resolving state and label names case-insensitively.
func (c *Client) CreateIssue(ctx context.Context, in CreateIssueInput) (Issue, error) {
	teamID := strings.TrimSpace(in.TeamID)
	if teamID == "" {
		return Issue{}, errors.New("linear: create issue team_id is required")
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return Issue{}, errors.New("linear: create issue title is required")
	}
	stateName := strings.TrimSpace(in.StateName)
	if stateName == "" {
		stateName = "Todo"
	}

	stateID, err := c.resolveTeamStateID(ctx, teamID, stateName)
	if err != nil {
		return Issue{}, err
	}
	labelIDs, resolvedLabels, err := c.resolveIssueLabels(ctx, teamID, in.LabelNames)
	if err != nil {
		return Issue{}, err
	}
	var assigneeID string
	if strings.TrimSpace(in.Assignee) != "" {
		assigneeID, err = c.resolveAssigneeID(ctx, in.Assignee)
		if err != nil {
			return Issue{}, err
		}
	}

	gqlInput := buildCreateIssueGQLInput(teamID, title, stateID, assigneeID, in, labelIDs)
	const mutation = `mutation CreateIssue($input: IssueCreateInput!) {
		issueCreate(input: $input) {
			success
			issue {
				id
				identifier
				title
				description
				url
				updatedAt
				state { id name type }
				team { id key name }
				project { id name }
				labels { nodes { id name } }
			}
		}
	}`
	var resp struct {
		IssueCreate struct {
			Success bool      `json:"success"`
			Issue   *gqlIssue `json:"issue"`
		} `json:"issueCreate"`
	}
	if err := c.doGraphQL(ctx, mutation, map[string]any{"input": gqlInput}, &resp); err != nil {
		return Issue{}, err
	}
	if !resp.IssueCreate.Success || resp.IssueCreate.Issue == nil || strings.TrimSpace(resp.IssueCreate.Issue.ID) == "" {
		return Issue{}, fmt.Errorf("linear: issueCreate failed for %q", title)
	}
	created := resp.IssueCreate.Issue.toIssue()
	if len(created.Labels) == 0 && len(resolvedLabels) > 0 {
		created.Labels = resolvedLabels
	}
	return created, nil
}

func (c *Client) resolveTeamStateID(ctx context.Context, teamID, stateName string) (string, error) {
	states, err := c.ListTeamStates(ctx, teamID)
	if err != nil {
		return "", err
	}
	for _, st := range states {
		if strings.EqualFold(strings.TrimSpace(st.Name), stateName) {
			return st.ID, nil
		}
	}
	return "", fmt.Errorf("linear: state %q not found on team %s", stateName, teamID)
}

func (c *Client) resolveIssueLabels(ctx context.Context, teamID string, requested []string) ([]string, []IssueLabel, error) {
	var wanted []string
	for _, name := range requested {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			wanted = append(wanted, trimmed)
		}
	}
	if len(wanted) == 0 {
		return nil, nil, nil
	}

	available, err := c.ListIssueLabels(ctx, teamID)
	if err != nil {
		return nil, nil, err
	}

	seenIDs := make(map[string]struct{}, len(wanted))
	ids := make([]string, 0, len(wanted))
	labels := make([]IssueLabel, 0, len(wanted))
	for _, want := range wanted {
		idx := slices.IndexFunc(available, func(lbl IssueLabel) bool {
			return strings.EqualFold(strings.TrimSpace(lbl.Name), want)
		})
		if idx < 0 {
			return nil, nil, fmt.Errorf("linear: issue label %q not found", want)
		}
		matched := available[idx]
		if _, dup := seenIDs[matched.ID]; dup {
			continue
		}
		seenIDs[matched.ID] = struct{}{}
		ids = append(ids, matched.ID)
		labels = append(labels, matched)
	}
	return ids, labels, nil
}

func buildCreateIssueGQLInput(teamID, title, stateID, assigneeID string, in CreateIssueInput, labelIDs []string) map[string]any {
	gqlInput := map[string]any{
		"teamId":  teamID,
		"title":   title,
		"stateId": stateID,
	}
	if projID := strings.TrimSpace(in.ProjectID); projID != "" {
		gqlInput["projectId"] = projID
	}
	if in.Description != "" {
		gqlInput["description"] = in.Description
	}
	if len(labelIDs) > 0 {
		gqlInput["labelIds"] = labelIDs
	}
	if assigneeID != "" {
		gqlInput["assigneeId"] = assigneeID
	}
	if in.Priority > 0 {
		gqlInput["priority"] = in.Priority
	}
	return gqlInput
}

type gqlUser struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Email       string `json:"email"`
	Active      bool   `json:"active"`
}

func (c *Client) resolveAssigneeID(ctx context.Context, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if linearUUIDRe.MatchString(trimmed) {
		return trimmed, nil
	}

	const query = `query ListUsers {
		users(first: 100) {
			nodes {
				id
				name
				displayName
				email
				active
			}
		}
	}`
	var resp struct {
		Users struct {
			Nodes []gqlUser `json:"nodes"`
		} `json:"users"`
	}
	if err := c.doGraphQL(ctx, query, nil, &resp); err != nil {
		return "", err
	}
	if matchedID := matchLinearUserID(resp.Users.Nodes, trimmed); matchedID != "" {
		return matchedID, nil
	}
	return "", fmt.Errorf("linear: assignee %q not found", trimmed)
}

func matchLinearUserID(users []gqlUser, target string) string {
	var inactiveFallback string
	for _, u := range users {
		id := strings.TrimSpace(u.ID)
		if id == "" || !userMatchesAssignee(u, target) {
			continue
		}
		if u.Active {
			return id
		}
		if inactiveFallback == "" {
			inactiveFallback = id
		}
	}
	return inactiveFallback
}

func userMatchesAssignee(u gqlUser, target string) bool {
	return strings.EqualFold(strings.TrimSpace(u.Email), target) ||
		strings.EqualFold(strings.TrimSpace(u.Name), target) ||
		strings.EqualFold(strings.TrimSpace(u.DisplayName), target)
}

// FindIssueWithMarker searches recent or active issues in projectName for an HTML/text dedup
// marker, checking issue descriptions first and falling back to comments on up to the 25
// most recently updated issues.
func (c *Client) FindIssueWithMarker(ctx context.Context, projectName, marker string, since time.Time) (*Issue, bool, error) {
	projectName = strings.TrimSpace(projectName)
	if projectName == "" {
		return nil, false, errors.New("linear: project name is required")
	}
	marker = strings.TrimSpace(marker)
	if marker == "" {
		return nil, false, errors.New("linear: dedup marker is required")
	}

	var sincePtr *time.Time
	if !since.IsZero() {
		sinceCopy := since
		sincePtr = &sinceCopy
	}
	issues, err := c.ListProjectIssues(ctx, ListProjectIssuesFilter{
		ProjectName:           projectName,
		StateNames:            markerActiveStates,
		IncludeCompletedSince: sincePtr,
		Limit:                 100,
	})
	if err != nil {
		return nil, false, err
	}

	for i := range issues {
		if strings.Contains(issues[i].Description, marker) {
			matched := issues[i]
			return &matched, true, nil
		}
	}

	ordered := slices.Clone(issues)
	slices.SortStableFunc(ordered, compareUpdatedAtDesc)
	if len(ordered) > maxMarkerCommentScanIssues {
		ordered = ordered[:maxMarkerCommentScanIssues]
	}

	for i := range ordered {
		if strings.TrimSpace(ordered[i].ID) == "" {
			continue
		}
		comments, err := c.ListIssueComments(ctx, ordered[i].ID)
		if err != nil {
			return nil, false, err
		}
		for _, cm := range comments {
			if strings.Contains(cm.Body, marker) {
				matched := ordered[i]
				return &matched, true, nil
			}
		}
	}
	return nil, false, nil
}

func compareUpdatedAtDesc(a, b Issue) int {
	ta, errA := time.Parse(time.RFC3339Nano, strings.TrimSpace(a.UpdatedAt))
	tb, errB := time.Parse(time.RFC3339Nano, strings.TrimSpace(b.UpdatedAt))
	if errA == nil && errB == nil {
		return tb.Compare(ta)
	}
	if errA == nil {
		return -1
	}
	if errB == nil {
		return 1
	}
	return strings.Compare(strings.TrimSpace(b.UpdatedAt), strings.TrimSpace(a.UpdatedAt))
}

func (c *Client) doGraphQL(ctx context.Context, query string, variables map[string]any, out any) error {
	payload, err := json.Marshal(graphQLRequest{
		Query:     query,
		Variables: variables,
	})
	if err != nil {
		return fmt.Errorf("linear: marshal graphql request: %w", err)
	}

	status, body, err := c.executeRequest(ctx, payload)
	if err != nil {
		return err
	}
	if status == http.StatusUnauthorized {
		if inv, ok := c.tokenSource.(InvalidatableTokenSource); ok {
			inv.Invalidate()
			status, body, err = c.executeRequest(ctx, payload)
			if err != nil {
				return err
			}
		}
	}

	if status != http.StatusOK {
		return fmt.Errorf("linear: graphql endpoint returned %d: %s", status, strings.TrimSpace(string(body)))
	}

	var envelope graphQLResponse
	if err := json.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("linear: decode graphql response: %w", err)
	}
	if len(envelope.Errors) > 0 {
		msgs := make([]string, 0, len(envelope.Errors))
		for _, gqlErr := range envelope.Errors {
			msgs = append(msgs, gqlErr.Message)
		}
		return fmt.Errorf("linear: graphql error: %s", strings.Join(msgs, "; "))
	}
	if out != nil && len(envelope.Data) > 0 {
		if err := json.Unmarshal(envelope.Data, out); err != nil {
			return fmt.Errorf("linear: decode graphql data: %w", err)
		}
	}
	return nil
}

func (c *Client) executeRequest(ctx context.Context, payload []byte) (int, []byte, error) {
	token, err := c.tokenSource.Token(ctx)
	if err != nil {
		return 0, nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, fmt.Errorf("linear: build graphql request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("linear: graphql request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxGraphQLResponseSize+1))
	if err != nil {
		return 0, nil, fmt.Errorf("linear: read graphql response: %w", err)
	}
	if int64(len(body)) > maxGraphQLResponseSize {
		return 0, nil, fmt.Errorf("linear: graphql response exceeds %d byte limit", maxGraphQLResponseSize)
	}
	return resp.StatusCode, body, nil
}
