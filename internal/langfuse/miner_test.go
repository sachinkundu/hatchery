package langfuse

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestListObservationsV2PaginationAndFilters(t *testing.T) {
	pk := "pk-lf-obs"
	sk := "sk-lf-obs"
	from := time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)

	var seenQueries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/public/v2/observations" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		seenQueries = append(seenQueries, r.URL.RawQuery)
		q := r.URL.Query()
		if q.Get("fields") != "core,basic,time,io,metadata,model,usage" {
			t.Fatalf("fields = %q", q.Get("fields"))
		}
		switch q.Get("cursor") {
		case "":
			_, _ = w.Write([]byte(`{
				"data":[{"id":"obs-1","traceId":"t1","type":"AGENT","name":"agy.code-review","userId":"sachin/hatchery-test","sessionId":"s1","startTime":"2026-12-08T01:00:00Z"}],
				"meta":{"cursor":"cur-2"}
			}`))
		case "cur-2":
			_, _ = w.Write([]byte(`{
				"data":[{"id":"obs-2","traceId":"t2","type":"AGENT","name":"agy.ci-fix","userId":"sachin/hatchery-test","sessionId":"s2","startTime":"2026-12-08T02:00:00Z"}],
				"meta":{"cursor":""}
			}`))
		default:
			t.Fatalf("unexpected cursor %q", q.Get("cursor"))
		}
	}))
	defer srv.Close()

	client, err := NewClient(Config{BaseURL: srv.URL, PublicKey: pk, SecretKey: sk})
	if err != nil {
		t.Fatal(err)
	}

	got, err := client.ListObservationsV2(context.Background(), ObsV2Filter{
		FromStartTime: &from,
		ToStartTime:   &to,
		Type:          "AGENT",
		UserID:        "sachin/hatchery-test",
		Limit:         50,
	})
	if err != nil {
		t.Fatalf("ListObservationsV2: %v", err)
	}
	if len(got) != 2 || got[0].ID != "obs-1" || got[1].ID != "obs-2" {
		t.Fatalf("unexpected observations: %+v", got)
	}
	if len(seenQueries) != 2 || !strings.Contains(seenQueries[0], "userId=sachin%2Fhatchery-test") {
		t.Fatalf("unexpected queries: %v", seenQueries)
	}

	var nilClient *Client
	if _, err := nilClient.ListObservationsV2(context.Background(), ObsV2Filter{}); err == nil {
		t.Fatal("expected nil client error")
	}
}

func TestListScoresV2DirectAndEventsOnlyMetricsFallback(t *testing.T) {
	pk := "pk-lf-scr"
	sk := "sk-lf-scr"

	t.Run("direct v2 scores pagination", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/public/v2/scores" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.URL.Query().Get("cursor") == "" {
				_, _ = w.Write([]byte(`{"data":[{"id":"s1","traceId":"t1","name":"ci_first_pass","value":0}],"meta":{"cursor":"p2"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"s2","traceId":"t2","name":"human_pr_revisions","value":1}],"meta":{}}`))
		}))
		defer srv.Close()

		client, err := NewClient(Config{BaseURL: srv.URL, PublicKey: pk, SecretKey: sk})
		if err != nil {
			t.Fatal(err)
		}
		scores, err := client.ListScoresV2(context.Background(), ScoreV2Filter{})
		if err != nil {
			t.Fatalf("ListScoresV2 direct: %v", err)
		}
		if len(scores) != 2 || scores[0].Name != "ci_first_pass" || scores[1].Name != "human_pr_revisions" {
			t.Fatalf("unexpected scores: %+v", scores)
		}
	})

	t.Run("events_only 404 falls back to v2 metrics scores-numeric", func(t *testing.T) {
		from := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
		to := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/public/v2/scores":
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"This endpoint is not available on deployments running in Langfuse v4 events_only mode."}`))
			case "/api/public/v2/metrics":
				rawQ := r.URL.Query().Get("query")
				if !strings.Contains(rawQ, `"view":"scores-numeric"`) {
					t.Fatalf("unexpected metrics query: %s", rawQ)
				}
				_, _ = w.Write([]byte(`{"data":[{"name":"ci_first_pass","sessionId":"","traceId":"trace-ci-fail","avg_value":0},{"name":"human_pr_revisions","sessionId":"sess-2","traceId":"trace-pr-rev","avg_value":2}]}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		client, err := NewClient(Config{BaseURL: srv.URL, PublicKey: pk, SecretKey: sk})
		if err != nil {
			t.Fatal(err)
		}
		scores, err := client.ListScoresV2(context.Background(), ScoreV2Filter{
			FromTimestamp: &from,
			ToTimestamp:   &to,
		})
		if err != nil {
			t.Fatalf("ListScoresV2 fallback: %v", err)
		}
		if len(scores) != 2 || scores[0].TraceID != "trace-ci-fail" || scores[0].Value != 0 || scores[1].Value != 2 {
			t.Fatalf("unexpected fallback scores: %+v", scores)
		}
	})

	var nilClient *Client
	if _, err := nilClient.ListScoresV2(context.Background(), ScoreV2Filter{}); err == nil {
		t.Fatal("expected nil client error")
	}
}

func TestBuildFrictionDigestsAndBoundedMarshal(t *testing.T) {
	now := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)

	t.Run("empty window produces no digests", func(t *testing.T) {
		digests := BuildFrictionDigests(nil, nil, MineOptions{Now: now})
		if len(digests) != 0 {
			t.Fatalf("expected 0 digests, got %d", len(digests))
		}
	})

	t.Run("below threshold single non-severe occurrence does not trigger action", func(t *testing.T) {
		obs := []ObservationV2{
			{
				ID:        "a1",
				TraceID:   "tr-1",
				Type:      "AGENT",
				Name:      "agy.implement",
				UserID:    "sachin/hatchery-test",
				SessionID: "sess-1",
				StartTime: now.Add(-2 * time.Hour),
				Metadata: map[string]any{
					"attributes.hatchery.stage":             "implement",
					"attributes.hatchery.cycle":             1,
					"attributes.hatchery.tool_error_count":  1,
					"attributes.hatchery.instructions_read": []any{"AGENTS.md"},
				},
			},
			{
				ID:                  "t1",
				TraceID:             "tr-1",
				ParentObservationID: "a1",
				Type:                "TOOL",
				Name:                "run_command",
				Input:               map[string]any{"CommandLine": "go test ./..."},
				Output:              "Command exited with code 1.",
			},
		}
		digests := BuildFrictionDigests(obs, nil, MineOptions{Now: now, MinPatternOccurrences: 2})
		if len(digests) != 1 || digests[0].ActionRequired {
			t.Fatalf("expected ActionRequired=false for single occurrence, got %+v", digests)
		}
	})

	t.Run("clusters recurring tool errors, multi-cycle loops, severe scores, and ignores evals", func(t *testing.T) {
		leaked := "ghp_" + strings.Repeat("a1b2", 6)
		obs := []ObservationV2{
			// Eval run should be ignored.
			{
				ID:          "eval-1",
				TraceID:     "tr-eval",
				Type:        "AGENT",
				Name:        "agy.eval.tier-a-openspec-propose-routing",
				Environment: "experiment",
				SessionID:   "baseline-initial",
				Metadata:    map[string]any{"attributes.hatchery.tool_error_count": 3},
			},
			// Session 1: tool error + skipped instructions + multi-cycle review revise
			{
				ID:        "a1",
				TraceID:   "tr-1",
				Type:      "AGENT",
				Name:      "agy.code-review",
				UserID:    "sachin/hatchery-test",
				SessionID: "sess-1",
				StartTime: now.Add(-4 * time.Hour),
				Output:    "verdict revise with token " + leaked,
				Metadata: map[string]any{
					"attributes.hatchery.stage":             "code-review",
					"attributes.hatchery.cycle":             2,
					"attributes.hatchery.issue_id":          "SAC-101",
					"attributes.hatchery.review_verdict":    "revise",
					"attributes.hatchery.tool_error_count":  1,
					"attributes.hatchery.instructions_read": []any{},
					"attributes.hatchery.skills_read":       []any{"s1", "s2", "s3", "s4"},
				},
			},
			{
				ID:                  "tool-1",
				TraceID:             "tr-1",
				ParentObservationID: "a1",
				Type:                "TOOL",
				Name:                "run_command",
				Input:               map[string]any{"CommandLine": "golangci-lint run ./..."},
				Output:              "Command exited with code 1.\nbearer secretBearerToken1234",
			},
			// Session 2: same failing tool pattern + severe CI score
			{
				ID:        "a2",
				TraceID:   "tr-2",
				Type:      "AGENT",
				Name:      "agy.ci-fix",
				UserID:    "sachin/hatchery-test",
				SessionID: "sess-2",
				StartTime: now.Add(-1 * time.Hour),
				Metadata: map[string]any{
					"attributes.hatchery.stage":             "ci-fix",
					"attributes.hatchery.cycle":             2,
					"attributes.hatchery.issue_id":          "SAC-102",
					"attributes.hatchery.tool_error_count":  1,
					"attributes.hatchery.instructions_read": []any{"AGENTS.md"},
				},
			},
			{
				ID:                  "tool-2",
				TraceID:             "tr-2",
				ParentObservationID: "a2",
				Type:                "TOOL",
				Name:                "run_command",
				Input:               `{"CommandLine":"golangci-lint run ./..."}`,
				Output:              "Command exited with code 2.",
			},
		}
		scores := []ScoreV2{
			{TraceID: "tr-2", Name: ScoreCIFirstPass, Value: 0, Comment: "lint failed Bearer mySecretTok999"},
			{TraceID: "tr-1", Name: ScoreHumanPRRevisions, Value: 1, Comment: "add unit tests"},
		}

		digests := BuildFrictionDigests(obs, scores, MineOptions{
			Now:                   now,
			LookbackHours:         24,
			MinPatternOccurrences: 2,
		})
		if len(digests) != 1 {
			t.Fatalf("len(digests) = %d, want 1", len(digests))
		}
		d := digests[0]
		if !d.ActionRequired || d.Repo != "sachin/hatchery-test" || d.TotalSessions != 2 {
			t.Fatalf("unexpected digest header: %+v", d)
		}

		encoded, err := MarshalBoundedDigest(d, 2048)
		if err != nil {
			t.Fatalf("MarshalBoundedDigest: %v", err)
		}
		if len(encoded) > 2048 {
			t.Fatalf("bounded digest length = %d > 2048", len(encoded))
		}
		raw := string(encoded)
		if strings.Contains(raw, leaked) || strings.Contains(raw, "mySecretTok999") {
			t.Fatalf("expected secrets scrubbed from digest:\n%s", raw)
		}
		for _, wantKey := range []string{
			"score:ci_first_pass_zero",
			"score:human_pr_revisions",
			"tool_error:run_command:golangci-lint run",
		} {
			if !strings.Contains(raw, wantKey) {
				t.Errorf("digest missing expected cluster %q:\n%s", wantKey, raw)
			}
		}
	})

	t.Run("oversized digest truncates cleanly under 128 KiB", func(t *testing.T) {
		var clusters []FrictionCluster
		for i := range 25 {
			clusters = append(clusters, FrictionCluster{
				Kind:        "tool_error",
				Key:         "k-" + string(rune('a'+i)),
				Title:       strings.Repeat("x", 400),
				Occurrences: 3,
				Examples: []FrictionExample{
					{Summary: strings.Repeat("y", 400)},
					{Summary: strings.Repeat("z", 400)},
					{Summary: strings.Repeat("w", 400)},
				},
			})
		}
		d := FrictionDigest{
			Repo:           "sachin/hatchery",
			ActionRequired: true,
			Clusters:       clusters,
		}
		raw, err := MarshalBoundedDigest(d, 4096)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > 4096 {
			t.Fatalf("len(raw) = %d > 4096", len(raw))
		}
		var roundtrip FrictionDigest
		if err := json.Unmarshal(raw, &roundtrip); err != nil {
			t.Fatalf("invalid bounded JSON: %v", err)
		}
	})
}

func TestClientMineFrictionDigestsIntegration(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/public/v2/observations":
			_, _ = w.Write([]byte(`{"data":[{"id":"o1","traceId":"tr1","type":"AGENT","name":"agy.explore","userId":"sachin/hatchery-test","sessionId":"s1","metadata":{"attributes.hatchery.stage":"explore","attributes.hatchery.cycle":2}}],"meta":{}}`))
		case "/api/public/v2/scores":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"events_only"}`))
		case "/api/public/v2/metrics":
			_, _ = w.Write([]byte(`{"data":[{"name":"ci_first_pass","sessionId":"","traceId":"tr1","avg_value":0}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := NewClient(Config{BaseURL: srv.URL, PublicKey: "pk", SecretKey: "sk"})
	if err != nil {
		t.Fatal(err)
	}
	digests, err := client.MineFrictionDigests(context.Background(), MineOptions{
		Repos: []string{"sachin/hatchery-test"},
	})
	if err != nil {
		t.Fatalf("MineFrictionDigests: %v", err)
	}
	if len(digests) != 1 || !digests[0].ActionRequired {
		t.Fatalf("unexpected digests: %+v", digests)
	}
}
