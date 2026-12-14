package trajectory

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	// RedactedPlaceholder replaces any scrubbed credential or secret token.
	RedactedPlaceholder = "[REDACTED]"

	// MaxSpanIOBytes caps individual input/output attribute strings on OTLP spans.
	MaxSpanIOBytes = 32768

	// MaxATIFBytes caps serialized on-disk ATIF JSON documents (2 MiB).
	MaxATIFBytes = 2 << 20
)

var (
	bearerTokenPattern           = regexp.MustCompile(`(?i)\b(Bearer)\s+[A-Za-z0-9._~+/=-]{4,}`)
	basicTokenPattern            = regexp.MustCompile(`(?i)\b(Basic)\s+[A-Za-z0-9+/=_-]{4,}`)
	githubPATPattern             = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9_]{8,}|github_pat_[A-Za-z0-9_]{8,})\b`)
	langfuseKeyPattern           = regexp.MustCompile(`\b(?:sk|pk)-lf-[A-Za-z0-9_-]{6,}\b`)
	linearKeyPattern             = regexp.MustCompile(`\blin_(?:api|oauth)_[A-Za-z0-9_-]{6,}\b`)
	meliousKeyPattern            = regexp.MustCompile(`\bsk-mel-[A-Za-z0-9_-]{6,}\b`)
	goKeyringBase64Pattern       = regexp.MustCompile(`go-keyring-base64:[A-Za-z0-9+/=]+`)
	secretEnvDoubleQuotedPattern = regexp.MustCompile(`(?i)\b(MELIOUS_API_KEY|EXA_API_KEY|MOBBIN_OAUTH_TOKEN)="((?:[^"\\]|\\.)+)"`)
	secretEnvSingleQuotedPattern = regexp.MustCompile(`(?i)\b(MELIOUS_API_KEY|EXA_API_KEY|MOBBIN_OAUTH_TOKEN)='([^']+)'`)
	urlUserInfoPattern           = regexp.MustCompile(`(https?://)[^/\s:@]+:[^/\s@]+@`)

	jsonSecretPattern = regexp.MustCompile(
		`(?i)"(access_token|refresh_token|id_token|client_secret|api_key|apikey|melious_api_key|exa_api_key|exaapikey|mobbin_oauth_token|password|authorization)"(\s*:\s*)"([^"\\]*(?:\\.[^"\\]*)*)"`,
	)
	escapedJSONSecretPattern = regexp.MustCompile(
		`(?i)\\"(access_token|refresh_token|id_token|client_secret|api_key|apikey|melious_api_key|exa_api_key|exaapikey|mobbin_oauth_token|password|authorization)\\"(\s*:\s*)\\"([^"\\]*)\\"`,
	)
	querySecretPattern = regexp.MustCompile(
		`(?i)\b(access_token|refresh_token|id_token|client_secret|api_key|apikey|melious_api_key|exa_api_key|exaapikey|mobbin_oauth_token|password|authorization)=([^&;\s"'` + "`" + `|)]+)`,
	)
)

// Sanitize scrubs bearer/basic auth headers, known PAT/API token prefixes,
// go-keyring blobs, URL basic-auth credentials, and JSON/query secret fields from s.
func Sanitize(s string) string {
	if s == "" {
		return ""
	}
	out := urlUserInfoPattern.ReplaceAllString(s, "${1}"+RedactedPlaceholder+"@")
	out = secretEnvDoubleQuotedPattern.ReplaceAllString(out, `$1="`+RedactedPlaceholder+`"`)
	out = secretEnvSingleQuotedPattern.ReplaceAllString(out, `$1='`+RedactedPlaceholder+`'`)
	out = jsonSecretPattern.ReplaceAllString(out, `"$1"$2"`+RedactedPlaceholder+`"`)
	out = escapedJSONSecretPattern.ReplaceAllString(out, `\"$1\"$2\"`+RedactedPlaceholder+`\"`)
	out = querySecretPattern.ReplaceAllString(out, "$1="+RedactedPlaceholder)
	out = bearerTokenPattern.ReplaceAllString(out, "$1 "+RedactedPlaceholder)
	out = basicTokenPattern.ReplaceAllString(out, "$1 "+RedactedPlaceholder)
	out = githubPATPattern.ReplaceAllString(out, RedactedPlaceholder)
	out = langfuseKeyPattern.ReplaceAllString(out, RedactedPlaceholder)
	out = linearKeyPattern.ReplaceAllString(out, RedactedPlaceholder)
	out = meliousKeyPattern.ReplaceAllString(out, RedactedPlaceholder)
	out = goKeyringBase64Pattern.ReplaceAllString(out, RedactedPlaceholder)
	return out
}

// SanitizeMap returns a deep-sanitized copy of m, masking secret-named keys
// directly and scrubbing string values recursively.
func SanitizeMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		if isSecretKey(k) {
			out[k] = RedactedPlaceholder
			continue
		}
		out[k] = SanitizeValue(v)
	}
	return out
}

// SanitizeValue recursively scrubs strings and nested maps/slices.
func SanitizeValue(v any) any {
	switch typed := v.(type) {
	case string:
		return Sanitize(typed)
	case map[string]any:
		return SanitizeMap(typed)
	case []any:
		out := make([]any, len(typed))
		for i, elem := range typed {
			out[i] = SanitizeValue(elem)
		}
		return out
	case []string:
		out := make([]string, len(typed))
		for i, elem := range typed {
			out[i] = Sanitize(elem)
		}
		return out
	default:
		return v
	}
}

func isSecretKey(key string) bool {
	norm := strings.ToLower(strings.TrimSpace(key))
	norm = strings.ReplaceAll(norm, "-", "_")
	switch norm {
	case "access_token",
		"refresh_token",
		"id_token",
		"client_secret",
		"api_key",
		"apikey",
		"melious_api_key",
		"exa_api_key",
		"exaapikey",
		"mobbin_oauth_token",
		"password",
		"authorization":
		return true
	default:
		return false
	}
}

// TruncateSpanIO scrubs secrets from s and caps it to MaxSpanIOBytes bytes,
// appending a "... [truncated N bytes]" suffix when truncated.
func TruncateSpanIO(s string) string {
	return TruncateBytes(Sanitize(s), MaxSpanIOBytes)
}

// TruncateBytes caps s to limit bytes on a valid UTF-8 rune boundary and
// appends "... [truncated N bytes]" when s exceeds limit.
func TruncateBytes(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	origLen := len(s)
	// Estimate suffix size first so prefix + suffix stays <= limit whenever limit permits.
	approxSuffix := fmt.Sprintf("... [truncated %d bytes]", origLen)
	keep := limit - len(approxSuffix)
	if keep <= 0 {
		keep = validUTF8PrefixLen(s, limit)
		return fmt.Sprintf("%s... [truncated %d bytes]", s[:keep], origLen-keep)
	}
	keep = validUTF8PrefixLen(s, keep)
	suffix := fmt.Sprintf("... [truncated %d bytes]", origLen-keep)
	for keep > 0 && keep+len(suffix) > limit {
		keep = validUTF8PrefixLen(s, keep-1)
		suffix = fmt.Sprintf("... [truncated %d bytes]", origLen-keep)
	}
	return s[:keep] + suffix
}

func validUTF8PrefixLen(s string, maxBytes int) int {
	if maxBytes >= len(s) {
		return len(s)
	}
	if maxBytes <= 0 {
		return 0
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return maxBytes
}
