package epic

import (
	"strings"
	"testing"
)

func TestParsePlannerOutput_FormatsAndEnvelopes(t *testing.T) {
	t.Run("raw JSON with normalization and escape repair", func(t *testing.T) {
		raw := []byte(`{
  "summary": "  Two waves with token store prerequisite.  ",
  "edges": [
    {"from": "sac-501", "to": "sac-503", "kind": "LOGICAL", "reason": "  SAC-503 imports TokenStore  "},
    {"from": "sac-502", "to": "sac-503", "kind": "", "reason": "default kind fallback"}
  ],
  "leaves": [
    {"issue_id": "sac-501", "mode": "DEV_FLOW", "scope_boundary": "Owns internal/token/**; guard \@Environment(\.accessibilityReduceMotion)"},
    {"issue_id": "sac-502", "mode": "", "scope_boundary": "  Owns cmd/cli/**  "}
  ]
}`)
		got, err := ParsePlannerOutput(raw)
		if err != nil {
			t.Fatalf("ParsePlannerOutput(raw) error: %v", err)
		}
		if got.Summary != "Two waves with token store prerequisite." {
			t.Errorf("Summary = %q", got.Summary)
		}
		if len(got.Edges) != 2 {
			t.Fatalf("len(Edges) = %d, want 2", len(got.Edges))
		}
		if got.Edges[0].From != "SAC-501" || got.Edges[0].To != "SAC-503" || got.Edges[0].Kind != EdgeLogical {
			t.Errorf("Edges[0] = %+v", got.Edges[0])
		}
		if got.Edges[1].Kind != EdgeLogical {
			t.Errorf("Edges[1].Kind = %q, want default %q", got.Edges[1].Kind, EdgeLogical)
		}
		if len(got.Leaves) != 2 || got.Leaves[0].IssueID != "SAC-501" || got.Leaves[0].Mode != ModeDevFlow {
			t.Fatalf("Leaves = %+v", got.Leaves)
		}
		if !strings.Contains(got.Leaves[0].ScopeBoundary, `\@Environment(\.accessibilityReduceMotion)`) {
			t.Errorf("ScopeBoundary escape repair mismatch: %q", got.Leaves[0].ScopeBoundary)
		}
		if got.Leaves[1].Mode != "" || got.Leaves[1].ScopeBoundary != "Owns cmd/cli/**" {
			t.Errorf("Leaves[1] = %+v", got.Leaves[1])
		}
	})

	t.Run("fenced JSON surrounded by prose", func(t *testing.T) {
		fenced := []byte("Here is my analysis:\n\n```text\nignore me\n```\n\n```json\n{\n  \"summary\": \"Fenced plan\",\n  \"edges\": [{\"from\": \"SAC-1\", \"to\": \"SAC-2\", \"kind\": \"file_collision\", \"reason\": \"both rewrite router.go\"}],\n  \"leaves\": [{\"issue_id\": \"SAC-1\", \"mode\": \"dev_flow\", \"scope_boundary\": \"router.go\"}]\n}\n```\nDone.")
		got, err := ParsePlannerOutput(fenced)
		if err != nil {
			t.Fatalf("ParsePlannerOutput(fenced) error: %v", err)
		}
		if got.Summary != "Fenced plan" || len(got.Edges) != 1 || got.Edges[0].Kind != EdgeFileCollision {
			t.Fatalf("fenced output = %+v", got)
		}
	})

	t.Run("trailing single-line JSON and balanced embedded JSON", func(t *testing.T) {
		singleLine := []byte("Checked all files.\n{\"summary\":\"Single line\",\"edges\":[],\"leaves\":[]}")
		got1, err := ParsePlannerOutput(singleLine)
		if err != nil || got1.Summary != "Single line" {
			t.Fatalf("single-line = (%+v, %v)", got1, err)
		}

		embedded := []byte("Analysis prefix {\"unrelated\": 1} and final verdict: {\n  \"summary\": \"Balanced multi-line\",\n  \"edges\": [],\n  \"leaves\": [\n    {\"issue_id\": \"SAC-9\", \"mode\": \"manual_ops\", \"scope_boundary\": \"Cloudflare DNS\"}\n  ]\n} trailing note.")
		got2, err := ParsePlannerOutput(embedded)
		if err != nil || got2.Summary != "Balanced multi-line" || len(got2.Leaves) != 1 || got2.Leaves[0].Mode != ModeManualOps {
			t.Fatalf("embedded = (%+v, %v)", got2, err)
		}
	})

	t.Run("CLI structured_output and response envelopes", func(t *testing.T) {
		structuredEnv := []byte(`{"structured_output": {"summary": "From structured_output", "edges": [], "leaves": []}, "response": "ignored"}`)
		got1, err := ParsePlannerOutput(structuredEnv)
		if err != nil || got1.Summary != "From structured_output" {
			t.Fatalf("structured_output envelope = (%+v, %v)", got1, err)
		}

		responseEnv := []byte(`{"structured_output": null, "response": "Plan:\n` + "```json\\n{\\\"summary\\\":\\\"From response\\\",\\\"edges\\\":[],\\\"leaves\\\":[]}\\n```" + `"}`)
		got2, err := ParsePlannerOutput(responseEnv)
		if err != nil || got2.Summary != "From response" {
			t.Fatalf("response envelope = (%+v, %v)", got2, err)
		}
	})

	t.Run("unicode escape preserved during invalid escape repair", func(t *testing.T) {
		raw := []byte(`{"summary": "Unicode \u2192 arrow and invalid \q escape", "edges": [], "leaves": []}`)
		got, err := ParsePlannerOutput(raw)
		if err != nil {
			t.Fatalf("ParsePlannerOutput(unicode+invalid escape): %v", err)
		}
		if !strings.Contains(got.Summary, "→") || !strings.Contains(got.Summary, `\q`) {
			t.Errorf("Summary = %q", got.Summary)
		}
	})
}

func TestParsePlannerOutput_ErrorsAndValidation(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name:    "empty",
			raw:     "   \n\t ",
			wantErr: "empty planner output",
		},
		{
			name:    "no JSON",
			raw:     "I could not find any dependencies.",
			wantErr: "no valid epic plan JSON object found",
		},
		{
			name:    "unrelated JSON object",
			raw:     `{"verdict": "approve", "feedback": "looks good"}`,
			wantErr: "no valid epic plan JSON object found",
		},
		{
			name:    "invalid edge kind",
			raw:     `{"summary": "bad", "edges": [{"from": "SAC-1", "to": "SAC-2", "kind": "unknown_kind", "reason": "x"}], "leaves": []}`,
			wantErr: `invalid edge kind "unknown_kind"`,
		},
		{
			name:    "invalid leaf mode",
			raw:     `{"summary": "bad", "edges": [], "leaves": [{"issue_id": "SAC-1", "mode": "yolo_flow", "scope_boundary": "x"}]}`,
			wantErr: `invalid leaf mode "yolo_flow"`,
		},
		{
			name:    "wrong edges type in JSON",
			raw:     `{"summary": "bad", "edges": "not-an-array", "leaves": []}`,
			wantErr: "parse planner output JSON",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParsePlannerOutput([]byte(tc.raw))
			if err == nil {
				t.Fatalf("ParsePlannerOutput(%s) succeeded, want error containing %q", tc.name, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ParsePlannerOutput(%s) error = %q, want substring %q", tc.name, err.Error(), tc.wantErr)
			}
		})
	}

	if EdgeKind("unknown").IsValid() || EdgeHuman.IsInferred() || !EdgeBugAfterFeature.IsInferred() {
		t.Errorf("unexpected EdgeKind validation methods")
	}
	if LeafMode("unknown").IsValid() || !ModeBugVerifyAfterFeatures.IsValid() {
		t.Errorf("unexpected LeafMode validation methods")
	}
}
