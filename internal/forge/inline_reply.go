package forge

import (
	"encoding/json"
	"strings"
)

// ParsedInlineReply represents a single structured per-comment reply emitted by an agent.
type ParsedInlineReply struct {
	CommentID int64  `json:"comment_id"`
	Status    string `json:"status,omitempty"` // "fixed", "wont_fix", "acknowledged"
	Body      string `json:"body"`
}

// FormatInlineCommentReply normalizes an inline review comment reply with a crisp
// status prefix (**Fixed:**, **Won't fix:**, or **Acknowledged:**) without double-prefixing.
func FormatInlineCommentReply(status, body string) string {
	text := strings.TrimSpace(body)
	if text == "" {
		return ""
	}
	lower := strings.ToLower(text)
	if strings.HasPrefix(lower, "**fixed:") || strings.HasPrefix(lower, "fixed:") ||
		strings.HasPrefix(lower, "**won't fix:") || strings.HasPrefix(lower, "won't fix:") ||
		strings.HasPrefix(lower, "**wont fix:") || strings.HasPrefix(lower, "wont fix:") ||
		strings.HasPrefix(lower, "**acknowledged:") || strings.HasPrefix(lower, "acknowledged:") {
		return text
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "fixed":
		return "**Fixed:** " + text
	case "wont_fix", "wontfix", "won't_fix", "not_fixed":
		return "**Won't fix:** " + text
	case "acknowledged", "ack", "answered":
		return "**Acknowledged:** " + text
	default:
		return text
	}
}

// BuildReviewCommentReplies matches structured agent replies against the original
// human inline review comments by CommentID, and attaches fallbackBody for any
// inline comment that the agent omitted so every thread receives a visible reply.
func BuildReviewCommentReplies(inlineComments []PRReviewComment, parsed []ParsedInlineReply, fallbackBody string) []ReviewCommentReply {
	if len(inlineComments) == 0 {
		return nil
	}
	byID := make(map[int64]ParsedInlineReply, len(parsed))
	for _, p := range parsed {
		if p.CommentID > 0 && strings.TrimSpace(p.Body) != "" {
			byID[p.CommentID] = p
		}
	}
	defaultBody := strings.TrimSpace(fallbackBody)
	if defaultBody == "" {
		defaultBody = "**Acknowledged:** Addressed in this update — see the PR summary comment for details."
	}

	out := make([]ReviewCommentReply, 0, len(inlineComments))
	seen := make(map[int64]bool, len(inlineComments))
	for _, ic := range inlineComments {
		if ic.ID <= 0 || seen[ic.ID] {
			continue
		}
		seen[ic.ID] = true
		body := defaultBody
		if matched, ok := byID[ic.ID]; ok {
			if formatted := FormatInlineCommentReply(matched.Status, matched.Body); formatted != "" {
				body = formatted
			}
		}
		out = append(out, ReviewCommentReply{
			CommentID: ic.ID,
			CommitID:  strings.TrimSpace(ic.CommitID),
			Path:      strings.TrimSpace(ic.Path),
			Line:      ic.Line,
			OldLine:   ic.OriginalLine,
			Body:      body,
		})
	}
	return out
}

// ExtractCommentRepliesBlock parses and strips a fenced ```comment-replies JSON array
// from a free-form Markdown agent reply, returning the cleaned summary and parsed entries.
func ExtractCommentRepliesBlock(raw string) (string, []ParsedInlineReply) {
	const fence = "```comment-replies"
	start := strings.Index(raw, fence)
	if start < 0 {
		return strings.TrimSpace(raw), nil
	}
	afterFence := raw[start+len(fence):]
	nl := strings.IndexByte(afterFence, '\n')
	if nl < 0 {
		return strings.TrimSpace(raw), nil
	}
	contentStart := start + len(fence) + nl + 1
	endRel := strings.Index(raw[contentStart:], "\n```")
	if endRel < 0 {
		if strings.HasSuffix(strings.TrimSpace(raw[contentStart:]), "```") {
			endRel = strings.LastIndex(raw[contentStart:], "```")
		} else {
			return strings.TrimSpace(raw), nil
		}
	}
	jsonPayload := strings.TrimSpace(raw[contentStart : contentStart+endRel])
	var parsed []ParsedInlineReply
	if err := json.Unmarshal([]byte(jsonPayload), &parsed); err != nil {
		return strings.TrimSpace(raw), nil
	}
	blockEnd := contentStart + endRel
	if strings.HasPrefix(raw[blockEnd:], "\n```") {
		blockEnd += len("\n```")
	} else if strings.HasPrefix(raw[blockEnd:], "```") {
		blockEnd += len("```")
	}
	cleaned := strings.TrimSpace(strings.TrimSpace(raw[:start]) + "\n\n" + strings.TrimSpace(raw[blockEnd:]))
	return cleaned, parsed
}
