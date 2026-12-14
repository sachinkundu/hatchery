package jsonrepair

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Repair fixes deterministic, non-destructive LLM JSON syntax errors without
// fabricating missing closing tokens at EOF:
//   - invalid backslash escapes inside JSON string literals (e.g. \( or \S)
//   - raw unescaped control characters (< 0x20) inside string literals
//   - mismatched closing delimiters (e.g. ')' closing '[' or '{', '}' closing '[', ']' closing '{')
//   - stray ')' inserted before an object member comma at root depth
//   - trailing commas immediately before ']', '}', or ')'
//
// Valid JSON is returned byte-for-byte unchanged.
func Repair(s string) string {
	r := repairState{s: s}
	return r.run()
}

// RepairWithQuotes performs all Repair transformations and additionally escapes
// unescaped double quotes inside JSON string values when the following token
// cannot validly follow a closing quote in the current container context.
func RepairWithQuotes(s string) string {
	r := repairState{s: s, repairQuotes: true}
	return r.run()
}

// Unmarshal decodes raw JSON into dst, retrying with Repair and then
// RepairWithQuotes if strict json.Unmarshal fails. When all attempts fail, the
// original json.Unmarshal error is returned.
func Unmarshal[T any](raw string, dst *T) error {
	var candidate T
	err := json.Unmarshal([]byte(raw), &candidate)
	if err == nil {
		*dst = candidate
		return nil
	}
	repaired := Repair(raw)
	if repaired != raw {
		var repairedCandidate T
		if json.Unmarshal([]byte(repaired), &repairedCandidate) == nil {
			*dst = repairedCandidate
			return nil
		}
	}
	repairedQuotes := RepairWithQuotes(raw)
	if repairedQuotes != raw && repairedQuotes != repaired {
		var quoteCandidate T
		if json.Unmarshal([]byte(repairedQuotes), &quoteCandidate) == nil {
			*dst = quoteCandidate
			return nil
		}
	}
	return err
}

// DecodeLeadingObject decodes a leading JSON value from text (typically sliced
// at '{'), retrying with Repair and RepairWithQuotes when strict decoding
// fails. On the strict path, advance is the byte offset of the last byte
// consumed so callers can skip over the decoded object.
func DecodeLeadingObject(text string) (json.RawMessage, int, bool) {
	dec := json.NewDecoder(strings.NewReader(text))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err == nil {
		return raw, int(dec.InputOffset()) - 1, true
	}
	repaired := Repair(text)
	if repaired != text {
		if decoded, ok := decodeSingleRaw(repaired); ok {
			return decoded, 0, true
		}
	}
	repairedQuotes := RepairWithQuotes(text)
	if repairedQuotes != text && repairedQuotes != repaired {
		if decoded, ok := decodeSingleRaw(repairedQuotes); ok {
			return decoded, 0, true
		}
	}
	return nil, 0, false
}

func decodeSingleRaw(s string) (json.RawMessage, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return nil, false
	}
	return raw, true
}

type repairState struct {
	s            string
	repairQuotes bool
	b            strings.Builder
	stack        []byte
	inString     bool
	isKey        bool
	rootOpened   bool
	lastToken    byte
}

func (r *repairState) run() string {
	r.b.Grow(len(r.s))
	for i := 0; i < len(r.s); i++ {
		if r.rootOpened && len(r.stack) == 0 && !r.inString {
			r.b.WriteString(r.s[i:])
			break
		}
		if r.inString {
			i += r.stepString(i)
			continue
		}
		r.stepOutside(i)
	}
	return r.b.String()
}

func (r *repairState) stepString(i int) int {
	ch := r.s[i]
	switch {
	case ch == '"':
		if r.repairQuotes && !r.isClosingQuote(i) {
			r.b.WriteString(`\"`)
			return 0
		}
		r.b.WriteByte('"')
		r.inString = false
		r.isKey = false
		r.lastToken = '"'
		return 0
	case ch == '\\':
		return writeRepairedEscape(&r.b, r.s, i)
	case ch < 0x20:
		writeEscapedControl(&r.b, ch)
		return 0
	default:
		r.b.WriteByte(ch)
		return 0
	}
}

func (r *repairState) stepOutside(i int) {
	ch := r.s[i]
	switch ch {
	case '"':
		r.inString = true
		r.isKey = r.expectObjectKey()
		r.b.WriteByte('"')
	case '{', '[':
		r.rootOpened = true
		r.stack = append(r.stack, ch)
		r.lastToken = ch
		r.b.WriteByte(ch)
	case '}', ']', ')':
		r.writeCloser(i, ch)
	case ',':
		if len(r.stack) > 0 && isTrailingComma(r.s, i+1) {
			return
		}
		r.lastToken = ','
		r.b.WriteByte(',')
	default:
		if !isJSONSpace(ch) {
			r.lastToken = ch
		}
		r.b.WriteByte(ch)
	}
}

func (r *repairState) expectObjectKey() bool {
	if len(r.stack) == 0 || r.stack[len(r.stack)-1] != '{' {
		return false
	}
	return r.lastToken == '{' || r.lastToken == ','
}

func (r *repairState) writeCloser(i int, ch byte) {
	if len(r.stack) == 0 {
		r.b.WriteByte(ch)
		return
	}
	if ch == ')' && len(r.stack) == 1 && r.stack[0] == '{' && isFollowedByObjectMember(r.s, i+1) {
		return
	}
	open := r.stack[len(r.stack)-1]
	r.stack = r.stack[:len(r.stack)-1]
	if open == '{' {
		r.lastToken = '}'
		r.b.WriteByte('}')
		return
	}
	r.lastToken = ']'
	r.b.WriteByte(']')
}

func (r *repairState) isClosingQuote(i int) bool {
	next := skipJSONSpace(r.s, i+1)
	if len(r.stack) == 0 {
		return next >= len(r.s)
	}
	if next >= len(r.s) {
		return false
	}
	if r.isKey {
		return r.s[next] == ':'
	}
	ch := r.s[next]
	if ch == '}' || ch == ']' || ch == ')' {
		return true
	}
	if ch != ',' {
		return false
	}
	afterComma := skipJSONSpace(r.s, next+1)
	if afterComma >= len(r.s) {
		return false
	}
	if r.stack[len(r.stack)-1] == '{' {
		return isObjectCommaFollower(r.s, afterComma)
	}
	return isArrayCommaFollower(r.s, afterComma)
}

func isFollowedByObjectMember(s string, start int) bool {
	next := skipJSONSpace(s, start)
	if next >= len(s) || s[next] != ',' {
		return false
	}
	afterComma := skipJSONSpace(s, next+1)
	return isLikelyObjectKey(s, afterComma)
}

func isTrailingComma(s string, start int) bool {
	next := skipJSONSpace(s, start)
	if next >= len(s) {
		return false
	}
	return s[next] == ']' || s[next] == '}' || s[next] == ')'
}

func isObjectCommaFollower(s string, idx int) bool {
	ch := s[idx]
	if ch == '}' || ch == ']' || ch == ')' {
		return true
	}
	return isLikelyObjectKey(s, idx)
}

func isLikelyObjectKey(s string, idx int) bool {
	if idx >= len(s) || s[idx] != '"' {
		return false
	}
	for i := idx + 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '\n', '\r':
			return false
		case '"':
			after := skipJSONSpace(s, i+1)
			return after < len(s) && s[after] == ':'
		}
	}
	return false
}

func isArrayCommaFollower(s string, idx int) bool {
	switch s[idx] {
	case '"', '{', '[', '-', ']', '}', ')', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return true
	case 't':
		return hasJSONKeyword(s, idx, "true")
	case 'f':
		return hasJSONKeyword(s, idx, "false")
	case 'n':
		return hasJSONKeyword(s, idx, "null")
	default:
		return false
	}
}

func hasJSONKeyword(s string, idx int, kw string) bool {
	if !strings.HasPrefix(s[idx:], kw) {
		return false
	}
	end := idx + len(kw)
	if end >= len(s) {
		return true
	}
	ch := s[end]
	return isJSONSpace(ch) || ch == ',' || ch == ']' || ch == '}' || ch == ')'
}

func writeRepairedEscape(b *strings.Builder, s string, i int) int {
	if i+1 >= len(s) {
		b.WriteString(`\\`)
		return 0
	}
	next := s[i+1]
	if isValidJSONSimpleEscape(next) {
		b.WriteByte('\\')
		b.WriteByte(next)
		return 1
	}
	if next == 'u' && hasFourASCIIHexDigits(s, i+2) {
		b.WriteString(s[i : i+6])
		return 5
	}
	b.WriteString(`\\`)
	b.WriteByte(next)
	return 1
}

func writeEscapedControl(b *strings.Builder, ch byte) {
	switch ch {
	case '\n':
		b.WriteString(`\n`)
	case '\r':
		b.WriteString(`\r`)
	case '\t':
		b.WriteString(`\t`)
	default:
		fmt.Fprintf(b, `\u%04x`, ch)
	}
}

func isValidJSONSimpleEscape(b byte) bool {
	switch b {
	case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		return true
	default:
		return false
	}
}

func hasFourASCIIHexDigits(s string, start int) bool {
	if start+4 > len(s) {
		return false
	}
	for j := start; j < start+4; j++ {
		if !isASCIIHexDigit(s[j]) {
			return false
		}
	}
	return true
}

func isASCIIHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func skipJSONSpace(s string, i int) int {
	for i < len(s) && isJSONSpace(s[i]) {
		i++
	}
	return i
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}
