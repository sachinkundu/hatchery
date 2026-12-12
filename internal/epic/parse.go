package epic

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

type rawPlannerEnvelope struct {
	Summary          *string         `json:"summary"`
	Edges            json.RawMessage `json:"edges"`
	Leaves           json.RawMessage `json:"leaves"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	Response         string          `json:"response"`
}

// ParsePlannerOutput parses and validates a RoleEpicPlanner JSON verdict from raw JSON,
// markdown code-fenced output, or CLI structured_output/response envelopes.
func ParsePlannerOutput(raw []byte) (PlannerOutput, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return PlannerOutput{}, errors.New("epic: empty planner output")
	}

	parsed, err := extractPlannerJSON(trimmed)
	if err != nil {
		return PlannerOutput{}, fmt.Errorf("epic: parse planner output JSON: %w", err)
	}
	return normalizeAndValidatePlannerOutput(parsed)
}

func extractPlannerJSON(text string) (PlannerOutput, error) {
	if out, ok, err := tryDecodePlannerCandidate(text); err != nil {
		return PlannerOutput{}, err
	} else if ok {
		return out, nil
	}

	if out, ok, err := extractFromCodeFences(text); err != nil {
		return PlannerOutput{}, err
	} else if ok {
		return out, nil
	}

	for _, rawLine := range slices.Backward(strings.Split(text, "\n")) {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		if out, ok, err := tryDecodePlannerCandidate(line); err != nil {
			return PlannerOutput{}, err
		} else if ok {
			return out, nil
		}
	}

	if out, ok, err := extractBalancedJSONObject(text); err != nil {
		return PlannerOutput{}, err
	} else if ok {
		return out, nil
	}

	return PlannerOutput{}, errors.New("no valid epic plan JSON object found")
}

func tryDecodePlannerCandidate(candidate string) (PlannerOutput, bool, error) {
	env, ok := probePlannerEnvelope(candidate)
	if !ok {
		return PlannerOutput{}, false, nil
	}

	if len(env.StructuredOutput) > 0 && strings.TrimSpace(string(env.StructuredOutput)) != "null" {
		if nested, nestedOK, err := tryDecodePlannerCandidate(string(env.StructuredOutput)); err != nil || nestedOK {
			return nested, nestedOK, err
		}
	}
	if strings.TrimSpace(env.Response) != "" && env.Summary == nil && len(env.Edges) == 0 && len(env.Leaves) == 0 {
		out, found := decodePlannerFromText(env.Response)
		return out, found, nil
	}

	if env.Summary == nil && len(env.Edges) == 0 && len(env.Leaves) == 0 {
		return PlannerOutput{}, false, nil
	}

	var out PlannerOutput
	if err := unmarshalWithEscapeRepair(candidate, &out); err != nil {
		return PlannerOutput{}, false, err
	}
	return out, true, nil
}

func probePlannerEnvelope(candidate string) (rawPlannerEnvelope, bool) {
	var env rawPlannerEnvelope
	return env, unmarshalWithEscapeRepair(candidate, &env) == nil
}

func decodePlannerFromText(text string) (PlannerOutput, bool) {
	out, err := extractPlannerJSON(strings.TrimSpace(text))
	return out, err == nil
}

func extractFromCodeFences(text string) (PlannerOutput, bool, error) {
	var (
		best    PlannerOutput
		found   bool
		lastErr error
	)
	rest := text
	for {
		_, afterOpen, ok := strings.Cut(rest, "```")
		if !ok {
			break
		}
		_, body, ok := strings.Cut(afterOpen, "\n")
		if !ok {
			break
		}
		block, afterClose, ok := strings.Cut(body, "```")
		if !ok {
			break
		}
		rest = afterClose
		if out, ok, err := tryDecodePlannerCandidate(strings.TrimSpace(block)); err != nil {
			lastErr = err
		} else if ok {
			best = out
			found = true
		}
	}
	if found {
		return best, true, nil
	}
	return PlannerOutput{}, false, lastErr
}

func extractBalancedJSONObject(text string) (PlannerOutput, bool, error) {
	var (
		best    PlannerOutput
		found   bool
		lastErr error
	)
	for start := 0; start < len(text); start++ {
		if text[start] != '{' {
			continue
		}
		end := findMatchingObjectEnd(text, start)
		if end < 0 {
			continue
		}
		if out, ok, err := tryDecodePlannerCandidate(text[start : end+1]); err != nil {
			lastErr = err
		} else if ok {
			best = out
			found = true
		}
	}
	if found {
		return best, true, nil
	}
	return PlannerOutput{}, false, lastErr
}

func findMatchingObjectEnd(s string, start int) int {
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		ch := s[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			switch ch {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func unmarshalWithEscapeRepair[T any](raw string, dst *T) error {
	var candidate T
	err := json.Unmarshal([]byte(raw), &candidate)
	if err == nil {
		*dst = candidate
		return nil
	}
	repaired := repairInvalidJSONEscapes(raw)
	if repaired == raw {
		return err
	}
	var repairedCandidate T
	if repairErr := json.Unmarshal([]byte(repaired), &repairedCandidate); repairErr == nil {
		*dst = repairedCandidate
		return nil
	}
	return err
}

func repairInvalidJSONEscapes(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inString := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !inString {
			b.WriteByte(ch)
			if ch == '"' {
				inString = true
			}
			continue
		}
		switch ch {
		case '"':
			b.WriteByte(ch)
			inString = false
		case '\\':
			i += writeRepairedEscape(&b, s, i)
		default:
			b.WriteByte(ch)
		}
	}
	return b.String()
}

func writeRepairedEscape(b *strings.Builder, s string, idx int) int {
	if idx+1 >= len(s) {
		b.WriteString(`\\`)
		return 0
	}
	next := s[idx+1]
	switch next {
	case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		b.WriteByte('\\')
		b.WriteByte(next)
		return 1
	case 'u':
		if hasFourHexDigits(s, idx+2) {
			b.WriteString(s[idx : idx+6])
			return 5
		}
	}
	b.WriteString(`\\`)
	b.WriteByte(next)
	return 1
}

func hasFourHexDigits(s string, start int) bool {
	if start+4 > len(s) {
		return false
	}
	for i := start; i < start+4; i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func normalizeAndValidatePlannerOutput(in PlannerOutput) (PlannerOutput, error) {
	out := PlannerOutput{
		Summary: strings.TrimSpace(in.Summary),
	}
	if len(in.Edges) > 0 {
		out.Edges = make([]PlannerEdge, 0, len(in.Edges))
		for i, edge := range in.Edges {
			kind := EdgeKind(strings.ToLower(strings.TrimSpace(string(edge.Kind))))
			if kind == "" {
				kind = EdgeLogical
			}
			if !kind.IsValid() {
				return PlannerOutput{}, fmt.Errorf("epic: invalid edge kind %q at edges[%d]", edge.Kind, i)
			}
			out.Edges = append(out.Edges, PlannerEdge{
				From:   canonicalID(edge.From),
				To:     canonicalID(edge.To),
				Kind:   kind,
				Reason: strings.TrimSpace(edge.Reason),
			})
		}
	}
	if len(in.Leaves) > 0 {
		out.Leaves = make([]PlannerLeaf, 0, len(in.Leaves))
		for i, leaf := range in.Leaves {
			mode := LeafMode(strings.ToLower(strings.TrimSpace(string(leaf.Mode))))
			if mode != "" && !mode.IsValid() {
				return PlannerOutput{}, fmt.Errorf("epic: invalid leaf mode %q at leaves[%d]", leaf.Mode, i)
			}
			out.Leaves = append(out.Leaves, PlannerLeaf{
				IssueID:       canonicalID(leaf.IssueID),
				Mode:          mode,
				ScopeBoundary: strings.TrimSpace(leaf.ScopeBoundary),
			})
		}
	}
	return out, nil
}
