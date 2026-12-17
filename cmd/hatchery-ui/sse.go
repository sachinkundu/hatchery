package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"math"
	"net/http"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
	"github.com/hatchet-dev/hatchet/sdks/go/features"

	"hatchery/internal/cockpit"
	"hatchery/internal/trajectory"
)

const (
	defaultFloorPollInterval  = 3 * time.Second
	defaultHeartbeatInterval  = 15 * time.Second
	sseFrameWriteTimeout      = 10 * time.Second
	floorMetaTimeout          = 750 * time.Millisecond
	recentEventsMetaTimeout   = 1500 * time.Millisecond
	recentEventsReadTimeout   = 2 * time.Second
	maxRecentFoldEvents       = 500
	maxPinnedStructuralEvents = 256
	maxLiveActivityEntries    = 200
)

// StreamRecord represents one durable stream event with its resume cursor.
type StreamRecord struct {
	Cursor    string
	Payload   []byte
	CreatedAt time.Time
}

// RunStreamSubscriber subscribes to durable run streams and reads retained events.
type RunStreamSubscriber interface {
	SubscribeRun(ctx context.Context, env, runID, cursor string) iter.Seq2[StreamRecord, error]
	RecentRunEvents(ctx context.Context, env, runID string, limit int) ([]StreamRecord, error)
}

type runPublishTimeReader interface {
	LatestRunPublishTime(ctx context.Context, env, runID string) (time.Time, bool)
}

type hatchetStreamsAPI interface {
	Subscribe(ctx context.Context, topic string, opts ...features.StreamCallOpt) iter.Seq2[features.StreamEvent, error]
	TopicMetadata(ctx context.Context, topic string, opts ...features.StreamCallOpt) (*features.StreamTopicMetadata, error)
}

type hatchetStreamSubscriber struct {
	prod    hatchetStreamsAPI
	staging hatchetStreamsAPI
}

func newHatchetStreamSubscriber(prodClient, stagingClient *hatchet.Client) RunStreamSubscriber {
	var prodAPI, stagingAPI hatchetStreamsAPI
	if prodClient != nil {
		prodAPI = prodClient.Streams()
	}
	if stagingClient != nil {
		stagingAPI = stagingClient.Streams()
	}
	return &hatchetStreamSubscriber{
		prod:    prodAPI,
		staging: stagingAPI,
	}
}

func (h *hatchetStreamSubscriber) apiForEnv(env string) (hatchetStreamsAPI, error) {
	if strings.EqualFold(strings.TrimSpace(env), cockpit.EnvStaging) {
		if h.staging == nil {
			return nil, cockpit.ErrStagingNotConfigured
		}
		return h.staging, nil
	}
	if h.prod == nil {
		return nil, cockpit.ErrTenantNotConfigured
	}
	return h.prod, nil
}

func (h *hatchetStreamSubscriber) SubscribeRun(
	ctx context.Context,
	env, runID, cursor string,
) iter.Seq2[StreamRecord, error] {
	return func(yield func(StreamRecord, error) bool) {
		api, err := h.apiForEnv(env)
		if err != nil {
			yield(StreamRecord{}, err)
			return
		}
		topic := cockpit.RunStreamTopic(runID)
		var opts []features.StreamCallOpt
		if trimmed := strings.TrimSpace(cursor); trimmed != "" {
			opts = append(opts, features.WithStreamCursor(trimmed))
		}
		for ev, subErr := range api.Subscribe(ctx, topic, opts...) {
			if subErr != nil {
				yield(StreamRecord{}, subErr)
				return
			}
			rec := StreamRecord{
				Cursor:    ev.Cursor,
				Payload:   ev.Payload,
				CreatedAt: ev.CreatedAt,
			}
			if !yield(rec, nil) {
				return
			}
		}
	}
}

func (h *hatchetStreamSubscriber) RecentRunEvents(
	ctx context.Context,
	env, runID string,
	limit int,
) ([]StreamRecord, error) {
	api, err := h.apiForEnv(env)
	if err != nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = maxRecentFoldEvents
	}
	topic := cockpit.RunStreamTopic(runID)

	metaCtx, cancelMeta := context.WithTimeout(ctx, recentEventsMetaTimeout)
	meta, metaErr := api.TopicMetadata(metaCtx, topic)
	cancelMeta()
	if metaErr != nil || meta == nil || meta.MessageCount <= 0 || meta.LatestCursor == nil {
		return nil, nil
	}

	targetCursor := *meta.LatestCursor
	readCtx, cancelRead := context.WithTimeout(ctx, recentEventsReadTimeout)
	defer cancelRead()

	collector := newStreamHistoryCollector(limit)
	for ev, subErr := range api.Subscribe(readCtx, topic) {
		if subErr != nil {
			break
		}
		collector.add(StreamRecord{
			Cursor:    ev.Cursor,
			Payload:   ev.Payload,
			CreatedAt: ev.CreatedAt,
		})
		if ev.Cursor == targetCursor {
			break
		}
	}
	return collector.records(), nil
}

func (h *hatchetStreamSubscriber) LatestRunPublishTime(ctx context.Context, env, runID string) (time.Time, bool) {
	api, err := h.apiForEnv(env)
	if err != nil {
		return time.Time{}, false
	}

	metaCtx, cancelMeta := context.WithTimeout(ctx, floorMetaTimeout)
	meta, metaErr := api.TopicMetadata(metaCtx, cockpit.RunStreamTopic(runID))
	cancelMeta()
	if metaErr != nil || meta == nil {
		return time.Time{}, false
	}
	if meta.LastPublishedAt != nil && !meta.LastPublishedAt.IsZero() {
		return meta.LastPublishedAt.UTC(), true
	}
	if meta.MessageCount <= 0 {
		return time.Time{}, false
	}

	records, recErr := h.RecentRunEvents(ctx, env, runID, 1)
	if recErr != nil || len(records) == 0 {
		return time.Time{}, false
	}
	newest := records[len(records)-1].CreatedAt
	if newest.IsZero() {
		return time.Time{}, false
	}
	return newest.UTC(), true
}

func appendBoundedRecord(records []StreamRecord, rec StreamRecord, limit int) []StreamRecord {
	records = append(records, rec)
	if limit > 0 && len(records) > limit {
		return records[len(records)-limit:]
	}
	return records
}

type sequencedStreamRecord struct {
	seq uint64
	rec StreamRecord
}

type streamHistoryCollector struct {
	seq            uint64
	structural     []sequencedStreamRecord
	ephemeral      []sequencedStreamRecord
	ephemeralLimit int
}

func newStreamHistoryCollector(ephemeralLimit int) *streamHistoryCollector {
	if ephemeralLimit <= 0 {
		ephemeralLimit = maxRecentFoldEvents
	}
	return &streamHistoryCollector{ephemeralLimit: ephemeralLimit}
}

func (c *streamHistoryCollector) add(rec StreamRecord) {
	c.seq++
	entry := sequencedStreamRecord{seq: c.seq, rec: rec}
	if isStructuralStreamPayload(rec.Payload) {
		c.structural = appendBoundedSequenced(c.structural, entry, maxPinnedStructuralEvents)
		return
	}
	c.ephemeral = appendBoundedSequenced(c.ephemeral, entry, c.ephemeralLimit)
}

func (c *streamHistoryCollector) records() []StreamRecord {
	total := len(c.structural) + len(c.ephemeral)
	if total == 0 {
		return nil
	}
	out := make([]StreamRecord, 0, total)
	i, j := 0, 0
	for i < len(c.structural) && j < len(c.ephemeral) {
		if c.structural[i].seq < c.ephemeral[j].seq {
			out = append(out, c.structural[i].rec)
			i++
		} else {
			out = append(out, c.ephemeral[j].rec)
			j++
		}
	}
	for ; i < len(c.structural); i++ {
		out = append(out, c.structural[i].rec)
	}
	for ; j < len(c.ephemeral); j++ {
		out = append(out, c.ephemeral[j].rec)
	}
	return out
}

func appendBoundedSequenced(records []sequencedStreamRecord, entry sequencedStreamRecord, limit int) []sequencedStreamRecord {
	records = append(records, entry)
	if limit > 0 && len(records) > limit {
		return records[len(records)-limit:]
	}
	return records
}

func isStructuralStreamPayload(payload []byte) bool {
	if len(payload) == 0 {
		return false
	}
	var header struct {
		Type cockpit.EnvelopeType `json:"type"`
	}
	if err := json.Unmarshal(payload, &header); err != nil {
		return false
	}
	switch header.Type {
	case cockpit.EventPhaseTransition, cockpit.EventLedgerStep, cockpit.EventAdversaryFindings:
		return true
	default:
		return false
	}
}

func (s *cockpitServer) loadFloor(ctx context.Context, filter cockpit.FloorFilter) (cockpit.FloorResponse, error) {
	resp, err := s.store.FloorWithEnricher(ctx, filter, s.enrichFloorRuns)
	if err != nil {
		return cockpit.FloorResponse{}, err
	}
	s.hydrateFloorStreamHeartbeats(ctx, filter.Env, &resp)
	s.hydrateFloorPromotion(ctx, &resp)
	return resp, nil
}

func (s *cockpitServer) enrichFloorRuns(ctx context.Context, env string, runs []cockpit.RawRun) {
	if s.streams == nil || len(runs) == 0 {
		return
	}
	for i := range runs {
		if isTerminalRawStatus(runs[i].Status) || strings.TrimSpace(runs[i].RunID) == "" {
			continue
		}
		records, err := s.streams.RecentRunEvents(ctx, env, runs[i].RunID, maxRecentFoldEvents)
		if err != nil || len(records) == 0 {
			continue
		}
		envelopes := decodeStreamRecordsForRun(runs[i].RunID, records)
		cockpit.FoldStreamEnvelopesIntoRun(&runs[i], envelopes)
	}
}

func isTerminalRawStatus(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "COMPLETED", "FAILED", "CANCELLED":
		return true
	default:
		return false
	}
}

func decodeStreamRecordsForRun(runID string, records []StreamRecord) []cockpit.StreamEnvelope {
	if len(records) == 0 {
		return nil
	}
	targetID := strings.TrimSpace(runID)
	out := make([]cockpit.StreamEnvelope, 0, len(records))
	for _, rec := range records {
		var env cockpit.StreamEnvelope
		if err := json.Unmarshal(rec.Payload, &env); err != nil {
			continue
		}
		if envRunID := strings.TrimSpace(env.WorkflowRunID); envRunID != "" && targetID != "" && envRunID != targetID {
			continue
		}
		if env.Timestamp.IsZero() && !rec.CreatedAt.IsZero() {
			env.Timestamp = rec.CreatedAt
		}
		out = append(out, env)
	}
	return out
}

func (s *cockpitServer) hydrateFloorStreamHeartbeats(ctx context.Context, env string, resp *cockpit.FloorResponse) {
	if resp == nil || s.streams == nil {
		return
	}
	reader, ok := s.streams.(runPublishTimeReader)
	if !ok {
		return
	}
	for i := range resp.ActiveQueued {
		row := &resp.ActiveQueued[i]
		if row.RowState != "active" {
			continue
		}
		pubAt, found := reader.LatestRunPublishTime(ctx, env, row.RunID)
		if !found || pubAt.IsZero() {
			continue
		}
		streamAge := max(s.now().Sub(pubAt).Seconds(), 0)
		applyStreamAgeToFloorRow(row, streamAge)
	}
}

func applyStreamAgeToFloorRow(row *cockpit.FloorRow, streamAge float64) {
	if row.CurrentActionKind == trajectory.ActionKindCIWait {
		if row.HeartbeatState == "" || row.HeartbeatState == string(cockpit.HeartbeatStalled) {
			row.HeartbeatState = string(cockpit.HeartbeatThinking)
		}
		return
	}
	if row.CurrentAction != "" {
		row.HeartbeatAgeSeconds = streamAge
		if streamAge > cockpit.HeartbeatStalledAfter.Seconds() {
			row.HeartbeatState = string(cockpit.HeartbeatStalled)
		}
		return
	}
	if shouldHydrateFloorHeartbeat(*row, streamAge) {
		row.HeartbeatAgeSeconds = streamAge
		row.HeartbeatState = classifyFloorHeartbeatState(streamAge)
	}
}

func shouldHydrateFloorHeartbeat(row cockpit.FloorRow, streamAge float64) bool {
	return row.HeartbeatAgeSeconds <= 0 ||
		streamAge < row.HeartbeatAgeSeconds ||
		row.HeartbeatState == string(cockpit.HeartbeatStalled) ||
		row.HeartbeatState == string(cockpit.HeartbeatThinking)
}

func classifyFloorHeartbeatState(ageSeconds float64) string {
	switch {
	case ageSeconds < 15:
		return string(cockpit.HeartbeatLive)
	case ageSeconds <= 60:
		return string(cockpit.HeartbeatThinking)
	default:
		return string(cockpit.HeartbeatStalled)
	}
}

func (s *cockpitServer) handleStreamFloor(w http.ResponseWriter, r *http.Request) {
	env, err := parseQueryEnv(r.URL.Query().Get("env"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	filter := cockpit.FloorFilter{
		Env:     env,
		Project: strings.TrimSpace(r.URL.Query().Get("project")),
		Query:   strings.TrimSpace(r.URL.Query().Get("q")),
	}

	initial, err := s.loadFloor(r.Context(), filter)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	rc := beginSSEResponse(w)
	if err := writeFloorSSEEvent(w, rc, initial); err != nil {
		return
	}

	pollTicker := time.NewTicker(s.effectiveFloorPollInterval())
	defer pollTicker.Stop()
	hbTicker := time.NewTicker(s.effectiveHeartbeatInterval())
	defer hbTicker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-pollTicker.C:
			snapshot, pollErr := s.loadFloor(r.Context(), filter)
			if pollErr != nil {
				continue
			}
			if err := writeFloorSSEEvent(w, rc, snapshot); err != nil {
				return
			}
		case <-hbTicker.C:
			if err := writeHeartbeatSSEEvent(w, rc, env, "", s.now()); err != nil {
				return
			}
		}
	}
}

func (s *cockpitServer) handleStreamRun(w http.ResponseWriter, r *http.Request) {
	env, err := parseQueryEnv(r.URL.Query().Get("env"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	runID := strings.TrimSpace(r.PathValue("id"))
	if runID == "" {
		writeJSONError(w, http.StatusBadRequest, "run id is required")
		return
	}
	if env == cockpit.EnvStaging && (s.store == nil || !s.store.HasStaging()) {
		writeJSONError(w, http.StatusServiceUnavailable, cockpit.ErrStagingNotConfigured.Error())
		return
	}
	if s.streams == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "run event streaming is unavailable")
		return
	}

	cursor := resolveStreamCursor(r)
	rc := beginSSEResponse(w)
	if err := writeSSEComment(w, rc, "connected"); err != nil {
		return
	}

	s.bridgeRunStream(r.Context(), w, rc, env, runID, cursor)
}

type streamMsg struct {
	rec StreamRecord
	err error
}

func (s *cockpitServer) startRunStreamFeed(
	ctx context.Context,
	env, runID, cursor string,
) (<-chan streamMsg, func()) {
	subCtx, cancelSub := context.WithCancel(ctx)
	eventsCh := make(chan streamMsg, 32)
	done := make(chan struct{})

	go func() {
		defer close(done)
		defer close(eventsCh)
		for rec, err := range s.streams.SubscribeRun(subCtx, env, runID, cursor) {
			select {
			case eventsCh <- streamMsg{rec: rec, err: err}:
			case <-subCtx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	stop := func() {
		cancelSub()
		<-done
	}
	return eventsCh, stop
}

func (s *cockpitServer) bridgeRunStream(
	ctx context.Context,
	w http.ResponseWriter,
	rc *http.ResponseController,
	env, runID, cursor string,
) {
	eventsCh, stop := s.startRunStreamFeed(ctx, env, runID, cursor)
	defer stop()

	hbTicker := time.NewTicker(s.effectiveHeartbeatInterval())
	defer hbTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-eventsCh:
			if !ok {
				return
			}
			if !writeStreamMessage(w, rc, msg) {
				return
			}
		case <-hbTicker.C:
			if err := writeHeartbeatSSEEvent(w, rc, env, runID, s.now()); err != nil {
				return
			}
		}
	}
}

func writeStreamMessage(w http.ResponseWriter, rc *http.ResponseController, msg streamMsg) bool {
	if msg.err != nil {
		payload, _ := json.Marshal(map[string]string{"error": "stream closed"})
		_ = writeSSEFrame(w, rc, "", "error", payload)
		return false
	}
	return writeSSEFrame(w, rc, msg.rec.Cursor, "cockpit", msg.rec.Payload) == nil
}

func resolveStreamCursor(r *http.Request) string {
	if lastEventID := strings.TrimSpace(r.Header.Get("Last-Event-ID")); lastEventID != "" {
		return lastEventID
	}
	return strings.TrimSpace(r.URL.Query().Get("cursor"))
}

func beginSSEResponse(w http.ResponseWriter) *http.ResponseController {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	return http.NewResponseController(w)
}

func writeFloorSSEEvent(w http.ResponseWriter, rc *http.ResponseController, floor cockpit.FloorResponse) error {
	payload, err := json.Marshal(floor)
	if err != nil {
		return err
	}
	return writeSSEFrame(w, rc, "", "floor", payload)
}

func writeHeartbeatSSEEvent(
	w http.ResponseWriter,
	rc *http.ResponseController,
	env, runID string,
	now time.Time,
) error {
	body := map[string]any{
		"env":       env,
		"timestamp": now.UTC().Format(time.RFC3339Nano),
	}
	if runID != "" {
		body["run_id"] = runID
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return writeSSEFrame(w, rc, "", "heartbeat", payload)
}

func writeSSEComment(w http.ResponseWriter, rc *http.ResponseController, comment string) error {
	setWriteDeadlineSafe(rc, time.Now().Add(sseFrameWriteTimeout))
	defer setWriteDeadlineSafe(rc, time.Time{})

	clean := strings.ReplaceAll(strings.ReplaceAll(comment, "\r", ""), "\n", " ")
	if _, err := fmt.Fprintf(w, ": %s\n\n", clean); err != nil {
		return err
	}
	return flushSafe(rc)
}

func writeSSEFrame(w http.ResponseWriter, rc *http.ResponseController, id, event string, data []byte) error {
	setWriteDeadlineSafe(rc, time.Now().Add(sseFrameWriteTimeout))
	defer setWriteDeadlineSafe(rc, time.Time{})

	var buf bytes.Buffer
	if cleanID := sanitizeSSELine(id); cleanID != "" {
		buf.WriteString("id: ")
		buf.WriteString(cleanID)
		buf.WriteByte('\n')
	}
	if cleanEvent := sanitizeSSELine(event); cleanEvent != "" {
		buf.WriteString("event: ")
		buf.WriteString(cleanEvent)
		buf.WriteByte('\n')
	}
	buf.WriteString("data: ")
	buf.Write(compactSSEData(data))
	buf.WriteString("\n\n")

	if _, err := w.Write(buf.Bytes()); err != nil {
		return err
	}
	return flushSafe(rc)
}

func sanitizeSSELine(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	return s
}

func compactSSEData(raw []byte) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []byte("{}")
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, trimmed); err == nil {
		return compacted.Bytes()
	}
	cleaned := bytes.ReplaceAll(trimmed, []byte("\r"), nil)
	return bytes.ReplaceAll(cleaned, []byte("\n"), []byte(" "))
}

func setWriteDeadlineSafe(rc *http.ResponseController, deadline time.Time) {
	if rc == nil {
		return
	}
	if err := rc.SetWriteDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return
	}
}

func flushSafe(rc *http.ResponseController) error {
	if rc == nil {
		return nil
	}
	err := rc.Flush()
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}

func foldStreamEvents(detail *cockpit.RunDetail, records []StreamRecord, now time.Time) {
	if detail == nil || len(records) == 0 {
		return
	}
	stepTokens := make(map[string]int)
	unclosedWait := make(map[string]cockpit.PhaseTransitionPayload)
	streamedSteps := make(map[string]bool)
	for _, rec := range records {
		if cursor := strings.TrimSpace(rec.Cursor); cursor != "" {
			detail.LatestCursor = cursor
		}
		var env cockpit.StreamEnvelope
		if err := json.Unmarshal(rec.Payload, &env); err != nil {
			continue
		}
		if envRunID := strings.TrimSpace(env.WorkflowRunID); envRunID != "" && detail.RunID != "" && envRunID != detail.RunID {
			continue
		}
		applyEnvelopeToRunDetail(detail, env, now, unclosedWait, streamedSteps)
		recordStepTokens(stepTokens, env)
	}
	reconcileFoldedTotals(detail, stepTokens)
	if detail.LiveActivity == nil {
		detail.LiveActivity = []cockpit.ActivityEntry{}
	}
}

func recordStepTokens(stepTokens map[string]int, env cockpit.StreamEnvelope) {
	switch env.Type {
	case cockpit.EventCostUpdate:
		if env.CostUpdate == nil {
			return
		}
		if stepID := strings.TrimSpace(env.CostUpdate.StepID); stepID != "" && env.CostUpdate.TotalTokens > stepTokens[stepID] {
			stepTokens[stepID] = env.CostUpdate.TotalTokens
		}
	case cockpit.EventLedgerStep:
		if env.LedgerStep == nil || env.LedgerStep.Usage == nil {
			return
		}
		stepID := cmp.Or(strings.TrimSpace(env.LedgerStep.StepID), strings.TrimSpace(env.LedgerStep.Title))
		if stepID != "" && env.LedgerStep.Usage.TotalTokens > stepTokens[stepID] {
			stepTokens[stepID] = env.LedgerStep.Usage.TotalTokens
		}
	}
}

func reconcileFoldedTotals(detail *cockpit.RunDetail, stepTokens map[string]int) {
	var sum float64
	for _, phase := range detail.Phases {
		for _, step := range phase.Steps {
			if step.CostUSD > 0 {
				sum += step.CostUSD
			}
		}
	}
	if summedCost := math.Round(sum*100) / 100; summedCost > detail.TotalCostUSD {
		detail.TotalCostUSD = summedCost
	}
	var summedTokens int
	for _, tok := range stepTokens {
		if tok > 0 {
			summedTokens += tok
		}
	}
	if summedTokens > detail.TotalTokens {
		detail.TotalTokens = summedTokens
		detail.TotalTokensLabel = cockpit.FormatTokensCompact(detail.TotalTokens)
	}
}

func applyEnvelopeToRunDetail(
	detail *cockpit.RunDetail,
	env cockpit.StreamEnvelope,
	now time.Time,
	unclosedWait map[string]cockpit.PhaseTransitionPayload,
	streamedSteps map[string]bool,
) {
	switch env.Type {
	case cockpit.EventActivity:
		applyActivityEnvelope(detail, env)
	case cockpit.EventHeartbeat:
		applyHeartbeatEnvelope(detail, env, now)
	case cockpit.EventCostUpdate:
		applyCostEnvelope(detail, env)
	case cockpit.EventLedgerStep:
		applyLedgerStepEnvelope(detail, env, unclosedWait, streamedSteps)
	case cockpit.EventAdversaryFindings:
		applyAdversaryFindingsEnvelope(detail, env)
	case cockpit.EventPhaseTransition:
		applyPhaseTransitionEnvelope(detail, env, unclosedWait, streamedSteps)
	}
}

func applyActivityEnvelope(detail *cockpit.RunDetail, env cockpit.StreamEnvelope) {
	if env.Activity == nil {
		return
	}
	ts := env.Activity.Timestamp
	if ts.IsZero() {
		ts = env.Timestamp
	}
	entry := cockpit.ActivityEntry{
		Timestamp: ts,
		Kind:      string(env.Activity.Kind),
		Summary:   env.Activity.Summary,
		Command:   env.Activity.Command,
		ExitCode:  env.Activity.ExitCode,
	}
	detail.LiveActivity = append(detail.LiveActivity, entry)
	if len(detail.LiveActivity) > maxLiveActivityEntries {
		detail.LiveActivity = detail.LiveActivity[len(detail.LiveActivity)-maxLiveActivityEntries:]
	}
}

func applyHeartbeatEnvelope(detail *cockpit.RunDetail, env cockpit.StreamEnvelope, now time.Time) {
	if env.Heartbeat == nil || strings.EqualFold(detail.RunState, "needs_you") {
		return
	}
	hb := env.Heartbeat
	if state := strings.TrimSpace(string(hb.State)); state != "" {
		detail.HeartbeatState = state
	}
	action := strings.TrimSpace(hb.Action)
	actionKind := strings.ToLower(strings.TrimSpace(hb.ActionKind))
	if action != "" {
		detail.CurrentAction = action
		detail.CurrentActionKind = actionKind
		actionAge := float64(max(hb.ActionSeconds, 0))
		if !env.Timestamp.IsZero() && !now.IsZero() && now.After(env.Timestamp) {
			actionAge += now.Sub(env.Timestamp).Seconds()
		}
		detail.ActionAgeSeconds = math.Round(actionAge*10) / 10
	} else if hb.State == cockpit.HeartbeatQueued || !hb.VMHealthy {
		detail.CurrentAction = ""
		detail.CurrentActionKind = ""
		detail.ActionAgeSeconds = 0
	}
	if hb.IdleSeconds > 0 {
		detail.HeartbeatAgeSeconds = float64(hb.IdleSeconds)
	} else if !env.Timestamp.IsZero() && !now.IsZero() {
		age := max(now.Sub(env.Timestamp).Seconds(), 0)
		detail.HeartbeatAgeSeconds = math.Round(age*10) / 10
	}
	if actionKind != trajectory.ActionKindCIWait && detail.HeartbeatAgeSeconds > cockpit.HeartbeatStalledAfter.Seconds() {
		detail.HeartbeatState = string(cockpit.HeartbeatStalled)
	}
}

func applyCostEnvelope(detail *cockpit.RunDetail, env cockpit.StreamEnvelope) {
	if env.CostUpdate == nil {
		return
	}
	cu := env.CostUpdate
	if cu.TotalCostUSD > detail.TotalCostUSD {
		detail.TotalCostUSD = math.Round(cu.TotalCostUSD*100) / 100
	}
	if cu.TotalTokens > detail.TotalTokens {
		detail.TotalTokens = cu.TotalTokens
		detail.TotalTokensLabel = cockpit.FormatTokensCompact(detail.TotalTokens)
	}
	if cu.StepID == "" {
		return
	}
	phase := findPhaseByKey(detail.Phases, cmp.Or(cu.Phase, env.Phase, detail.ActivePhase))
	if phase == nil {
		return
	}
	for i := range phase.Steps {
		if phase.Steps[i].ID == cu.StepID {
			if cu.StepCostUSD > 0 {
				phase.Steps[i].CostUSD = math.Round(cu.StepCostUSD*100) / 100
			}
			if cu.Model != "" {
				phase.Steps[i].Model = cu.Model
			}
			return
		}
	}
}

func applyLedgerStepEnvelope(
	detail *cockpit.RunDetail,
	env cockpit.StreamEnvelope,
	unclosedWait map[string]cockpit.PhaseTransitionPayload,
	streamedSteps map[string]bool,
) {
	if env.LedgerStep == nil {
		return
	}
	ls := env.LedgerStep
	phase := findPhaseByKey(detail.Phases, cmp.Or(ls.Phase, env.Phase, detail.ActivePhase))
	if phase == nil {
		return
	}
	stepState := normalizeFoldedStepState(ls.State)
	stepID := cmp.Or(strings.TrimSpace(ls.StepID), strings.TrimSpace(ls.Title))
	phase.Steps = pruneSynthesizedWrapperSteps(phase.Key, phase.Steps, stepID, streamedSteps)

	updated := false
	for i := range phase.Steps {
		if phase.Steps[i].ID == stepID || (stepID != "" && strings.EqualFold(phase.Steps[i].Title, ls.Title)) {
			updateLedgerStep(&phase.Steps[i], ls, stepState)
			markStreamedStep(streamedSteps, phase.Key, phase.Steps[i].ID)
			updated = true
			break
		}
	}
	if !updated {
		phase.Steps = append(phase.Steps, cockpit.LedgerStepView{
			ID:              stepID,
			Title:           cockpit.StripRoundClutter(ls.Title),
			Subtitle:        cockpit.StripRoundClutter(ls.Subtitle),
			State:           stepState,
			DurationSeconds: ls.DurationSeconds,
			Model:           ls.Model,
			CostUSD:         math.Round(ls.CostUSD*100) / 100,
		})
		markStreamedStep(streamedSteps, phase.Key, stepID)
	}
	reconcilePostGateLedgerStep(detail, phase, stepState, unclosedWait, streamedSteps)
}

func reconcilePostGateLedgerStep(
	detail *cockpit.RunDetail,
	phase *cockpit.PhaseDetail,
	stepState string,
	unclosedWait map[string]cockpit.PhaseTransitionPayload,
	streamedSteps map[string]bool,
) {
	if stepState == "active" {
		phase.Status = "active"
		detail.ActivePhase = phase.Key
		promotePriorPhasesDone(detail.Phases, phase.Key)
		if strings.EqualFold(detail.RunState, "needs_you") {
			detail.RunState = "active"
		}
		removeGateWaitStep(phase)
		return
	}
	if unclosedWait == nil {
		return
	}
	if waitPT, ok := unclosedWait[phase.Key]; ok && !hasActivePhaseStep(phase.Steps) {
		applyWaitingPhaseTransition(detail, phase, &waitPT, streamedSteps)
	}
}

func promotePriorPhasesDone(phases []cockpit.PhaseDetail, activeKey string) {
	for i := range phases {
		if strings.EqualFold(phases[i].Key, activeKey) {
			return
		}
		if phases[i].Status != "failed" {
			phases[i].Status = "done"
		}
	}
}

func hasActivePhaseStep(steps []cockpit.LedgerStepView) bool {
	for _, s := range steps {
		if s.State == "active" {
			return true
		}
	}
	return false
}

var synthesizedTaskTitles = map[string]bool{
	"Proposal & adversary review": true,
	"Design & adversary review":   true,
	"Author specs & tasks":        true,
	"Author demo plan":            true,
	"Open WIP Draft PR":           true,
	"Implement changes":           true,
	"Verify CI":                   true,
	"Final PR review":             true,
	"Implement bug fix":           true,
	"Open bug fix PR":             true,
	"Auto-merge PR":               true,
}

// synthesizedSharedTitles are projector placeholder titles that also match live
// streamed step titles; only unstreamed (projector-synthesized) copies are pruned.
var synthesizedSharedTitles = map[string]bool{
	"Adversary code review": true,
	"Reproduce bug":         true,
}

// completedWrapperByStepID maps a granular streamed step ID to the coarse
// completed Hatchet task wrapper title it supersedes on page reload.
var completedWrapperByStepID = map[string]string{
	"propose":     "Drafted proposal.md",
	"design":      "Drafted design.md",
	"specs-tasks": "Authored specs & tasks",
	"plan-demo":   "Authored demo-plan.md",
	"implement":   "Implemented changes",
	"ci-and-fix":  "Passed CI verification",
	"code-review": "Completed adversary code review",
	"reproduce":   "Reproduced bug with failing test",
	"fix-bug":     "Implemented bug fix",
}

func markStreamedStep(streamedSteps map[string]bool, phaseKey, stepID string) {
	if streamedSteps == nil || stepID == "" {
		return
	}
	streamedSteps[strings.ToLower(phaseKey)+"\x00"+stepID] = true
}

func isStreamedStep(streamedSteps map[string]bool, phaseKey, stepID string) bool {
	if streamedSteps == nil || stepID == "" {
		return false
	}
	return streamedSteps[strings.ToLower(phaseKey)+"\x00"+stepID]
}

func pruneSynthesizedWrapperSteps(
	phaseKey string,
	steps []cockpit.LedgerStepView,
	incomingStepID string,
	streamedSteps map[string]bool,
) []cockpit.LedgerStepView {
	if len(steps) == 0 {
		return steps
	}
	replacedCompleted := completedWrapperByStepID[strings.ToLower(strings.TrimSpace(incomingStepID))]
	out := steps[:0]
	for _, s := range steps {
		if isSynthesizedWrapperStep(phaseKey, s, replacedCompleted, streamedSteps) {
			continue
		}
		out = append(out, s)
	}
	return out
}

func isSynthesizedWrapperStep(
	phaseKey string,
	s cockpit.LedgerStepView,
	replacedCompleted string,
	streamedSteps map[string]bool,
) bool {
	if isStreamedStep(streamedSteps, phaseKey, s.ID) {
		return false
	}
	if s.CostUSD != 0 || len(s.Findings) != 0 || s.FailureSummary != "" {
		return false
	}
	if synthesizedTaskTitles[s.Title] {
		return true
	}
	if synthesizedSharedTitles[s.Title] {
		return streamedSteps != nil || s.State == "pending"
	}
	return replacedCompleted != "" && s.Title == replacedCompleted
}

func updateLedgerStep(dst *cockpit.LedgerStepView, src *cockpit.LedgerStepPayload, state string) {
	if title := cockpit.StripRoundClutter(src.Title); title != "" {
		dst.Title = title
	}
	if sub := cockpit.StripRoundClutter(src.Subtitle); sub != "" {
		dst.Subtitle = sub
	}
	if state != "" {
		dst.State = state
	}
	if src.DurationSeconds > 0 {
		dst.DurationSeconds = src.DurationSeconds
	}
	if src.Model != "" {
		dst.Model = src.Model
	}
	if src.CostUSD > 0 {
		dst.CostUSD = math.Round(src.CostUSD*100) / 100
	}
}

func applyAdversaryFindingsEnvelope(detail *cockpit.RunDetail, env cockpit.StreamEnvelope) {
	if env.AdversaryFindings == nil {
		return
	}
	af := env.AdversaryFindings
	phase := findPhaseByKey(detail.Phases, cmp.Or(af.Phase, env.Phase, detail.ActivePhase))
	if phase == nil {
		return
	}
	views := convertVerdictFindings(af.Findings)
	stepID := strings.TrimSpace(af.StepID)
	for i := range phase.Steps {
		if stepID != "" && phase.Steps[i].ID == stepID {
			phase.Steps[i].Findings = views
			if af.Model != "" {
				phase.Steps[i].Model = af.Model
			}
			if af.CostUSD > 0 {
				phase.Steps[i].CostUSD = math.Round(af.CostUSD*100) / 100
			}
			if af.Resolution != "" {
				phase.Steps[i].Resolution = af.Resolution
			}
			return
		}
	}
	title := fmt.Sprintf("Adversary Feedback · %d findings addressed", len(views))
	if af.Resolution == cockpit.AdversaryResolutionAutoApprovedMinor && len(views) > 0 {
		title = fmt.Sprintf("Adversary Feedback · %d minor findings ignored by author", len(views))
	} else if len(views) == 0 {
		title = cmp.Or(cockpit.StripRoundClutter(af.Summary), "Adversary Feedback")
	}
	phase.Steps = append(phase.Steps, cockpit.LedgerStepView{
		ID:         cmp.Or(stepID, "adversary-feedback"),
		Title:      title,
		State:      "done",
		Model:      af.Model,
		CostUSD:    math.Round(af.CostUSD*100) / 100,
		Resolution: af.Resolution,
		Findings:   views,
	})
}

func applyPhaseTransitionEnvelope(
	detail *cockpit.RunDetail,
	env cockpit.StreamEnvelope,
	unclosedWait map[string]cockpit.PhaseTransitionPayload,
	streamedSteps map[string]bool,
) {
	if env.PhaseTransition == nil {
		return
	}
	pt := env.PhaseTransition
	phase := findPhaseByKey(detail.Phases, cmp.Or(pt.Phase, env.Phase))
	if phase == nil {
		return
	}
	applyFoldedPRArtifact(detail, phase.Key, pt.PRNumber, pt.PRURL)

	rawState := strings.ToLower(strings.TrimSpace(pt.State))
	if rawState == "waiting" {
		if unclosedWait != nil {
			unclosedWait[phase.Key] = *pt
		}
		applyWaitingPhaseTransition(detail, phase, pt, streamedSteps)
		return
	}
	if unclosedWait != nil {
		delete(unclosedWait, phase.Key)
	}

	state := normalizeFoldedStepState(pt.State)
	if state != "" {
		phase.Status = state
	}
	if state == "active" {
		detail.ActivePhase = phase.Key
		promotePriorPhasesDone(detail.Phases, phase.Key)
		if strings.EqualFold(detail.RunState, "needs_you") {
			detail.RunState = "active"
		}
		detail.CurrentAction = ""
		detail.CurrentActionKind = ""
		detail.ActionAgeSeconds = 0
		removeGateWaitStep(phase)
	}
	if state == "done" {
		detail.CurrentAction = ""
		detail.CurrentActionKind = ""
		detail.ActionAgeSeconds = 0
		completeGateWaitStep(phase, pt.Status)
	}
}

func applyWaitingPhaseTransition(
	detail *cockpit.RunDetail,
	phase *cockpit.PhaseDetail,
	pt *cockpit.PhaseTransitionPayload,
	streamedSteps map[string]bool,
) {
	phase.Status = "active"
	detail.ActivePhase = phase.Key
	promotePriorPhasesDone(detail.Phases, phase.Key)
	detail.RunState = "needs_you"
	detail.HeartbeatState = "idle"
	detail.HeartbeatAgeSeconds = 0
	detail.CurrentAction = ""
	detail.CurrentActionKind = ""
	detail.ActionAgeSeconds = 0

	phase.Steps = pruneSynthesizedWrapperSteps(phase.Key, phase.Steps, "", streamedSteps)
	gateID := "gate-wait-" + phase.Key
	title := cmp.Or(cockpit.StripRoundClutter(pt.Status), "Awaiting Approval")
	subtitle := waitingTransitionSubtitle(pt)

	for i := range phase.Steps {
		if phase.Steps[i].ID == gateID {
			phase.Steps[i].Title = title
			phase.Steps[i].Subtitle = subtitle
			phase.Steps[i].State = "pending"
			return
		}
	}
	phase.Steps = append(phase.Steps, cockpit.LedgerStepView{
		ID:       gateID,
		Title:    title,
		Subtitle: subtitle,
		State:    "pending",
	})
}

func waitingTransitionSubtitle(pt *cockpit.PhaseTransitionPayload) string {
	if pt.NeedsHuman {
		return cockpit.StripRoundClutter(cmp.Or(pt.NeedsHumanReason, pt.Message))
	}
	if pt.PRNumber > 0 {
		return fmt.Sprintf("PR #%d ready for review", pt.PRNumber)
	}
	return cockpit.StripRoundClutter(pt.Message)
}

func removeGateWaitStep(phase *cockpit.PhaseDetail) {
	gateID := "gate-wait-" + phase.Key
	out := phase.Steps[:0]
	for _, s := range phase.Steps {
		if s.ID == gateID {
			continue
		}
		out = append(out, s)
	}
	phase.Steps = out
}

func completeGateWaitStep(phase *cockpit.PhaseDetail, status string) {
	gateID := "gate-wait-" + phase.Key
	for i := range phase.Steps {
		if phase.Steps[i].ID == gateID {
			phase.Steps[i].State = "done"
			if title := cockpit.StripRoundClutter(status); title != "" {
				phase.Steps[i].Title = title
			}
			return
		}
	}
}

func applyFoldedPRArtifact(detail *cockpit.RunDetail, phaseKey string, prNum int, prURL string) {
	trimmedURL := strings.TrimSpace(prURL)
	if prNum <= 0 && trimmedURL == "" {
		return
	}
	kind, prefix := artifactKindForPhase(phaseKey)
	if kind == "" {
		return
	}
	for i := range detail.Artifacts {
		if !strings.EqualFold(detail.Artifacts[i].Kind, kind) {
			continue
		}
		if trimmedURL != "" {
			detail.Artifacts[i].URL = trimmedURL
			detail.Artifacts[i].Available = true
		}
		if prNum > 0 && detail.Artifacts[i].Available {
			detail.Artifacts[i].Label = fmt.Sprintf("%s #%d", prefix, prNum)
		}
		return
	}
}

func artifactKindForPhase(phaseKey string) (kind, prefix string) {
	switch strings.ToLower(strings.TrimSpace(phaseKey)) {
	case "proposal":
		return "proposal", "Proposal"
	case "design":
		return "design", "Design"
	case "final_pr", "ci_merge", "ci_and_merge", "build", "fix":
		return "code", "Code"
	default:
		return "", ""
	}
}

func findPhaseByKey(phases []cockpit.PhaseDetail, key string) *cockpit.PhaseDetail {
	target := strings.ToLower(strings.TrimSpace(key))
	if target == "" {
		return nil
	}
	for i := range phases {
		if strings.EqualFold(phases[i].Key, target) || strings.EqualFold(phases[i].Label, target) {
			return &phases[i]
		}
	}
	return nil
}

func normalizeFoldedStepState(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "running", "active", "in_progress":
		return "active"
	case "done", "completed", "succeeded":
		return "done"
	case "failed", "error":
		return "failed"
	case "pending", "queued":
		return "pending"
	default:
		return ""
	}
}

func convertVerdictFindings(findings []trajectory.VerdictFinding) []cockpit.AdversaryFindingView {
	if len(findings) == 0 {
		return nil
	}
	out := make([]cockpit.AdversaryFindingView, 0, len(findings))
	for _, f := range findings {
		msg := cockpit.StripRoundClutter(f.Message)
		if msg == "" {
			continue
		}
		out = append(out, cockpit.AdversaryFindingView{
			Severity: strings.ToLower(strings.TrimSpace(f.Severity)),
			Path:     strings.TrimSpace(f.Path),
			Line:     f.Line,
			Message:  msg,
		})
	}
	return out
}
