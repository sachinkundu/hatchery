package jsonrepair

import "testing"

func TestRepairPreservesValidJSON(t *testing.T) {
	t.Parallel()
	valid := `{"verdict":"approve","summary":"All good (\n\t\"\\\/\b\f\r\u0041)","issues":["a (1)","b (2)"],"findings":[{"line":10}]}`
	if got := Repair(valid); got != valid {
		t.Fatalf("Repair mutated valid JSON:\n got: %s\nwant: %s", got, valid)
	}
	if got := RepairWithQuotes(valid); got != valid {
		t.Fatalf("RepairWithQuotes mutated valid JSON:\n got: %s\nwant: %s", got, valid)
	}
}

func TestUnmarshalRepairsCommonLLMSyntaxTypos(t *testing.T) {
	t.Parallel()

	type sample struct {
		Verdict  string   `json:"verdict"`
		Summary  string   `json:"summary"`
		Issues   []string `json:"issues"`
		Findings []struct {
			Line int `json:"line"`
		} `json:"findings"`
	}

	cases := []struct {
		name         string
		raw          string
		wantVerdict  string
		wantIssues   int
		wantFindings int
		wantErr      bool
	}{
		{
			name:         "paren closing array (SAC-503)",
			raw:          `{"verdict":"approve","summary":"ok","issues":["a","b (covered by test)"),"findings":[{"line":10}]}`,
			wantVerdict:  "approve",
			wantIssues:   2,
			wantFindings: 1,
		},
		{
			name:         "stray paren after closed array before next key",
			raw:          `{"verdict":"approve","summary":"ok","issues":["a"]), "findings":[{"line":10}]}`,
			wantVerdict:  "approve",
			wantIssues:   1,
			wantFindings: 1,
		},
		{
			name:         "paren closing root object",
			raw:          `{"verdict":"approve","summary":"ok")`,
			wantVerdict:  "approve",
			wantIssues:   0,
			wantFindings: 0,
		},
		{
			name:         "brace closing array and bracket closing object",
			raw:          `{"verdict":"revise","summary":"fix","issues":["a"},"findings":[{"line":7]]}`,
			wantVerdict:  "revise",
			wantIssues:   1,
			wantFindings: 1,
		},
		{
			name:         "trailing commas in array and object",
			raw:          `{"verdict":"approve","summary":"ok","issues":["a","b",],"findings":[{"line":1,},],}`,
			wantVerdict:  "approve",
			wantIssues:   2,
			wantFindings: 1,
		},
		{
			name:         "invalid backslash escapes and raw control chars in strings",
			raw:          "{\"verdict\":\"revise\",\"summary\":\"Use \\(code)\nand\tcheck \\S+\",\"issues\":[\"line1\nline2\"]}",
			wantVerdict:  "revise",
			wantIssues:   1,
			wantFindings: 0,
		},
		{
			name:         "unescaped inner double quotes in object value",
			raw:          `{"verdict":"revise","summary":"Fix "Eligible" filter, compare "a", "b" carefully","issues":["Check "foo" in bar"]}`,
			wantVerdict:  "revise",
			wantIssues:   1,
			wantFindings: 0,
		},
		{
			name:    "truncated string still errors",
			raw:     `{"verdict":"approve","summary":"unterminated`,
			wantErr: true,
		},
		{
			name:    "truncated container missing root closer still errors",
			raw:     `{"verdict":"approve","issues":["a"}`,
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got sample
			err := Unmarshal(tc.raw, &got)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %+v", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Unmarshal failed: %v", err)
			}
			if got.Verdict != tc.wantVerdict {
				t.Fatalf("Verdict = %q, want %q", got.Verdict, tc.wantVerdict)
			}
			if len(got.Issues) != tc.wantIssues {
				t.Fatalf("len(Issues) = %d, want %d (%v)", len(got.Issues), tc.wantIssues, got.Issues)
			}
			if len(got.Findings) != tc.wantFindings {
				t.Fatalf("len(Findings) = %d, want %d", len(got.Findings), tc.wantFindings)
			}
		})
	}
}

func TestDecodeLeadingObjectWithTrailingProse(t *testing.T) {
	t.Parallel()

	input := `{"verdict":"approve","issues":["ok (note)")} (trailing prose with "unmatched quote and parens)`
	raw, _, ok := DecodeLeadingObject(input)
	if !ok {
		t.Fatalf("expected DecodeLeadingObject to succeed")
	}
	var got struct {
		Verdict string   `json:"verdict"`
		Issues  []string `json:"issues"`
	}
	if err := Unmarshal(string(raw), &got); err != nil {
		t.Fatalf("unmarshal decoded raw: %v", err)
	}
	if got.Verdict != "approve" || len(got.Issues) != 1 || got.Issues[0] != "ok (note)" {
		t.Fatalf("unexpected decoded payload: %+v", got)
	}
}
