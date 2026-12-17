package linear

import (
	"regexp"
	"strings"
)

var (
	// Matches a closing verb preceded by start-of-line or a non-identifier/path character,
	// followed by optional closing markdown emphasis/colon and a delimiter before an issue ID.
	// Group 1 captures the matched verb.
	closingVerbRe = regexp.MustCompile(
		`(?i)(?:^|[^A-Za-z0-9_/-])(closes?|closed|fix(?:es|ed)?|resolves?|resolved)` +
			`(?:[ \t]*:[ \t]*[*_]{0,2}[ \t]*|[*_]{0,2}[ \t]*:[ \t]*|[*_]{0,2}[ \t]+)`,
	)

	// Matches a single Linear issue token anchored at the start of a slice:
	//   - Markdown link: [SAC-564](url), [<SAC-564>](url), [`SAC-564`](url), [**SAC-564**](url)
	//   - Plain or formatted token: SAC-564, `SAC-564`, **SAC-564**, *SAC-564*, __SAC-564__, _SAC-564_, **`SAC-564`**, <SAC-564>
	// Group 1 captures the issue ID inside a markdown link; Group 2 captures a plain/formatted issue ID.
	closingIssueTokenRe = regexp.MustCompile(
		`^(?:` +
			`\[[ \t]*(?:[*_` + "`" + `<]{0,3})[ \t]*([A-Za-z][A-Za-z0-9]{0,9}-[1-9][0-9]*)(?:(?:[^A-Za-z0-9_\-\]][^\]]*)?)\]\([^)\s]+\)` +
			`|` +
			`(?:[*_` + "`" + `<]{0,3})([A-Za-z][A-Za-z0-9]{0,9}-[1-9][0-9]*)(?:[*_` + "`" + `>]{0,3})` +
			`)`,
	)

	// Matches a chain separator between consecutive issue tokens governed by a single closing verb:
	//   ", ", ", and ", ", & ", " and ", " & "
	closingChainSepRe = regexp.MustCompile(`(?i)^(?:[ \t]*,[ \t]*(?:(?:and|&)[ \t]+)?|[ \t]+(?:and|&)[ \t]+)`)

	// Extracts the immediately preceding word before a closing verb to guard against negations
	// such as "do not close SAC-500" or "won't fix SAC-500".
	precedingWordRe = regexp.MustCompile(`([A-Za-z']+)[^A-Za-z0-9']*?$`)
)

// IsTerminalState reports whether st represents a completed or canceled Linear workflow state.
// When st.Type is empty, it falls back to matching "done", "canceled", or "cancelled" by name.
func IsTerminalState(st WorkflowState) bool {
	stType := strings.ToLower(strings.TrimSpace(st.Type))
	if stType != "" {
		return stType == "completed" || stType == "canceled"
	}
	stName := strings.ToLower(strings.TrimSpace(st.Name))
	return stName == "done" || stName == "canceled" || stName == "cancelled"
}

// IsBacklogOrTriageState reports whether st represents a Linear Backlog or Triage state
// (matching either State.Type or case-insensitive State.Name).
func IsBacklogOrTriageState(st WorkflowState) bool {
	switch strings.ToLower(strings.TrimSpace(st.Type)) {
	case "backlog", "triage":
		return true
	}
	switch strings.ToLower(strings.TrimSpace(st.Name)) {
	case "backlog", "triage":
		return true
	}
	return false
}

// ParseClosingIssueIDs deterministically extracts Linear issue identifiers governed by
// closing directives (close/closes/closed, fix/fixes/fixed, resolve/resolves/resolved)
// from a Markdown issue description.
//
// Identifiers are normalized to uppercase, deduplicated preserving first-seen order,
// exclude selfID (case-insensitive), and ignore fenced code blocks (``` or ~~~).
func ParseClosingIssueIDs(description, selfID string) []string {
	if strings.TrimSpace(description) == "" {
		return nil
	}
	normSelf := strings.ToUpper(strings.TrimSpace(selfID))
	seen := make(map[string]struct{})
	var (
		out      []string
		fenceCh  byte
		fenceLen int
	)

	normalized := strings.ReplaceAll(description, "\r\n", "\n")
	for line := range strings.SplitSeq(normalized, "\n") {
		if ch, n, ok := parseFenceLine(line, fenceCh, fenceLen); ok {
			if fenceCh == 0 {
				fenceCh, fenceLen = ch, n
			} else {
				fenceCh, fenceLen = 0, 0
			}
			continue
		}
		if fenceCh != 0 {
			continue
		}
		for _, id := range parseClosingLineIDs(line) {
			if id == normSelf {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out
}

func parseFenceLine(line string, activeCh byte, activeLen int) (byte, int, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	rest := trimmed[n:]
	if activeCh == 0 {
		// CommonMark info strings on backtick fences cannot contain backticks.
		if ch == '`' && strings.ContainsRune(rest, '`') {
			return 0, 0, false
		}
		return ch, n, true
	}
	if ch == activeCh && n >= activeLen && strings.TrimSpace(rest) == "" {
		return ch, n, true
	}
	return 0, 0, false
}

func parseClosingLineIDs(line string) []string {
	var ids []string
	pos := 0
	for pos < len(line) {
		loc := closingVerbRe.FindStringSubmatchIndex(line[pos:])
		if loc == nil {
			break
		}
		verbStart := pos + loc[2]
		verbEnd := pos + loc[3]
		afterSep := pos + loc[1]

		if isNegatedClosingVerb(line[:verbStart]) {
			pos = verbEnd
			continue
		}

		id, consumed, ok := parseClosingIssueToken(line[afterSep:])
		if !ok {
			pos = verbEnd
			continue
		}
		ids = append(ids, id)
		pos = afterSep + consumed

		for pos < len(line) {
			sep := closingChainSepRe.FindStringIndex(line[pos:])
			if sep == nil {
				break
			}
			nextStart := pos + sep[1]
			nextID, nextConsumed, nextOK := parseClosingIssueToken(line[nextStart:])
			if !nextOK {
				break
			}
			ids = append(ids, nextID)
			pos = nextStart + nextConsumed
		}
	}
	return ids
}

func isNegatedClosingVerb(prefix string) bool {
	trimmed := strings.TrimRight(prefix, " \t*_")
	if trimmed == "" {
		return false
	}
	m := precedingWordRe.FindStringSubmatch(trimmed)
	if len(m) != 2 {
		return false
	}
	// Only treat as negation if only whitespace/emphasis separated the word from the verb.
	tail := trimmed[len(trimmed)-len(m[0])+len(m[1]):]
	if strings.Trim(tail, " \t*_") != "" {
		return false
	}
	switch strings.ToLower(m[1]) {
	case "not", "don't", "doesn't", "won't", "never":
		return true
	default:
		return false
	}
}

func parseClosingIssueToken(s string) (string, int, bool) {
	loc := closingIssueTokenRe.FindStringSubmatchIndex(s)
	if loc == nil {
		return "", 0, false
	}
	end := loc[1]
	if end < len(s) && isIssueTokenContinuationByte(s[end]) {
		return "", 0, false
	}
	var rawID string
	if loc[2] >= 0 {
		rawID = s[loc[2]:loc[3]]
	} else if loc[4] >= 0 {
		rawID = s[loc[4]:loc[5]]
	}
	if rawID == "" {
		return "", 0, false
	}
	return strings.ToUpper(rawID), end, true
}

func isIssueTokenContinuationByte(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == '-'
}
