package epic

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"hatchery/internal/jsonrepair"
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
		raw, advance, ok := jsonrepair.DecodeLeadingObject(text[start:])
		if !ok {
			continue
		}
		if out, ok, err := tryDecodePlannerCandidate(string(raw)); err != nil {
			lastErr = err
		} else if ok {
			best = out
			found = true
		}
		if advance > 0 {
			start += advance
		}
	}
	if found {
		return best, true, nil
	}
	return PlannerOutput{}, false, lastErr
}

func unmarshalWithEscapeRepair[T any](raw string, dst *T) error {
	return jsonrepair.Unmarshal(raw, dst)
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
