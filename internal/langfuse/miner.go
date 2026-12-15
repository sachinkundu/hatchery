package langfuse

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"hatchery/internal/trajectory"
)

const (
	// ScoreCompoundEvalGate records the Harbor A/B eval gate outcome for a compound-flow run.
	ScoreCompoundEvalGate = "compound_eval_gate"

	// MaxFrictionDigestBytes caps serialized FrictionDigest JSON passed into sandboxes.
	MaxFrictionDigestBytes = 128 * 1024

	// DefaultLookbackHours is the default trace mining window for compound-flow.
	DefaultLookbackHours = 24

	// DefaultMinPatternOccurrences is the default minimum recurring friction cluster count.
	DefaultMinPatternOccurrences = 2

	defaultPageLimit  = 100
	defaultMaxPages   = 25
	maxResponseBytes  = 16 << 20
	maxExampleSnippet = 480
)

var toolNonZeroExitRe = regexp.MustCompile(`(?i)\b(?:command exited with code|exited with status|exit status|exit code:?)\s+([1-9][0-9]*)\b`)

// ObsV2Filter configures paginated queries against GET /api/public/v2/observations.
type ObsV2Filter struct {
	FromStartTime *time.Time
	ToStartTime   *time.Time
	Type          string
	Name          string
	UserID        string
	SessionID     string
	TraceID       string
	Limit         int
	MaxPages      int
}

// ObservationV2 represents one observation returned by Langfuse's v2 observations API.
type ObservationV2 struct {
	ID                  string         `json:"id"`
	TraceID             string         `json:"traceId"`
	ParentObservationID string         `json:"parentObservationId,omitempty"`
	Type                string         `json:"type"`
	Name                string         `json:"name"`
	StartTime           time.Time      `json:"startTime"`
	EndTime             *time.Time     `json:"endTime,omitempty"`
	Level               string         `json:"level,omitempty"`
	StatusMessage       string         `json:"statusMessage,omitempty"`
	Environment         string         `json:"environment,omitempty"`
	UserID              string         `json:"userId,omitempty"`
	SessionID           string         `json:"sessionId,omitempty"`
	Model               string         `json:"model,omitempty"`
	Input               any            `json:"input,omitempty"`
	Output              any            `json:"output,omitempty"`
	Metadata            map[string]any `json:"metadata,omitempty"`
	InputUsage          int64          `json:"inputUsage,omitempty"`
	OutputUsage         int64          `json:"outputUsage,omitempty"`
	TotalUsage          int64          `json:"totalUsage,omitempty"`
	Latency             float64        `json:"latency,omitempty"`
	IsRootObservation   bool           `json:"isRootObservation,omitempty"`
}

// ScoreV2Filter configures queries against Langfuse v2 scores or the v2 metrics fallback.
type ScoreV2Filter struct {
	FromTimestamp *time.Time
	ToTimestamp   *time.Time
	Name          string
	UserID        string
	SessionID     string
	TraceID       string
	Limit         int
	MaxPages      int
}

// ScoreV2 represents a numeric/evaluation score linked to a trace or session.
type ScoreV2 struct {
	ID            string    `json:"id,omitempty"`
	TraceID       string    `json:"traceId,omitempty"`
	ObservationID string    `json:"observationId,omitempty"`
	SessionID     string    `json:"sessionId,omitempty"`
	UserID        string    `json:"userId,omitempty"`
	Name          string    `json:"name"`
	Value         float64   `json:"value"`
	Comment       string    `json:"comment,omitempty"`
	Timestamp     time.Time `json:"timestamp,omitzero"`
}

// MineOptions controls Langfuse trace friction mining.
type MineOptions struct {
	Now                   time.Time
	LookbackHours         int
	Repos                 []string
	MinPatternOccurrences int
}

// FrictionExample links a mined friction cluster to a concrete session/trace/stage.
type FrictionExample struct {
	SessionID string `json:"session_id,omitempty"`
	TraceID   string `json:"trace_id,omitempty"`
	IssueID   string `json:"issue_id,omitempty"`
	Stage     string `json:"stage,omitempty"`
	Cycle     int    `json:"cycle,omitempty"`
	Summary   string `json:"summary,omitempty"`
}

// FrictionCluster aggregates recurring friction signals of the same pattern within a repo.
type FrictionCluster struct {
	Kind        string            `json:"kind"`
	Key         string            `json:"key"`
	Title       string            `json:"title"`
	Occurrences int               `json:"occurrences"`
	Severe      bool              `json:"severe,omitempty"`
	Stages      []string          `json:"stages,omitempty"`
	SessionIDs  []string          `json:"session_ids,omitempty"`
	IssueIDs    []string          `json:"issue_ids,omitempty"`
	Examples    []FrictionExample `json:"examples,omitempty"`
}

// FrictionDigest summarizes actionable friction signals mined for one repository.
type FrictionDigest struct {
	Repo                  string            `json:"repo"`
	WindowStart           time.Time         `json:"window_start"`
	WindowEnd             time.Time         `json:"window_end"`
	TotalSessions         int               `json:"total_sessions"`
	TotalObservations     int               `json:"total_observations"`
	MinPatternOccurrences int               `json:"min_pattern_occurrences"`
	ActionRequired        bool              `json:"action_required"`
	Clusters              []FrictionCluster `json:"clusters,omitempty"`
}

type obsV2Page struct {
	Data []ObservationV2 `json:"data"`
	Meta struct {
		Cursor string `json:"cursor"`
	} `json:"meta"`
}

type scoreV2Page struct {
	Data []ScoreV2 `json:"data"`
	Meta struct {
		Cursor     string `json:"cursor"`
		NextCursor string `json:"nextCursor"`
		TotalPages int    `json:"totalPages"`
		Page       int    `json:"page"`
	} `json:"meta"`
}

type metricsV2Response struct {
	Data []struct {
		Name      string  `json:"name"`
		SessionID string  `json:"sessionId"`
		TraceID   string  `json:"traceId"`
		AvgValue  float64 `json:"avg_value"`
	} `json:"data"`
}

// ListObservationsV2 fetches cursor-paginated observations from GET /api/public/v2/observations.
func (c *Client) ListObservationsV2(ctx context.Context, filter ObsV2Filter) ([]ObservationV2, error) {
	if c == nil {
		return nil, errors.New("langfuse: client is nil")
	}
	limit := effectivePageLimit(filter.Limit)
	maxPages := effectiveMaxPages(filter.MaxPages)

	var out []ObservationV2
	cursor := ""
	seenCursors := make(map[string]bool)
	for range maxPages {
		u := buildObsV2URL(c.baseURL, filter, limit, cursor)
		var page obsV2Page
		status, rawBody, err := c.getJSON(ctx, u, &page)
		if err != nil {
			return nil, fmt.Errorf("langfuse: list observations v2 (HTTP %d): %w (%s)", status, err, sanitizeBodySnippet(rawBody))
		}
		out = append(out, page.Data...)
		nextCursor := strings.TrimSpace(page.Meta.Cursor)
		if nextCursor == "" || len(page.Data) == 0 || seenCursors[nextCursor] {
			break
		}
		seenCursors[nextCursor] = true
		cursor = nextCursor
	}
	return out, nil
}

// ListScoresV2 fetches scores from GET /api/public/v2/scores, automatically falling back
// to GET /api/public/v2/metrics (view=scores-numeric) when Langfuse runs in events_only mode.
func (c *Client) ListScoresV2(ctx context.Context, filter ScoreV2Filter) ([]ScoreV2, error) {
	if c == nil {
		return nil, errors.New("langfuse: client is nil")
	}
	scores, fallback, err := c.fetchScoresV2Direct(ctx, filter)
	if err == nil {
		return scores, nil
	}
	if !fallback {
		return nil, err
	}
	return c.fetchScoresViaMetricsV2(ctx, filter)
}

func (c *Client) fetchScoresV2Direct(ctx context.Context, filter ScoreV2Filter) ([]ScoreV2, bool, error) {
	limit := effectivePageLimit(filter.Limit)
	maxPages := effectiveMaxPages(filter.MaxPages)
	var out []ScoreV2
	cursor := ""
	pageNum := 1
	seenCursors := make(map[string]bool)

	for range maxPages {
		u := buildScoresV2URL(c.baseURL, filter, limit, cursor, pageNum)
		var page scoreV2Page
		status, rawBody, err := c.getJSON(ctx, u, &page)
		if err != nil {
			if status == http.StatusNotFound || isEventsOnlyMessage(rawBody) {
				return nil, true, err
			}
			return nil, false, fmt.Errorf("langfuse: list scores v2 (HTTP %d): %w (%s)", status, err, sanitizeBodySnippet(rawBody))
		}
		out = append(out, page.Data...)
		nextCursor := cmp.Or(strings.TrimSpace(page.Meta.Cursor), strings.TrimSpace(page.Meta.NextCursor))
		if nextCursor != "" && !seenCursors[nextCursor] && len(page.Data) > 0 {
			seenCursors[nextCursor] = true
			cursor = nextCursor
			continue
		}
		if page.Meta.TotalPages > 0 && pageNum < page.Meta.TotalPages && len(page.Data) > 0 {
			pageNum++
			continue
		}
		break
	}
	return out, false, nil
}

func (c *Client) fetchScoresViaMetricsV2(ctx context.Context, filter ScoreV2Filter) ([]ScoreV2, error) {
	now := time.Now().UTC()
	from := now.Add(-DefaultLookbackHours * time.Hour)
	to := now
	if filter.FromTimestamp != nil {
		from = filter.FromTimestamp.UTC()
	}
	if filter.ToTimestamp != nil {
		to = filter.ToTimestamp.UTC()
	}

	rowLimit := min(1000, max(100, effectivePageLimit(filter.Limit)*effectiveMaxPages(filter.MaxPages)))
	queryObj := map[string]any{
		"view": "scores-numeric",
		"metrics": []map[string]string{
			{"measure": "value", "aggregation": "avg"},
			{"measure": "count", "aggregation": "count"},
		},
		"dimensions": []map[string]string{
			{"field": "name"},
			{"field": "sessionId"},
			{"field": "traceId"},
		},
		"orderBy":       []map[string]string{{"field": "count_count", "direction": "desc"}},
		"config":        map[string]int{"row_limit": rowLimit},
		"fromTimestamp": from.Format(time.RFC3339),
		"toTimestamp":   to.Format(time.RFC3339),
	}
	var filters []map[string]any
	if name := strings.TrimSpace(filter.Name); name != "" {
		filters = append(filters, map[string]any{
			"column":   "name",
			"operator": "any of",
			"value":    []string{name},
			"type":     "stringOptions",
		})
	} else {
		filters = append(filters, map[string]any{
			"column":   "name",
			"operator": "any of",
			"value":    []string{ScoreStageFirstPass, ScoreCIFirstPass, ScoreHumanPRRevisions, ScoreToolErrorRate, ScoreCompoundEvalGate},
			"type":     "stringOptions",
		})
	}
	queryObj["filters"] = filters

	encoded, err := json.Marshal(queryObj)
	if err != nil {
		return nil, fmt.Errorf("langfuse: marshal metrics score query: %w", err)
	}
	u := fmt.Sprintf("%s/api/public/v2/metrics?query=%s", c.baseURL, url.QueryEscape(string(encoded)))
	var resp metricsV2Response
	status, rawBody, err := c.getJSON(ctx, u, &resp)
	if err != nil {
		return nil, fmt.Errorf("langfuse: query v2 metrics scores (HTTP %d): %w (%s)", status, err, sanitizeBodySnippet(rawBody))
	}
	out := make([]ScoreV2, 0, len(resp.Data))
	for _, row := range resp.Data {
		if filter.TraceID != "" && row.TraceID != filter.TraceID {
			continue
		}
		if filter.SessionID != "" && row.SessionID != filter.SessionID {
			continue
		}
		out = append(out, ScoreV2{
			Name:      row.Name,
			SessionID: row.SessionID,
			TraceID:   row.TraceID,
			Value:     row.AvgValue,
		})
	}
	return out, nil
}

func (c *Client) getJSON(ctx context.Context, rawURL string, dest any) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", c.authHeader)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return resp.StatusCode, body, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if err := json.Unmarshal(body, dest); err != nil {
		return resp.StatusCode, body, fmt.Errorf("decode JSON: %w", err)
	}
	return resp.StatusCode, body, nil
}

func buildObsV2URL(baseURL string, filter ObsV2Filter, limit int, cursor string) string {
	q := url.Values{}
	q.Set("fields", "core,basic,time,io,metadata,model,usage")
	q.Set("limit", strconv.Itoa(limit))
	if filter.FromStartTime != nil {
		q.Set("fromStartTime", filter.FromStartTime.UTC().Format(time.RFC3339))
	}
	if filter.ToStartTime != nil {
		q.Set("toStartTime", filter.ToStartTime.UTC().Format(time.RFC3339))
	}
	setOptionalQuery(q, "type", filter.Type)
	setOptionalQuery(q, "name", filter.Name)
	setOptionalQuery(q, "userId", filter.UserID)
	setOptionalQuery(q, "sessionId", filter.SessionID)
	setOptionalQuery(q, "traceId", filter.TraceID)
	setOptionalQuery(q, "cursor", cursor)
	return baseURL + "/api/public/v2/observations?" + q.Encode()
}

func buildScoresV2URL(baseURL string, filter ScoreV2Filter, limit int, cursor string, page int) string {
	q := url.Values{}
	q.Set("limit", strconv.Itoa(limit))
	if filter.FromTimestamp != nil {
		q.Set("fromTimestamp", filter.FromTimestamp.UTC().Format(time.RFC3339))
	}
	if filter.ToTimestamp != nil {
		q.Set("toTimestamp", filter.ToTimestamp.UTC().Format(time.RFC3339))
	}
	setOptionalQuery(q, "name", filter.Name)
	setOptionalQuery(q, "userId", filter.UserID)
	setOptionalQuery(q, "sessionId", filter.SessionID)
	setOptionalQuery(q, "traceId", filter.TraceID)
	if cursor != "" {
		q.Set("cursor", cursor)
	} else if page > 1 {
		q.Set("page", strconv.Itoa(page))
	}
	return baseURL + "/api/public/v2/scores?" + q.Encode()
}

func setOptionalQuery(q url.Values, key, val string) {
	if trimmed := strings.TrimSpace(val); trimmed != "" {
		q.Set(key, trimmed)
	}
}

func effectivePageLimit(v int) int {
	if v <= 0 {
		return defaultPageLimit
	}
	if v > 100 {
		return 100
	}
	return v
}

func effectiveMaxPages(v int) int {
	if v <= 0 {
		return defaultMaxPages
	}
	return v
}

func isEventsOnlyMessage(body []byte) bool {
	return strings.Contains(strings.ToLower(string(body)), "events_only")
}

func sanitizeBodySnippet(body []byte) string {
	return trajectory.Sanitize(strings.TrimSpace(string(body[:min(len(body), maxErrorBodyBytes)])))
}

// MineFrictionDigests queries Langfuse observations and scores over the lookback window
// and returns one FrictionDigest per repository with observed activity.
func (c *Client) MineFrictionDigests(ctx context.Context, opts MineOptions) ([]FrictionDigest, error) {
	if c == nil {
		return nil, errors.New("langfuse: client is nil")
	}
	norm := normalizeMineOptions(opts)
	obsFilter := ObsV2Filter{
		FromStartTime: &norm.windowStart,
		ToStartTime:   &norm.now,
	}
	if len(norm.repos) == 1 {
		obsFilter.UserID = norm.repos[0]
	}
	obs, err := c.ListObservationsV2(ctx, obsFilter)
	if err != nil {
		return nil, err
	}
	scores, err := c.ListScoresV2(ctx, ScoreV2Filter{
		FromTimestamp: &norm.windowStart,
		ToTimestamp:   &norm.now,
	})
	if err != nil {
		return nil, err
	}
	return BuildFrictionDigests(obs, scores, opts), nil
}

type normalizedMineOpts struct {
	now           time.Time
	windowStart   time.Time
	minOccur      int
	repos         []string
	repoAllowlist map[string]bool
}

func normalizeMineOptions(opts MineOptions) normalizedMineOpts {
	now := opts.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	hours := opts.LookbackHours
	if hours <= 0 {
		hours = DefaultLookbackHours
	}
	minOccur := opts.MinPatternOccurrences
	if minOccur <= 0 {
		minOccur = DefaultMinPatternOccurrences
	}
	var repos []string
	allow := make(map[string]bool)
	for _, r := range opts.Repos {
		if trimmed := strings.TrimSpace(r); trimmed != "" && !allow[strings.ToLower(trimmed)] {
			allow[strings.ToLower(trimmed)] = true
			repos = append(repos, trimmed)
		}
	}
	return normalizedMineOpts{
		now:           now,
		windowStart:   now.Add(-time.Duration(hours) * time.Hour),
		minOccur:      minOccur,
		repos:         repos,
		repoAllowlist: allow,
	}
}

type repoMinerAccumulator struct {
	repo         string
	sessions     map[string]bool
	observations int
	clusters     map[string]*clusterBuilder
}

type clusterBuilder struct {
	cluster  FrictionCluster
	sessions map[string]bool
	issues   map[string]bool
	stages   map[string]bool
}

// BuildFrictionDigests groups observations and scores by repository and session,
// clusters recurring friction patterns, and enforces ActionRequired thresholds.
func BuildFrictionDigests(obs []ObservationV2, scores []ScoreV2, opts MineOptions) []FrictionDigest {
	norm := normalizeMineOptions(opts)
	traceRepo, sessionRepo, traceSession, traceIssue := indexTraceAndSessionContext(obs)
	obsByID, childrenByParent, childrenByTrace := indexObservationTree(obs)

	accByRepo := make(map[string]*repoMinerAccumulator)
	for _, o := range obs {
		if isHarborEvalObservation(o) {
			continue
		}
		repo := resolveObservationRepo(o, traceRepo, sessionRepo)
		if !repoMatchesAllowlist(repo, norm.repoAllowlist) {
			continue
		}
		acc := ensureRepoAccumulator(accByRepo, repo)
		acc.observations++
		if sess := effectiveSessionKey(cmp.Or(strings.TrimSpace(o.SessionID), traceSession[o.TraceID]), o.TraceID); sess != "" {
			acc.sessions[sess] = true
		}
		if !isAgentStageObservation(o) {
			continue
		}
		extractAgentFriction(acc, o, obsByID, childrenByParent, childrenByTrace)
	}

	extractScoreFriction(accByRepo, scores, traceRepo, sessionRepo, traceSession, traceIssue, norm.repoAllowlist)
	return finalizeFrictionDigests(accByRepo, norm)
}

func indexTraceAndSessionContext(obs []ObservationV2) (map[string]string, map[string]string, map[string]string, map[string]string) {
	traceRepo := make(map[string]string)
	sessionRepo := make(map[string]string)
	traceSession := make(map[string]string)
	traceIssue := make(map[string]string)
	for _, o := range obs {
		if isHarborEvalObservation(o) {
			continue
		}
		if o.TraceID != "" && o.SessionID != "" && traceSession[o.TraceID] == "" {
			traceSession[o.TraceID] = o.SessionID
		}
		if o.TraceID != "" && traceIssue[o.TraceID] == "" {
			if iss := metaString(o.Metadata, "hatchery.issue_id"); iss != "" {
				traceIssue[o.TraceID] = iss
			}
		}
		repo := directObservationRepo(o)
		if repo == "" {
			continue
		}
		if o.TraceID != "" && traceRepo[o.TraceID] == "" {
			traceRepo[o.TraceID] = repo
		}
		if o.SessionID != "" && sessionRepo[o.SessionID] == "" {
			sessionRepo[o.SessionID] = repo
		}
	}
	return traceRepo, sessionRepo, traceSession, traceIssue
}

func indexObservationTree(obs []ObservationV2) (map[string]ObservationV2, map[string][]ObservationV2, map[string][]ObservationV2) {
	byID := make(map[string]ObservationV2, len(obs))
	byParent := make(map[string][]ObservationV2)
	byTrace := make(map[string][]ObservationV2)
	for _, o := range obs {
		if o.ID != "" {
			byID[o.ID] = o
		}
		if o.ParentObservationID != "" {
			byParent[o.ParentObservationID] = append(byParent[o.ParentObservationID], o)
		}
		if o.TraceID != "" {
			byTrace[o.TraceID] = append(byTrace[o.TraceID], o)
		}
	}
	return byID, byParent, byTrace
}

func isHarborEvalObservation(o ObservationV2) bool {
	if strings.HasPrefix(o.Name, "agy.eval.") {
		return true
	}
	return strings.EqualFold(o.Environment, "experiment") && directObservationRepo(o) == ""
}

func directObservationRepo(o ObservationV2) string {
	if r := strings.TrimSpace(o.UserID); r != "" {
		return r
	}
	return strings.TrimSpace(metaString(o.Metadata, "hatchery.repo"))
}

func resolveObservationRepo(o ObservationV2, traceRepo, sessionRepo map[string]string) string {
	if r := directObservationRepo(o); r != "" {
		return r
	}
	if r := traceRepo[o.TraceID]; r != "" {
		return r
	}
	return sessionRepo[o.SessionID]
}

func repoMatchesAllowlist(repo string, allow map[string]bool) bool {
	if repo == "" {
		return false
	}
	if len(allow) == 0 {
		return true
	}
	return allow[strings.ToLower(repo)]
}

func ensureRepoAccumulator(m map[string]*repoMinerAccumulator, repo string) *repoMinerAccumulator {
	acc, ok := m[repo]
	if !ok {
		acc = &repoMinerAccumulator{
			repo:     repo,
			sessions: make(map[string]bool),
			clusters: make(map[string]*clusterBuilder),
		}
		m[repo] = acc
	}
	return acc
}

func effectiveSessionKey(sessionID, traceID string) string {
	if s := strings.TrimSpace(sessionID); s != "" {
		return s
	}
	return strings.TrimSpace(traceID)
}

func isAgentStageObservation(o ObservationV2) bool {
	if strings.EqualFold(o.Type, "AGENT") {
		return !strings.HasPrefix(o.Name, "subagent.")
	}
	return metaString(o.Metadata, "hatchery.stage") != ""
}

func extractAgentFriction(
	acc *repoMinerAccumulator,
	o ObservationV2,
	_ map[string]ObservationV2,
	byParent map[string][]ObservationV2,
	byTrace map[string][]ObservationV2,
) {
	rawStage := strings.TrimPrefix(strings.TrimPrefix(o.Name, "agy."), "opencode.")
	stage := cmp.Or(metaString(o.Metadata, "hatchery.stage"), rawStage)
	cycle := metaInt(o.Metadata, "hatchery.cycle")
	issueID := metaString(o.Metadata, "hatchery.issue_id")
	verdict := strings.ToLower(metaString(o.Metadata, "hatchery.review_verdict"))
	toolErrs := metaInt(o.Metadata, "hatchery.tool_error_count")
	sess := effectiveSessionKey(o.SessionID, o.TraceID)
	failedStage := cycle > 1 || verdict == "revise" || strings.EqualFold(o.Level, "ERROR")

	if cycle > 1 || verdict == "revise" {
		excerpt := extractObservationSummaryText(o.Output, o.StatusMessage)
		key := "multi_cycle:" + cmp.Or(stage, "unknown")
		title := fmt.Sprintf("Multi-cycle loop in stage %q", stage)
		acc.addSignal("multi_cycle", key, title, verdict == "revise" && cycle >= 3, sess, issueID, stage, FrictionExample{
			SessionID: sess,
			TraceID:   o.TraceID,
			IssueID:   issueID,
			Stage:     stage,
			Cycle:     cycle,
			Summary:   excerpt,
		})
	}

	if strings.EqualFold(o.Level, "ERROR") && verdict != "revise" {
		excerpt := extractObservationSummaryText(o.StatusMessage, o.Output)
		key := "stage_error:" + cmp.Or(stage, "unknown")
		title := fmt.Sprintf("Stage %q execution error", stage)
		acc.addSignal("multi_cycle", key, title, true, sess, issueID, stage, FrictionExample{
			SessionID: sess,
			TraceID:   o.TraceID,
			IssueID:   issueID,
			Stage:     stage,
			Cycle:     cycle,
			Summary:   excerpt,
		})
	}

	if toolErrs > 0 {
		extractToolErrorSignals(acc, o, stage, cycle, issueID, sess, byParent, byTrace)
	}

	if failedStage || toolErrs > 0 {
		extractInstructionAnomalies(acc, o, stage, cycle, issueID, sess)
	}
}

func extractToolErrorSignals(
	acc *repoMinerAccumulator,
	agentObs ObservationV2,
	stage string,
	cycle int,
	issueID, sess string,
	byParent map[string][]ObservationV2,
	byTrace map[string][]ObservationV2,
) {
	children := byParent[agentObs.ID]
	if len(children) == 0 && agentObs.TraceID != "" {
		children = byTrace[agentObs.TraceID]
	}

	recorded := 0
	for _, child := range children {
		if !strings.EqualFold(child.Type, "TOOL") {
			continue
		}
		errSummary, failed := classifyToolObsFailure(child)
		if !failed {
			continue
		}
		recorded++
		toolName := cmp.Or(metaString(child.Metadata, "gen_ai.tool.name"), child.Name, "tool")
		cmdKey, label := normalizeFailedToolKey(toolName, child.Input)
		acc.addSignal("tool_error", "tool_error:"+cmdKey, label, false, sess, issueID, stage, FrictionExample{
			SessionID: sess,
			TraceID:   agentObs.TraceID,
			IssueID:   issueID,
			Stage:     stage,
			Cycle:     cycle,
			Summary:   errSummary,
		})
	}

	if recorded == 0 {
		key := "tool_error:stage:" + cmp.Or(stage, "unknown")
		title := fmt.Sprintf("Tool execution errors in stage %q", stage)
		acc.addSignal("tool_error", key, title, false, sess, issueID, stage, FrictionExample{
			SessionID: sess,
			TraceID:   agentObs.TraceID,
			IssueID:   issueID,
			Stage:     stage,
			Cycle:     cycle,
			Summary:   fmt.Sprintf("tool_error_count=%d", metaInt(agentObs.Metadata, "hatchery.tool_error_count")),
		})
	}
}

func classifyToolObsFailure(obs ObservationV2) (string, bool) {
	outStr := stringifyAny(obs.Output)
	if strings.EqualFold(obs.Level, "ERROR") || metaString(obs.Metadata, "hatchery.tool_error_type") != "" || strings.TrimSpace(obs.StatusMessage) != "" {
		msg := cmp.Or(strings.TrimSpace(obs.StatusMessage), firstLine(outStr), metaString(obs.Metadata, "hatchery.tool_error_type"))
		return sanitizeSnippet(msg), true
	}
	if toolNonZeroExitRe.MatchString(outStr) {
		return sanitizeSnippet(outStr), true
	}
	return "", false
}

func normalizeFailedToolKey(toolName string, input any) (string, string) {
	cmd := extractCommandFromToolInput(input)
	if cmd == "" {
		return toolName, fmt.Sprintf("Tool failure in %s", toolName)
	}
	fields := strings.Fields(cmd)
	prefix := fields[0]
	if len(fields) >= 2 && !strings.HasPrefix(fields[1], "-") && !strings.Contains(fields[1], "/") {
		prefix = fields[0] + " " + fields[1]
	}
	return toolName + ":" + prefix, fmt.Sprintf("Failing command pattern: %s (%s)", prefix, toolName)
}

func extractCommandFromToolInput(input any) string {
	switch v := input.(type) {
	case map[string]any:
		for _, k := range []string{"CommandLine", "command_line", "command", "cmd", "script"} {
			if raw, ok := v[k]; ok {
				if s, ok := raw.(string); ok {
					return strings.TrimSpace(s)
				}
			}
		}
	case string:
		var parsed map[string]any
		if json.Unmarshal([]byte(v), &parsed) == nil {
			return extractCommandFromToolInput(parsed)
		}
	}
	return ""
}

func extractInstructionAnomalies(acc *repoMinerAccumulator, o ObservationV2, stage string, cycle int, issueID, sess string) {
	skills := metaStringSlice(o.Metadata, "hatchery.skills_read")
	instr := metaStringSlice(o.Metadata, "hatchery.instructions_read")

	if len(instr) == 0 {
		key := "instruction_skipped:" + cmp.Or(stage, "unknown")
		title := fmt.Sprintf("Repository instructions not read before failure in %q", stage)
		acc.addSignal("instruction_anomaly", key, title, false, sess, issueID, stage, FrictionExample{
			SessionID: sess,
			TraceID:   o.TraceID,
			IssueID:   issueID,
			Stage:     stage,
			Cycle:     cycle,
			Summary:   "instructions_read=[] on failing/multi-cycle stage",
		})
	}
	if len(skills) > 3 {
		key := "skill_churn:" + cmp.Or(stage, "unknown")
		title := fmt.Sprintf("Excessive skill reads (%d) in stage %q", len(skills), stage)
		acc.addSignal("instruction_anomaly", key, title, false, sess, issueID, stage, FrictionExample{
			SessionID: sess,
			TraceID:   o.TraceID,
			IssueID:   issueID,
			Stage:     stage,
			Cycle:     cycle,
			Summary:   "skills_read=" + strings.Join(skills, ","),
		})
	}
}

func extractScoreFriction(
	accByRepo map[string]*repoMinerAccumulator,
	scores []ScoreV2,
	traceRepo, sessionRepo, traceSession, traceIssue map[string]string,
	allow map[string]bool,
) {
	for _, s := range scores {
		repo := resolveScoreRepo(s, traceRepo, sessionRepo)
		if !repoMatchesAllowlist(repo, allow) {
			continue
		}
		acc := ensureRepoAccumulator(accByRepo, repo)
		sess := effectiveSessionKey(cmp.Or(strings.TrimSpace(s.SessionID), traceSession[s.TraceID]), s.TraceID)
		if sess != "" {
			acc.sessions[sess] = true
		}
		issueID := traceIssue[s.TraceID]

		switch {
		case s.Name == ScoreCIFirstPass && s.Value == 0:
			acc.addSignal("ci_failure", "score:ci_first_pass_zero", "CI failed first pass (ci_first_pass == 0)", true, sess, issueID, "ci-and-fix", FrictionExample{
				SessionID: sess,
				TraceID:   s.TraceID,
				IssueID:   issueID,
				Stage:     "ci-and-fix",
				Summary:   cmp.Or(sanitizeSnippet(s.Comment), "ci_first_pass=0"),
			})
		case s.Name == ScoreHumanPRRevisions && s.Value > 0:
			acc.addSignal("human_pr_revision", "score:human_pr_revisions", "Human PR requested revisions (human_pr_revisions > 0)", true, sess, issueID, "pr-review", FrictionExample{
				SessionID: sess,
				TraceID:   s.TraceID,
				IssueID:   issueID,
				Stage:     "pr-review",
				Summary:   cmp.Or(sanitizeSnippet(s.Comment), fmt.Sprintf("human_pr_revisions=%.0f", s.Value)),
			})
		case s.Name == ScoreStageFirstPass && s.Value == 0:
			acc.addSignal("multi_cycle", "score:stage_first_pass_zero", "Stage failed first pass (stage_first_pass == 0)", true, sess, issueID, "", FrictionExample{
				SessionID: sess,
				TraceID:   s.TraceID,
				IssueID:   issueID,
				Summary:   cmp.Or(sanitizeSnippet(s.Comment), "stage_first_pass=0"),
			})
		}
	}
}

func resolveScoreRepo(s ScoreV2, traceRepo, sessionRepo map[string]string) string {
	if r := strings.TrimSpace(s.UserID); r != "" {
		return r
	}
	if r := traceRepo[s.TraceID]; r != "" {
		return r
	}
	return sessionRepo[s.SessionID]
}

func (a *repoMinerAccumulator) addSignal(
	kind, key, title string,
	severe bool,
	sessionID, issueID, stage string,
	ex FrictionExample,
) {
	b, ok := a.clusters[key]
	if !ok {
		b = &clusterBuilder{
			cluster: FrictionCluster{
				Kind:  kind,
				Key:   key,
				Title: trajectory.Sanitize(title),
			},
			sessions: make(map[string]bool),
			issues:   make(map[string]bool),
			stages:   make(map[string]bool),
		}
		a.clusters[key] = b
	}
	b.cluster.Occurrences++
	if severe {
		b.cluster.Severe = true
	}
	if sessionID != "" && !b.sessions[sessionID] {
		b.sessions[sessionID] = true
		b.cluster.SessionIDs = append(b.cluster.SessionIDs, sessionID)
	}
	if issueID != "" && !b.issues[issueID] {
		b.issues[issueID] = true
		b.cluster.IssueIDs = append(b.cluster.IssueIDs, issueID)
	}
	if stage != "" && !b.stages[stage] {
		b.stages[stage] = true
		b.cluster.Stages = append(b.cluster.Stages, stage)
	}
	ex.Summary = sanitizeSnippet(ex.Summary)
	if len(b.cluster.Examples) < 5 {
		b.cluster.Examples = append(b.cluster.Examples, ex)
	}
}

func finalizeFrictionDigests(accByRepo map[string]*repoMinerAccumulator, norm normalizedMineOpts) []FrictionDigest {
	repos := make([]string, 0, len(accByRepo))
	for r := range accByRepo {
		repos = append(repos, r)
	}
	slices.Sort(repos)

	out := make([]FrictionDigest, 0, len(repos))
	for _, repo := range repos {
		acc := accByRepo[repo]
		clusters := make([]FrictionCluster, 0, len(acc.clusters))
		actionRequired := false
		for _, b := range acc.clusters {
			slices.Sort(b.cluster.SessionIDs)
			slices.Sort(b.cluster.IssueIDs)
			slices.Sort(b.cluster.Stages)
			if b.cluster.Severe || b.cluster.Occurrences >= norm.minOccur {
				actionRequired = true
			}
			clusters = append(clusters, b.cluster)
		}
		slices.SortFunc(clusters, compareFrictionCluster)
		out = append(out, FrictionDigest{
			Repo:                  repo,
			WindowStart:           norm.windowStart,
			WindowEnd:             norm.now,
			TotalSessions:         len(acc.sessions),
			TotalObservations:     acc.observations,
			MinPatternOccurrences: norm.minOccur,
			ActionRequired:        actionRequired,
			Clusters:              clusters,
		})
	}
	return out
}

func compareFrictionCluster(a, b FrictionCluster) int {
	if a.Severe != b.Severe {
		if a.Severe {
			return -1
		}
		return 1
	}
	if c := cmp.Compare(b.Occurrences, a.Occurrences); c != 0 {
		return c
	}
	return strings.Compare(a.Key, b.Key)
}

// MarshalBoundedDigest serializes digest as sanitized JSON bounded to maxBytes.
func MarshalBoundedDigest(d FrictionDigest, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = MaxFrictionDigestBytes
	}
	sanitized := sanitizeDigest(d)
	raw, err := json.MarshalIndent(sanitized, "", "  ")
	if err != nil {
		return nil, err
	}
	if len(raw) <= maxBytes {
		return raw, nil
	}

	for i := range sanitized.Clusters {
		if len(sanitized.Clusters[i].Examples) > 1 {
			sanitized.Clusters[i].Examples = sanitized.Clusters[i].Examples[:1]
		}
	}
	for len(sanitized.Clusters) > 1 {
		raw, err = json.Marshal(sanitized)
		if err != nil {
			return nil, err
		}
		if len(raw) <= maxBytes {
			return raw, nil
		}
		sanitized.Clusters = sanitized.Clusters[:len(sanitized.Clusters)-1]
	}
	raw, err = json.Marshal(sanitized)
	if err != nil {
		return nil, err
	}
	if len(raw) <= maxBytes {
		return raw, nil
	}
	sanitized.Clusters = nil
	return json.Marshal(sanitized)
}

func sanitizeDigest(d FrictionDigest) FrictionDigest {
	d.Repo = trajectory.Sanitize(d.Repo)
	outClusters := make([]FrictionCluster, len(d.Clusters))
	for i, c := range d.Clusters {
		c.Title = trajectory.Sanitize(c.Title)
		c.Key = trajectory.Sanitize(c.Key)
		ex := make([]FrictionExample, len(c.Examples))
		for j, e := range c.Examples {
			e.Summary = sanitizeSnippet(e.Summary)
			ex[j] = e
		}
		c.Examples = ex
		outClusters[i] = c
	}
	d.Clusters = outClusters
	return d
}

func metaValue(meta map[string]any, key string) (any, bool) {
	if len(meta) == 0 {
		return nil, false
	}
	if v, ok := meta["attributes."+key]; ok {
		return v, true
	}
	v, ok := meta[key]
	return v, ok
}

func metaString(meta map[string]any, key string) string {
	v, ok := metaValue(meta, key)
	if !ok || v == nil {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func metaInt(meta map[string]any, key string) int {
	v, ok := metaValue(meta, key)
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(n))
		if err == nil {
			return parsed
		}
	}
	return 0
}

func metaStringSlice(meta map[string]any, key string) []string {
	v, ok := metaValue(meta, key)
	if !ok || v == nil {
		return nil
	}
	switch items := v.(type) {
	case []string:
		return items
	case []any:
		out := make([]string, 0, len(items))
		for _, item := range items {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	}
	return nil
}

func extractObservationSummaryText(primary, secondary any) string {
	if s := sanitizeSnippet(stringifyAny(primary)); s != "" {
		return s
	}
	return sanitizeSnippet(stringifyAny(secondary))
}

func stringifyAny(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(line)
}

func sanitizeSnippet(s string) string {
	cleaned := trajectory.Sanitize(strings.TrimSpace(s))
	if len(cleaned) <= maxExampleSnippet {
		return cleaned
	}
	return trajectory.TruncateBytes(cleaned, maxExampleSnippet)
}
