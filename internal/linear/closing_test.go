package linear

import (
	"slices"
	"testing"
)

func TestParseClosingIssueIDs(t *testing.T) {
	tests := []struct {
		name   string
		desc   string
		selfID string
		want   []string
	}{
		{
			name:   "empty description",
			desc:   "   \n\t  ",
			selfID: "SAC-569",
			want:   nil,
		},
		{
			name:   "plain verbs with and without colons",
			desc:   "Closes SAC-501\nFixes: SAC-502\nResolves SAC-503\nclose sac-504\nfixed: SAC-505\nresolved SAC-506\nclosed SAC-507\nfix SAC-508\nresolve SAC-509",
			selfID: "SAC-999",
			want:   []string{"SAC-501", "SAC-502", "SAC-503", "SAC-504", "SAC-505", "SAC-506", "SAC-507", "SAC-508", "SAC-509"},
		},
		{
			name:   "backticks, bold, italic, and angle brackets",
			desc:   "Closes `SAC-564`\nFixes **SAC-565**\nResolves *SAC-566*\n**Closes:** __SAC-567__\n**Fixes**: **`SAC-568`**\nCloses <SAC-570>",
			selfID: "SAC-569",
			want:   []string{"SAC-564", "SAC-565", "SAC-566", "SAC-567", "SAC-568", "SAC-570"},
		},
		{
			name: "markdown links",
			desc: "- Closes [SAC-564](https://linear.app/team/issue/SAC-564/remove-subtitle)\n" +
				"- Fixes [<SAC-565>](https://linear.app/team/issue/SAC-565)\n" +
				"- Resolves [`SAC-566`](https://linear.app/team/issue/SAC-566)\n" +
				"- Closes [SAC-567: Extra title](https://linear.app/team/issue/SAC-567)",
			selfID: "SAC-569",
			want:   []string{"SAC-564", "SAC-565", "SAC-566", "SAC-567"},
		},
		{
			name: "headings, list items, inline and parenthetical",
			desc: "### 1. Remove subtitle — Closes `SAC-564`\n" +
				"- Closes SAC-501\n" +
				"Polish header spacing (fixes SAC-502) and button copy.\n" +
				"Fixes:SAC-503.",
			selfID: "SAC-569",
			want:   []string{"SAC-564", "SAC-501", "SAC-502", "SAC-503"},
		},
		{
			name: "comma and and-separated chains",
			desc: "Closes SAC-564, SAC-565\n" +
				"Fixes SAC-566 and SAC-567\n" +
				"Resolves `SAC-568`, `SAC-570`, and [SAC-571](https://linear.app/team/issue/SAC-571)\n" +
				"Closes SAC-572 & SAC-573",
			selfID: "SAC-569",
			want:   []string{"SAC-564", "SAC-565", "SAC-566", "SAC-567", "SAC-568", "SAC-570", "SAC-571", "SAC-572", "SAC-573"},
		},
		{
			name: "chains do not spill into random prose IDs",
			desc: "Closes SAC-564 and SAC-565, see also SAC-700 for historical background.\n" +
				"Fixes SAC-566. Related to SAC-701 and mentions SAC-702.\n" +
				"This fixes the crash reported in SAC-703.\n" +
				"See SAC-704 for context; prefix SAC-705; enclose SAC-706; hot-fix SAC-707; https://example.com/fixes/SAC-708.",
			selfID: "SAC-569",
			want:   []string{"SAC-564", "SAC-565", "SAC-566"},
		},
		{
			name: "multiple directives on one line",
			desc: "Closes SAC-564, fixes SAC-565; resolves SAC-566",
			want: []string{"SAC-564", "SAC-565", "SAC-566"},
		},
		{
			name:   "deduplicates preserving first-seen order and excludes self case-insensitively",
			desc:   "Closes sac-565\nFixes SAC-569\nResolves SAC-564\nCloses SAC-565 and sac-569 and SAC-564",
			selfID: "sac-569",
			want:   []string{"SAC-565", "SAC-564"},
		},
		{
			name: "ignores fenced code blocks (backticks and tildes)",
			desc: "Real directive: Closes SAC-564\n" +
				"```markdown\n" +
				"Closes SAC-901\n" +
				"Fixes SAC-902, SAC-903\n" +
				"```\n" +
				"~~~text\n" +
				"Resolves SAC-904\n" +
				"~~~\n" +
				"After fence: Fixes SAC-565\n" +
				"  ````go\n" +
				"  // Closes SAC-905\n" +
				"  ```\n" +
				"  // Still inside 4-backtick fence: Fixes SAC-906\n" +
				"  ````\n" +
				"Final: Resolves SAC-566",
			selfID: "SAC-569",
			want:   []string{"SAC-564", "SAC-565", "SAC-566"},
		},
		{
			name: "ignores negated verbs and malformed IDs",
			desc: "Do not close SAC-901.\n" +
				"Explicitly won't fix SAC-902.\n" +
				"Does not resolve SAC-903.\n" +
				"Fixes SAC-000\n" +
				"Closes SAC-564a\n" +
				"Closes SAC-564-sub\n" +
				"Closes [SAC-564a](https://linear.app/team/issue/SAC-564)\n" +
				"Actually closes SAC-568.",
			selfID: "SAC-569",
			want:   []string{"SAC-568"},
		},
		{
			name: "supports CRLF and alphanumeric team keys",
			desc: "Closes IOS2-42\r\nFixes A-1 and ENG9-100\r\n",
			want: []string{"IOS2-42", "A-1", "ENG9-100"},
		},
		{
			name: "inline triple backticks on single line is not a fence",
			desc: "Use ```foo``` then Closes SAC-564",
			want: []string{"SAC-564"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseClosingIssueIDs(tc.desc, tc.selfID)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("ParseClosingIssueIDs() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsTerminalAndBacklogOrTriageState(t *testing.T) {
	terminalCases := []struct {
		state WorkflowState
		want  bool
	}{
		{WorkflowState{Type: "completed", Name: "Done"}, true},
		{WorkflowState{Type: "canceled", Name: "Duplicate"}, true},
		{WorkflowState{Type: "started", Name: "In Progress"}, false},
		{WorkflowState{Type: "backlog", Name: "Backlog"}, false},
		{WorkflowState{Type: "", Name: "Done"}, true},
		{WorkflowState{Type: "", Name: "Canceled"}, true},
		{WorkflowState{Type: "", Name: "Cancelled"}, true},
		{WorkflowState{Type: "", Name: "Todo"}, false},
		{WorkflowState{Type: "started", Name: "Done"}, false},
	}
	for _, tc := range terminalCases {
		if got := IsTerminalState(tc.state); got != tc.want {
			t.Errorf("IsTerminalState(%+v) = %v, want %v", tc.state, got, tc.want)
		}
	}

	backlogCases := []struct {
		state WorkflowState
		want  bool
	}{
		{WorkflowState{Type: "backlog", Name: "Backlog"}, true},
		{WorkflowState{Type: "triage", Name: "Triage"}, true},
		{WorkflowState{Type: "backlog", Name: "Icebox"}, true},
		{WorkflowState{Type: "", Name: "Backlog"}, true},
		{WorkflowState{Type: "", Name: "triage"}, true},
		{WorkflowState{Type: "unstarted", Name: "Todo"}, false},
		{WorkflowState{Type: "started", Name: "In Progress"}, false},
		{WorkflowState{Type: "completed", Name: "Done"}, false},
	}
	for _, tc := range backlogCases {
		if got := IsBacklogOrTriageState(tc.state); got != tc.want {
			t.Errorf("IsBacklogOrTriageState(%+v) = %v, want %v", tc.state, got, tc.want)
		}
	}
}
