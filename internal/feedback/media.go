package feedback

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

func verifyHMACSHA256(body []byte, sigHeader string, secret []byte) bool {
	if len(body) == 0 || len(secret) == 0 {
		return false
	}
	sig := strings.TrimSpace(sigHeader)
	if sig == "" {
		return false
	}
	lower := strings.ToLower(sig)
	switch {
	case strings.HasPrefix(lower, "hmacsha256="):
		sig = strings.TrimSpace(sig[len("hmacsha256="):])
	case strings.HasPrefix(lower, "sha256="):
		sig = strings.TrimSpace(sig[len("sha256="):])
	}
	if sig == "" {
		return false
	}
	received, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(body)
	expected := mac.Sum(nil)
	return hmac.Equal(received, expected)
}

func validateHTTPURL(rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, errors.New("empty url")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("url must use http or https scheme with a non-empty host (got %q)", parsed.Scheme)
	}
	return parsed, nil
}

func downloadScreenshotURL(
	ctx context.Context,
	client *http.Client,
	rawURL string,
	maxBytes int64,
) (data []byte, headerContentType string, urlPath string, err error) {
	parsed, err := validateHTTPURL(rawURL)
	if err != nil {
		return nil, "", "", fmt.Errorf("feedback: invalid screenshot url: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), http.NoBody)
	if err != nil {
		return nil, "", "", fmt.Errorf("feedback: build screenshot request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", "", fmt.Errorf("feedback: download screenshot: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, "", "", fmt.Errorf("feedback: screenshot download returned HTTP %d", resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, "", "", fmt.Errorf("feedback: read screenshot body: %w", err)
	}
	if int64(len(raw)) > maxBytes {
		return nil, "", "", fmt.Errorf("feedback: screenshot exceeds max size of %d bytes", maxBytes)
	}
	return raw, resp.Header.Get("Content-Type"), parsed.Path, nil
}

func inferImageContentTypeAndExt(explicitType, headerType, nameHint string, data []byte) (string, string) {
	for _, candidate := range []string{explicitType, headerType} {
		if ct, ext, ok := normalizeImageMediaType(candidate); ok {
			return ct, ext
		}
	}
	if len(data) > 0 {
		detected := http.DetectContentType(data)
		if ct, ext, ok := normalizeImageMediaType(detected); ok {
			return ct, ext
		}
	}
	if ct, ext, ok := mediaTypeFromPathExt(nameHint); ok {
		return ct, ext
	}
	return "image/png", ".png"
}

func normalizeImageMediaType(raw string) (string, string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", false
	}
	mediaType, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		mediaType = strings.ToLower(trimmed)
	} else {
		mediaType = strings.ToLower(mediaType)
	}
	switch mediaType {
	case "image/png":
		return "image/png", ".png", true
	case "image/jpeg", "image/jpg":
		return "image/jpeg", ".jpg", true
	case "image/webp":
		return "image/webp", ".webp", true
	case "image/gif":
		return "image/gif", ".gif", true
	case "image/heic":
		return "image/heic", ".heic", true
	case "image/heif":
		return "image/heif", ".heif", true
	default:
		return "", "", false
	}
}

func mediaTypeFromPathExt(nameHint string) (string, string, bool) {
	ext := strings.ToLower(path.Ext(strings.ReplaceAll(strings.TrimSpace(nameHint), `\`, "/")))
	switch ext {
	case ".png":
		return "image/png", ".png", true
	case ".jpg", ".jpeg":
		return "image/jpeg", ".jpg", true
	case ".webp":
		return "image/webp", ".webp", true
	case ".gif":
		return "image/gif", ".gif", true
	case ".heic":
		return "image/heic", ".heic", true
	case ".heif":
		return "image/heif", ".heif", true
	default:
		return "", "", false
	}
}

func sanitizeScreenshotFilename(rawName string, index int, defaultExt string) string {
	fallback := fmt.Sprintf("screenshot-%d%s", index+1, defaultExt)
	trimmed := strings.TrimSpace(strings.ReplaceAll(rawName, `\`, "/"))
	if trimmed == "" {
		return fallback
	}
	base := filepath.Base(path.Base(trimmed))
	if base == "" || base == "." || base == ".." {
		return fallback
	}
	var b strings.Builder
	b.Grow(len(base))
	for _, r := range base {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	cleaned := strings.Trim(b.String(), "._")
	if cleaned == "" {
		return fallback
	}
	if path.Ext(cleaned) == "" {
		cleaned += defaultExt
	}
	return cleaned
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}
