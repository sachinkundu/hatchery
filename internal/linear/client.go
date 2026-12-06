package linear

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultGraphQLEndpoint is Linear's GraphQL API endpoint.
	DefaultGraphQLEndpoint = "https://api.linear.app/graphql"
	maxGraphQLResponseSize = 2 * 1024 * 1024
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

// Issue contains the core fields Hatchery needs from Linear.
type Issue struct {
	ID          string        `json:"id"`
	Identifier  string        `json:"identifier"`
	Title       string        `json:"title"`
	Description string        `json:"description"`
	URL         string        `json:"url"`
	State       WorkflowState `json:"state"`
	Team        Team          `json:"team"`
	Project     *Project      `json:"project,omitempty"`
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

// GetIssue fetches an issue by UUID or identifier (e.g. "SAC-297").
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
			state { id name type }
			team { id key name }
			project { id name }
		}
	}`
	var resp struct {
		Issue *Issue `json:"issue"`
	}
	if err := c.doGraphQL(ctx, query, map[string]any{"id": idOrIdentifier}, &resp); err != nil {
		return Issue{}, err
	}
	if resp.Issue == nil || resp.Issue.ID == "" {
		return Issue{}, fmt.Errorf("linear: issue %q not found", idOrIdentifier)
	}
	return *resp.Issue, nil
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
		if strings.EqualFold(st.Name, stateName) {
			targetID = st.ID
			break
		}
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

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxGraphQLResponseSize))
	if err != nil {
		return 0, nil, fmt.Errorf("linear: read graphql response: %w", err)
	}
	return resp.StatusCode, body, nil
}
