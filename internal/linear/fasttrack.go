package linear

import (
	"slices"
	"strings"
	"unicode"
)

type fastTrackCommentIntent int

const (
	fastTrackIntentNone fastTrackCommentIntent = iota
	fastTrackIntentFull
	fastTrackIntentFastTrack
)

var (
	// explicitFullDevFlowPhrases always request the full OpenSpec dev-flow regardless of surrounding wording.
	explicitFullDevFlowPhrases = []string{
		"no fast track",
		"not fast track",
		"not a fast track",
		"dont fast track",
		"do not fast track",
		"dont use fast track",
		"do not use fast track",
		"shouldnt fast track",
		"should not fast track",
		"shouldnt use fast track",
		"should not use fast track",
		"skip fast track",
		"avoid fast track",
		"disable fast track",
		"without fast track",
		"instead of fast track",
		"no fasttrack",
		"not fasttrack",
		"dont fasttrack",
		"do not fasttrack",
		"skip fasttrack",
		"no short circuit",
		"not short circuit",
		"dont short circuit",
		"do not short circuit",
		"shouldnt short circuit",
		"should not short circuit",
		"avoid short circuit",
		"without short circuit",
		"no shortcircuit",
		"dont shortcircuit",
		"do not shortcircuit",
	}

	// positiveFullDevFlowPhrases request full dev-flow unless negated in the same clause
	// (e.g. "no need for full dev flow" or "skip proposal").
	positiveFullDevFlowPhrases = []string{
		"full dev flow",
		"full devflow",
		"full workflow",
		"full flow",
		"full cycle",
		"full openspec",
		"full spec",
		"full planning",
		"full process",
		"regular dev flow",
		"standard dev flow",
		"normal dev flow",
		"complete dev flow",
		"use openspec",
		"run openspec",
		"needs openspec",
		"need openspec",
		"with openspec",
		"needs proposal",
		"need proposal",
		"needs a proposal",
		"need a proposal",
		"want proposal",
		"want a proposal",
		"proposal and design",
		"proposal pr",
		"design pr",
		"design review",
		"plan review",
		"needs planning",
		"need planning",
		"go through planning",
		"review mockups",
		"review mockup",
		"review the design",
		"review proposal",
	}

	// positiveFastTrackPhrases allow a later human comment to explicitly re-confirm fast-track.
	positiveFastTrackPhrases = []string{
		"fast track is fine",
		"fast track is ok",
		"fast track is okay",
		"use fast track",
		"run fast track",
		"go with fast track",
		"keep fast track",
		"stick with fast track",
		"ok to fast track",
		"okay to fast track",
		"fasttrack is fine",
		"use fasttrack",
	}

	clauseNegationPrefixes = []string{
		"no need for",
		"no need to",
		"dont need",
		"do not need",
		"doesnt need",
		"does not need",
		"not need",
		"dont want",
		"do not want",
		"doesnt want",
		"does not want",
		"no",
		"not",
		"dont",
		"do not",
		"shouldnt",
		"should not",
		"skip",
		"avoid",
		"without",
	}
)

// EvaluateFastTrackCommentOverride inspects human-authored comments chronologically to determine
// whether a human requested the full OpenSpec dev-flow instead of the Improvement fast-track lane.
// Bot comments (including Hatchery comments) are ignored. When multiple human comments express an
// explicit workflow preference, the latest comment wins.
func EvaluateFastTrackCommentOverride(comments []Comment, appActorID string) (bool, string) {
	if len(comments) == 0 {
		return false, ""
	}
	ordered := slices.Clone(comments)
	slices.SortStableFunc(ordered, func(a, b Comment) int {
		return strings.Compare(a.CreatedAt, b.CreatedAt)
	})

	overrideFull := false
	matchedExcerpt := ""
	for _, c := range ordered {
		if isBotComment(c, appActorID) {
			continue
		}
		body := strings.TrimSpace(c.Body)
		if body == "" {
			continue
		}
		switch classifyFastTrackCommentIntent(body) {
		case fastTrackIntentFull:
			overrideFull = true
			matchedExcerpt = formatCommentExcerpt(body, 140)
		case fastTrackIntentFastTrack:
			overrideFull = false
			matchedExcerpt = ""
		}
	}
	return overrideFull, matchedExcerpt
}

func classifyFastTrackCommentIntent(body string) fastTrackCommentIntent {
	intent := fastTrackIntentNone
	for _, clause := range splitCommentClauses(body) {
		norm := normalizeIntentClause(clause)
		if norm == "" {
			continue
		}
		if clauseMatchesAny(norm, explicitFullDevFlowPhrases, false) ||
			clauseMatchesAny(norm, positiveFullDevFlowPhrases, true) {
			intent = fastTrackIntentFull
			continue
		}
		if clauseMatchesAny(norm, positiveFastTrackPhrases, true) {
			intent = fastTrackIntentFastTrack
		}
	}
	return intent
}

func splitCommentClauses(body string) []string {
	return strings.FieldsFunc(body, func(r rune) bool {
		switch r {
		case '\n', '\r', '.', ';', '!', '?':
			return true
		default:
			return false
		}
	})
}

// normalizeIntentClause lowercases text, removes apostrophes inside contractions (don't -> dont),
// and replaces punctuation/hyphens/underscores with single spaces so word-boundary phrase matching works.
func normalizeIntentClause(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	prevSpace := true
	for _, r := range strings.ToLower(raw) {
		switch {
		case r == '\'' || r == '’':
			// Collapse contractions ("don't" -> "dont", "doesn't" -> "doesnt").
			continue
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			prevSpace = false
		default:
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
		}
	}
	return strings.TrimSpace(b.String())
}

func clauseMatchesAny(norm string, phrases []string, respectNegation bool) bool {
	padded := " " + norm + " "
	for _, phrase := range phrases {
		needle := " " + phrase + " "
		before, _, found := strings.Cut(padded, needle)
		if !found {
			continue
		}
		if respectNegation && hasNegationBefore(strings.TrimSpace(before)) {
			continue
		}
		return true
	}
	return false
}

func hasNegationBefore(prefix string) bool {
	if prefix == "" {
		return false
	}
	words := strings.Fields(prefix)
	for len(words) > 0 {
		last := words[len(words)-1]
		if last == "a" || last == "an" || last == "the" {
			words = words[:len(words)-1]
			continue
		}
		break
	}
	if len(words) == 0 {
		return false
	}
	if len(words) > 4 {
		words = words[len(words)-4:]
	}
	tail := strings.Join(words, " ")
	for _, neg := range clauseNegationPrefixes {
		if tail == neg || strings.HasSuffix(tail, " "+neg) {
			return true
		}
	}
	return false
}

func formatCommentExcerpt(body string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(body), " ")
	if maxRunes <= 0 {
		return collapsed
	}
	runes := []rune(collapsed)
	if len(runes) <= maxRunes {
		return collapsed
	}
	return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
}
