package workflowrt

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"hatchery/internal/linear"
	"hatchery/internal/microvm"
)

const (
	linearContextDocsSubdir                 = microvm.LinearContextDocsSubdir
	linearContextAttachmentsSubdir          = microvm.LinearContextAttachmentsSubdir
	MaxLinearAttachmentFileBytes            = 10 << 20
	MaxLinearAttachmentsTotalBytes          = 25 << 20
	MaxLinearAttachmentCount                = 20
	MaxLinearDocumentFileBytes              = 256 << 10
	DefaultLinearAttachmentsDownloadTimeout = 2 * time.Minute
	maxLinearSlugLen                        = 64
)

var (
	linearUploadURLRe                = regexp.MustCompile("(?i)https://uploads\\.linear\\.app(?::443)?/[^\\s<>'\"`]+")
	opaqueUUIDStemRe                 = regexp.MustCompile("(?i)^[0-9a-f]{8}-?[0-9a-f]{4}-?[0-9a-f]{4}-?[0-9a-f]{4}-?[0-9a-f]{12}$")
	linearAttachmentsDownloadTimeout = DefaultLinearAttachmentsDownloadTimeout

	mimeToLinearAttachmentExt = map[string]string{
		"application/pdf":    ".pdf",
		"image/png":          ".png",
		"image/jpeg":         ".jpg",
		"image/jpg":          ".jpg",
		"image/webp":         ".webp",
		"image/gif":          ".gif",
		"image/svg+xml":      ".svg",
		"text/markdown":      ".md",
		"text/x-markdown":    ".md",
		"text/plain":         ".txt",
		"text/csv":           ".csv",
		"application/json":   ".json",
		"text/json":          ".json",
		"application/yaml":   ".yaml",
		"application/x-yaml": ".yaml",
		"text/yaml":          ".yaml",
		"text/x-yaml":        ".yaml",
	}

	errLinearBundleTooLarge = errors.New("linear context bundle exceeds compressed byte limit")
)

type linearUploadDownloader interface {
	DownloadUpload(ctx context.Context, rawURL string, maxBytes int64) ([]byte, string, error)
}

type contextLogger interface {
	Log(message string)
}

type MaterializedLinearDoc struct {
	Filename    string
	Title       string
	SourceIssue string
	URL         string
	UpdatedAt   string
}

type MaterializedLinearAttachment struct {
	Filename    string
	ContentType string
	SizeBytes   int64
	SourceIssue string
	URL         string
}

type SkippedLinearAttachment struct {
	Label       string
	SourceIssue string
	URL         string
	Reason      string
}

type externalLinearAttachment struct {
	Title       string
	Subtitle    string
	URL         string
	SourceIssue string
}

type linearUploadCandidate struct {
	URL         string
	NameHint    string
	SourceIssue string
}

type collectedLinearDoc struct {
	meta    MaterializedLinearDoc
	content string
}

type linearAttachmentDownloadBudget struct {
	MaxCount      int
	MaxFileBytes  int64
	MaxTotalBytes int64
	BudgetLabel   string
}

// ExtractLinearUploadURLs extracts unique, validated https://uploads.linear.app/... URLs
// from Markdown or plain text in deterministic first-seen order.
func ExtractLinearUploadURLs(text string) []string {
	matches := linearUploadURLRe.FindAllString(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, raw := range matches {
		cleaned := trimTrailingURLPunctuation(raw)
		if cleaned == "" || !linear.IsLinearUploadURL(cleaned) {
			continue
		}
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		out = append(out, cleaned)
	}
	return out
}

func trimTrailingURLPunctuation(raw string) string {
	for len(raw) > 0 {
		last := raw[len(raw)-1]
		switch last {
		case '.', ',', ';', ':', '!', '?', '*', '~', '_':
			raw = raw[:len(raw)-1]
		case ')':
			if strings.Count(raw, "(") < strings.Count(raw, ")") {
				raw = raw[:len(raw)-1]
			} else {
				return raw
			}
		case ']':
			if strings.Count(raw, "[") < strings.Count(raw, "]") {
				raw = raw[:len(raw)-1]
			} else {
				return raw
			}
		case '}':
			if strings.Count(raw, "{") < strings.Count(raw, "}") {
				raw = raw[:len(raw)-1]
			} else {
				return raw
			}
		default:
			return raw
		}
	}
	return raw
}

type linearDocSource struct {
	source string
	docs   []linear.LinearDocument
}

func linearDocSources(ic linear.IssueContext, included ...linear.IssueContext) []linearDocSource {
	ownID := cmp.Or(strings.TrimSpace(ic.Issue.Identifier), strings.TrimSpace(ic.Issue.ID))
	sources := []linearDocSource{{source: ownID, docs: ic.Documents}}
	if ic.Epic != nil {
		sources = append(sources, linearDocSource{
			source: cmp.Or(strings.TrimSpace(ic.Epic.Identifier), strings.TrimSpace(ic.Epic.ID)),
			docs:   ic.Epic.Documents,
		})
	}
	if ic.Parent != nil {
		sources = append(sources, linearDocSource{
			source: cmp.Or(strings.TrimSpace(ic.Parent.Identifier), strings.TrimSpace(ic.Parent.ID)),
			docs:   ic.Parent.Documents,
		})
	}
	for _, inc := range included {
		if len(inc.Documents) == 0 {
			continue
		}
		sources = append(sources, linearDocSource{
			source: cmp.Or(strings.TrimSpace(inc.Issue.Identifier), strings.TrimSpace(inc.Issue.ID)),
			docs:   inc.Documents,
		})
	}
	return sources
}

func collectLinearDocuments(ic linear.IssueContext, maxDocs int, included ...linear.IssueContext) ([]collectedLinearDoc, map[string][]byte) {
	if maxDocs <= 0 {
		return nil, nil
	}
	seenKeys := make(map[string]struct{})
	usedNames := make(map[string]struct{})
	var (
		collected []collectedLinearDoc
		files     map[string][]byte
	)
	for _, src := range linearDocSources(ic, included...) {
		for _, doc := range src.docs {
			if len(collected) >= maxDocs {
				return collected, files
			}
			item, relPath, raw, ok := buildLinearDocumentEntry(doc, src.source, seenKeys, usedNames)
			if !ok {
				continue
			}
			if files == nil {
				files = make(map[string][]byte)
			}
			files[relPath] = raw
			collected = append(collected, item)
		}
	}
	return collected, files
}

func buildLinearDocumentEntry(
	doc linear.LinearDocument,
	source string,
	seenKeys, usedNames map[string]struct{},
) (collectedLinearDoc, string, []byte, bool) {
	title := strings.TrimSpace(doc.Title)
	content := strings.TrimSpace(doc.Content)
	if title == "" && content == "" {
		return collectedLinearDoc{}, "", nil, false
	}
	dedupKey := docDedupKey(doc)
	if _, dup := seenKeys[dedupKey]; dup {
		return collectedLinearDoc{}, "", nil, false
	}
	seenKeys[dedupKey] = struct{}{}

	filename := uniqueLinearDocFilename(title, doc.ID, dedupKey, usedNames)
	relPath := linearContextDocsSubdir + "/" + filename
	if !IsSafeLinearContextFilename(relPath) {
		return collectedLinearDoc{}, "", nil, false
	}
	item := collectedLinearDoc{
		meta: MaterializedLinearDoc{
			Filename:    filename,
			Title:       cmp.Or(title, strings.TrimSuffix(filename, ".md")),
			SourceIssue: source,
			URL:         strings.TrimSpace(doc.URL),
			UpdatedAt:   strings.TrimSpace(doc.UpdatedAt),
		},
		content: doc.Content,
	}
	return item, relPath, []byte(renderLinearDocumentMarkdown(doc, source)), true
}

func docDedupKey(doc linear.LinearDocument) string {
	if id := strings.TrimSpace(doc.ID); id != "" {
		return "id:" + id
	}
	if u := strings.TrimSpace(doc.URL); u != "" {
		return "url:" + u
	}
	return "body:" + strings.TrimSpace(doc.Title) + "\x00" + strings.TrimSpace(doc.Content)
}

func uniqueLinearDocFilename(title, id, seed string, used map[string]struct{}) string {
	slug := sanitizeLinearSlug(title)
	if slug == "" {
		slug = sanitizeLinearSlug(id)
	}
	if slug == "" {
		slug = "document"
	}
	candidate := slug + ".md"
	if _, dup := used[candidate]; !dup {
		used[candidate] = struct{}{}
		return candidate
	}
	hashPrefix := shortSHA256Hex(seed)
	candidate = fmt.Sprintf("%s-%s.md", slug, hashPrefix)
	for n := 2; ; n++ {
		if _, dup := used[candidate]; !dup {
			used[candidate] = struct{}{}
			return candidate
		}
		candidate = fmt.Sprintf("%s-%s-%d.md", slug, hashPrefix, n)
	}
}

func renderLinearDocumentMarkdown(doc linear.LinearDocument, sourceIssue string) string {
	title := cmp.Or(strings.TrimSpace(doc.Title), "Untitled Linear Document")
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", title)
	if sourceIssue != "" {
		fmt.Fprintf(&b, "- **Source Issue:** `%s`\n", sourceIssue)
	}
	if u := strings.TrimSpace(doc.URL); u != "" {
		fmt.Fprintf(&b, "- **URL:** %s\n", u)
	}
	if ts := formatLinearTimestamp(doc.UpdatedAt); ts != "" {
		fmt.Fprintf(&b, "- **Updated:** %s\n", ts)
	}
	b.WriteByte('\n')
	if body := strings.TrimSpace(doc.Content); body != "" {
		b.WriteString(body)
		b.WriteByte('\n')
	} else {
		b.WriteString("_No document content._\n")
	}
	return TruncateText(b.String(), MaxLinearDocumentFileBytes)
}

func collectExternalLinearAttachments(ic linear.IssueContext, included ...linear.IssueContext) []externalLinearAttachment {
	type attSource struct {
		source      string
		attachments []linear.IssueAttachment
	}
	ownID := cmp.Or(strings.TrimSpace(ic.Issue.Identifier), strings.TrimSpace(ic.Issue.ID))
	sources := []attSource{{source: ownID, attachments: ic.Attachments}}
	if ic.Epic != nil {
		sources = append(sources, attSource{
			source:      cmp.Or(strings.TrimSpace(ic.Epic.Identifier), strings.TrimSpace(ic.Epic.ID)),
			attachments: ic.Epic.Attachments,
		})
	}
	if ic.Parent != nil {
		sources = append(sources, attSource{
			source:      cmp.Or(strings.TrimSpace(ic.Parent.Identifier), strings.TrimSpace(ic.Parent.ID)),
			attachments: ic.Parent.Attachments,
		})
	}
	for _, inc := range included {
		if len(inc.Attachments) == 0 {
			continue
		}
		sources = append(sources, attSource{
			source:      cmp.Or(strings.TrimSpace(inc.Issue.Identifier), strings.TrimSpace(inc.Issue.ID)),
			attachments: inc.Attachments,
		})
	}

	seen := make(map[string]struct{})
	var out []externalLinearAttachment
	for _, src := range sources {
		for _, att := range src.attachments {
			rawURL := strings.TrimSpace(att.URL)
			if rawURL == "" || linear.IsLinearUploadURL(rawURL) {
				continue
			}
			if _, dup := seen[rawURL]; dup {
				continue
			}
			seen[rawURL] = struct{}{}
			out = append(out, externalLinearAttachment{
				Title:       strings.TrimSpace(att.Title),
				Subtitle:    strings.TrimSpace(att.Subtitle),
				URL:         rawURL,
				SourceIssue: src.source,
			})
		}
	}
	return out
}

func collectLinearUploadCandidates(ic linear.IssueContext, docs []collectedLinearDoc, included ...linear.IssueContext) []linearUploadCandidate {
	seen := make(map[string]struct{})
	var out []linearUploadCandidate
	addURL := func(rawURL, nameHint, source string) {
		canonical := stripURLFragment(rawURL)
		if canonical == "" || !linear.IsLinearUploadURL(canonical) {
			return
		}
		if _, dup := seen[canonical]; dup {
			return
		}
		seen[canonical] = struct{}{}
		out = append(out, linearUploadCandidate{
			URL:         canonical,
			NameHint:    strings.TrimSpace(nameHint),
			SourceIssue: source,
		})
	}
	addFromText := func(text, source string) {
		for _, u := range ExtractLinearUploadURLs(text) {
			addURL(u, "", source)
		}
	}
	addFromAttachments := func(atts []linear.IssueAttachment, source string) {
		for _, att := range atts {
			if linear.IsLinearUploadURL(att.URL) {
				addURL(att.URL, att.Title, source)
			}
		}
	}
	addFromRelated := func(rel linear.RelatedIssue) {
		src := cmp.Or(strings.TrimSpace(rel.Identifier), strings.TrimSpace(rel.ID))
		addFromText(rel.Description, src)
		for _, cm := range rel.Comments {
			addFromText(cm.Body, src)
		}
		addFromAttachments(rel.Attachments, src)
	}

	ownID := cmp.Or(strings.TrimSpace(ic.Issue.Identifier), strings.TrimSpace(ic.Issue.ID))
	addFromText(ic.Issue.Description, ownID)
	for _, cm := range ic.Comments {
		addFromText(cm.Body, ownID)
	}
	addFromAttachments(ic.Attachments, ownID)
	for _, d := range docs {
		addFromText(d.content, d.meta.SourceIssue)
	}
	if ic.Epic != nil {
		addFromRelated(*ic.Epic)
	}
	if ic.Parent != nil {
		addFromRelated(*ic.Parent)
	}
	for _, inc := range included {
		addFromRelated(includedIssueToRelated(inc))
	}
	for _, rel := range ic.Related {
		addFromRelated(rel)
	}
	return out
}

func stripURLFragment(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	u.Fragment = ""
	return u.String()
}

func normalizeDownloadBudget(budget linearAttachmentDownloadBudget) (int, int64, int64) {
	limitCount := max(min(budget.MaxCount, MaxLinearAttachmentCount), 0)
	maxFileBytes := budget.MaxFileBytes
	if maxFileBytes <= 0 || maxFileBytes > MaxLinearAttachmentFileBytes {
		maxFileBytes = MaxLinearAttachmentFileBytes
	}
	maxTotalBytes := budget.MaxTotalBytes
	if maxTotalBytes <= 0 || maxTotalBytes > MaxLinearAttachmentsTotalBytes {
		maxTotalBytes = MaxLinearAttachmentsTotalBytes
	}
	return limitCount, maxFileBytes, maxTotalBytes
}

func downloadLinearAttachments(
	ctx context.Context,
	downloader linearUploadDownloader,
	candidates []linearUploadCandidate,
	budget linearAttachmentDownloadBudget,
	logFn func(string),
) ([]MaterializedLinearAttachment, []SkippedLinearAttachment, map[string][]byte) {
	if len(candidates) == 0 || downloader == nil {
		return nil, nil, nil
	}
	limitCount, maxFileBytes, maxTotalBytes := normalizeDownloadBudget(budget)
	dlCtx, cancel := context.WithTimeout(ctx, linearAttachmentsDownloadTimeout)
	defer cancel()

	usedNames := make(map[string]struct{})
	files := make(map[string][]byte)
	var (
		downloaded []MaterializedLinearAttachment
		skipped    []SkippedLinearAttachment
		totalBytes int64
	)

	for _, c := range candidates {
		att, relPath, data, skipReason := downloadSingleLinearAttachment(
			dlCtx, downloader, c, len(downloaded), limitCount, maxFileBytes, maxTotalBytes, totalBytes, budget.BudgetLabel, usedNames,
		)
		if skipReason != "" {
			label := candidateDisplayLabel(c)
			skipped = append(skipped, SkippedLinearAttachment{
				Label:       label,
				SourceIssue: c.SourceIssue,
				URL:         c.URL,
				Reason:      skipReason,
			})
			if logFn != nil {
				logFn(fmt.Sprintf("[linear] skipped attachment %q (%s): %s", label, c.SourceIssue, skipReason))
			}
			continue
		}
		files[relPath] = data
		totalBytes += att.SizeBytes
		downloaded = append(downloaded, att)
	}
	return downloaded, skipped, files
}

func downloadSingleLinearAttachment(
	dlCtx context.Context,
	downloader linearUploadDownloader,
	c linearUploadCandidate,
	downloadedCount, limitCount int,
	maxFileBytes, maxTotalBytes, totalBytes int64,
	budgetLabel string,
	usedNames map[string]struct{},
) (MaterializedLinearAttachment, string, []byte, string) {
	if dlCtx.Err() != nil {
		return MaterializedLinearAttachment{}, "", nil, "download time budget exceeded"
	}
	rawBase := urlPathBasename(c.URL)
	urlExt := strings.ToLower(path.Ext(rawBase))
	if isDisallowedExplicitExt(urlExt) {
		return MaterializedLinearAttachment{}, "", nil, fmt.Sprintf("unsupported file extension %q", urlExt)
	}
	if downloadedCount >= limitCount {
		return MaterializedLinearAttachment{}, "", nil, fmt.Sprintf("max attachment count (%d) reached", limitCount)
	}
	remaining := maxTotalBytes - totalBytes
	if remaining <= 0 {
		return MaterializedLinearAttachment{}, "", nil, fmt.Sprintf("exceeds %s", cmp.Or(budgetLabel, formatHumanByteSize(maxTotalBytes)+" cap"))
	}

	perReqCap := min(maxFileBytes, remaining)
	data, headerCT, err := downloader.DownloadUpload(dlCtx, c.URL, perReqCap)
	if err != nil {
		return MaterializedLinearAttachment{}, "", nil, classifyDownloadError(err, perReqCap, maxFileBytes, maxTotalBytes, budgetLabel)
	}
	if len(data) == 0 {
		return MaterializedLinearAttachment{}, "", nil, "empty attachment body"
	}

	ext, mimeType, skipReason := resolveAndValidateAttachment(urlExt, c.NameHint, headerCT, data)
	if skipReason != "" {
		return MaterializedLinearAttachment{}, "", nil, skipReason
	}

	filename := uniqueLinearAttachmentFilename(rawBase, c.NameHint, ext, c.URL, usedNames)
	relPath := linearContextAttachmentsSubdir + "/" + filename
	if !IsSafeLinearContextFilename(relPath) {
		return MaterializedLinearAttachment{}, "", nil, "unsafe sanitized attachment filename"
	}
	return MaterializedLinearAttachment{
		Filename:    filename,
		ContentType: mimeType,
		SizeBytes:   int64(len(data)),
		SourceIssue: c.SourceIssue,
		URL:         c.URL,
	}, relPath, data, ""
}

func resolveAndValidateAttachment(urlExt, nameHint, headerCT string, data []byte) (string, string, string) {
	ext, mimeType, ok := resolveAttachmentExtAndMIME(urlExt, nameHint, headerCT, data)
	if !ok {
		ctLabel := cmp.Or(normalizeMediaType(headerCT), "unknown")
		return "", "", fmt.Sprintf("unsupported content type %q", ctLabel)
	}
	if !matchesExpectedBinaryMagic(ext, data) {
		return "", "", fmt.Sprintf("file content does not match %s format", ext)
	}
	return ext, mimeType, ""
}

func matchesExpectedBinaryMagic(ext string, data []byte) bool {
	switch ext {
	case ".pdf":
		return bytes.HasPrefix(data, []byte("%PDF-"))
	case ".png":
		return bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	case ".jpg", ".jpeg":
		return len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff
	case ".gif":
		return bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a"))
	case ".webp":
		return len(data) >= 12 && bytes.Equal(data[0:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP"))
	default:
		return true
	}
}

func classifyDownloadError(err error, perReqCap, maxFileBytes, maxTotalBytes int64, budgetLabel string) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "download time budget exceeded"
	}
	if errors.Is(err, linear.ErrUploadTooLarge) {
		if perReqCap < maxFileBytes {
			return fmt.Sprintf("exceeds remaining %s", cmp.Or(budgetLabel, formatHumanByteSize(maxTotalBytes)+" total cap"))
		}
		if budgetLabel != "" && maxFileBytes < MaxLinearAttachmentFileBytes {
			return fmt.Sprintf("exceeds %s", budgetLabel)
		}
		return fmt.Sprintf("exceeds per-file limit (%s)", formatHumanByteSize(maxFileBytes))
	}
	return fmt.Sprintf("download failed: %s", TruncateText(strings.TrimSpace(err.Error()), 160))
}

func candidateDisplayLabel(c linearUploadCandidate) string {
	if base := urlPathBasename(c.URL); base != "" {
		return base
	}
	if c.NameHint != "" {
		return c.NameHint
	}
	return c.URL
}

func urlPathBasename(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	base := path.Base(strings.TrimSpace(u.Path))
	if base == "" || base == "." || base == "/" {
		return ""
	}
	if unescaped, err := url.PathUnescape(base); err == nil && strings.TrimSpace(unescaped) != "" {
		base = unescaped
	}
	return base
}

func isDisallowedExplicitExt(ext string) bool {
	if ext == "" {
		return false
	}
	if _, ok := microvm.LinearAttachmentAllowedExtMIME(ext); ok {
		return false
	}
	return isLikelyFileExt(ext)
}

func isLikelyFileExt(ext string) bool {
	if len(ext) < 2 || len(ext) > 11 || ext[0] != '.' {
		return false
	}
	for _, r := range ext[1:] {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

func resolveAttachmentExtAndMIME(urlExt, nameHint, headerContentType string, data []byte) (string, string, bool) {
	normHeader := normalizeMediaType(headerContentType)
	if defaultMIME, ok := microvm.LinearAttachmentAllowedExtMIME(urlExt); ok {
		if normHeader != "" && normHeader != "application/octet-stream" {
			return urlExt, normHeader, true
		}
		return urlExt, defaultMIME, true
	}

	hintExt := strings.ToLower(path.Ext(strings.TrimSpace(nameHint)))
	if hintMIME, ok := microvm.LinearAttachmentAllowedExtMIME(hintExt); ok {
		if normHeader == "" || normHeader == "application/octet-stream" || normHeader == "text/plain" {
			return hintExt, hintMIME, true
		}
	}

	if ext, ok := mimeToLinearAttachmentExt[normHeader]; ok {
		return ext, normHeader, true
	}
	if bytes.HasPrefix(data, []byte("%PDF-")) {
		return ".pdf", "application/pdf", true
	}
	if normHeader == "" || normHeader == "application/octet-stream" {
		detected := normalizeMediaType(http.DetectContentType(data))
		if ext, ok := mimeToLinearAttachmentExt[detected]; ok {
			return ext, detected, true
		}
	}
	return "", normHeader, false
}

func normalizeMediaType(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	mt, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		return strings.ToLower(trimmed)
	}
	return strings.ToLower(mt)
}

func uniqueLinearAttachmentFilename(rawBase, nameHint, ext, rawURL string, used map[string]struct{}) string {
	urlStem := strings.TrimSuffix(rawBase, path.Ext(rawBase))
	hintStem := strings.TrimSuffix(strings.TrimSpace(nameHint), path.Ext(strings.TrimSpace(nameHint)))
	stemRaw := urlStem
	if (stemRaw == "" || opaqueUUIDStemRe.MatchString(stemRaw)) && hintStem != "" {
		stemRaw = hintStem
	}
	stem := sanitizeLinearSlug(stemRaw)
	if stem == "" {
		stem = "attachment"
	}
	candidate := stem + ext
	if _, dup := used[candidate]; !dup {
		used[candidate] = struct{}{}
		return candidate
	}
	hashPrefix := shortSHA256Hex(rawURL)
	candidate = fmt.Sprintf("%s-%s%s", stem, hashPrefix, ext)
	for n := 2; ; n++ {
		if _, dup := used[candidate]; !dup {
			used[candidate] = struct{}{}
			return candidate
		}
		candidate = fmt.Sprintf("%s-%s-%d%s", stem, hashPrefix, n, ext)
	}
}

func sanitizeLinearSlug(raw string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if isSlugWordRune(r) {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= maxLinearSlugLen {
			break
		}
	}
	return strings.Trim(b.String(), "._-")
}

func isSlugWordRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_'
}

func shortSHA256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}

func formatHumanByteSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func FormatLinearContextIndex(
	ic linear.IssueContext,
	docs []MaterializedLinearDoc,
	attachments []MaterializedLinearAttachment,
	skipped []SkippedLinearAttachment,
) string {
	return formatLinearContextIndexWithIncluded(ic, nil, nil, docs, attachments, skipped)
}

func formatLinearContextIndexWithIncluded(
	ic linear.IssueContext,
	included []linear.IssueContext,
	skippedIncluded []SkippedIncludedIssue,
	docs []MaterializedLinearDoc,
	attachments []MaterializedLinearAttachment,
	skipped []SkippedLinearAttachment,
) string {
	var sections []string

	if related := formatRelatedIssuesSection(ic); related != "" {
		sections = append(sections, related)
	}
	if skippedSec := formatSkippedIncludedIssuesList(skippedIncluded); skippedSec != "" {
		sections = append(sections, "### Skipped Bundled Issue Directives\n"+skippedSec)
	}
	docsTruncated := ic.DocumentsTruncated
	attTruncated := ic.AttachmentsTruncated
	docWarnings := slices.Clone(ic.DocumentWarnings)
	for _, inc := range included {
		docsTruncated = docsTruncated || inc.DocumentsTruncated
		attTruncated = attTruncated || inc.AttachmentsTruncated
		docWarnings = append(docWarnings, inc.DocumentWarnings...)
	}
	if docSec := formatLinearDocsSection(docs, docsTruncated, docWarnings); docSec != "" {
		sections = append(sections, docSec)
	}
	if attSec := formatLinearAttachmentsSection(attachments, skipped, attTruncated); attSec != "" {
		sections = append(sections, attSec)
	}
	if extSec := formatExternalAttachmentsSection(collectExternalLinearAttachments(ic, included...)); extSec != "" {
		sections = append(sections, extSec)
	}
	return strings.Join(sections, "\n\n")
}

func formatLinearDocsSection(docs []MaterializedLinearDoc, truncated bool, warnings []string) string {
	var parts []string
	if len(docs) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "Full Linear Documents are saved locally under `%s/%s/` — read them directly for full product specs and architectural notes.", LinearContextDirPath, linearContextDocsSubdir)
		for _, doc := range docs {
			b.WriteByte('\n')
			b.WriteString(formatSingleLinearDocLine(doc))
		}
		parts = append(parts, b.String())
	}
	if truncated {
		parts = append(parts, "_Note: Additional Linear Documents exist beyond the fetched page limit._")
	}
	if len(warnings) > 0 {
		var b strings.Builder
		b.WriteString("Documents with fetch warnings:")
		for _, w := range warnings {
			fmt.Fprintf(&b, "\n- %s", w)
		}
		parts = append(parts, b.String())
	}
	if len(parts) == 0 {
		return ""
	}
	return "### Linear Documents\n" + strings.Join(parts, "\n\n")
}

func formatSingleLinearDocLine(doc MaterializedLinearDoc) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- **%s**", doc.Title)
	var meta []string
	if doc.SourceIssue != "" {
		meta = append(meta, fmt.Sprintf("from `%s`", doc.SourceIssue))
	}
	if ts := formatLinearTimestamp(doc.UpdatedAt); ts != "" {
		meta = append(meta, "updated "+ts)
	}
	if len(meta) > 0 {
		fmt.Fprintf(&b, " (%s)", strings.Join(meta, ", "))
	}
	fmt.Fprintf(&b, " — `%s/%s/%s`", LinearContextDirPath, linearContextDocsSubdir, doc.Filename)
	if doc.URL != "" {
		fmt.Fprintf(&b, " ([Linear](%s))", doc.URL)
	}
	return b.String()
}

func formatLinearAttachmentsSection(
	attachments []MaterializedLinearAttachment,
	skipped []SkippedLinearAttachment,
	truncated bool,
) string {
	var parts []string
	if len(attachments) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "Raw Linear attachments are saved locally at full fidelity under `%s/%s/` — `.pdf` and image attachments are full-fidelity raw files; multimodal agents MUST inspect them directly with `read_file` (do NOT run `cat`/`strings` or ad-hoc lossy text-extraction scripts on binary PDFs) and capture all relevant requirements and visual details into OpenSpec artifacts and implementation.", LinearContextDirPath, linearContextAttachmentsSubdir)
		for _, att := range attachments {
			b.WriteByte('\n')
			b.WriteString(formatSingleLinearAttachmentLine(att))
		}
		parts = append(parts, b.String())
	}
	if len(skipped) > 0 {
		var b strings.Builder
		b.WriteString("Skipped attachments (not downloaded):")
		for _, s := range skipped {
			b.WriteByte('\n')
			b.WriteString(formatSingleSkippedAttachmentLine(s))
		}
		parts = append(parts, b.String())
	}
	if truncated {
		parts = append(parts, "_Note: Additional issue attachments exist in Linear beyond the fetched page limit._")
	}
	if len(parts) == 0 {
		return ""
	}
	return "### Attached Files\n" + strings.Join(parts, "\n\n")
}

func formatSingleLinearAttachmentLine(att MaterializedLinearAttachment) string {
	var meta []string
	if att.ContentType != "" {
		meta = append(meta, fmt.Sprintf("`%s`", att.ContentType))
	}
	meta = append(meta, formatHumanByteSize(att.SizeBytes))
	if att.SourceIssue != "" {
		meta = append(meta, fmt.Sprintf("from `%s`", att.SourceIssue))
	}
	return fmt.Sprintf("- `%s` (%s) — `%s/%s/%s`", att.Filename, strings.Join(meta, ", "), LinearContextDirPath, linearContextAttachmentsSubdir, att.Filename)
}

func formatSingleSkippedAttachmentLine(s SkippedLinearAttachment) string {
	if s.SourceIssue != "" {
		return fmt.Sprintf("- `%s` (from `%s`): %s", s.Label, s.SourceIssue, s.Reason)
	}
	return fmt.Sprintf("- `%s`: %s", s.Label, s.Reason)
}

func formatExternalAttachmentsSection(exts []externalLinearAttachment) string {
	if len(exts) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("### External Attachment Links (metadata only — not fetched)")
	for _, ext := range exts {
		title := cmp.Or(ext.Title, ext.URL)
		fmt.Fprintf(&b, "\n- **%s**", title)
		if ext.Subtitle != "" {
			fmt.Fprintf(&b, " — %s", ext.Subtitle)
		}
		if ext.SourceIssue != "" {
			fmt.Fprintf(&b, " (from `%s`)", ext.SourceIssue)
		}
		if ext.URL != "" {
			fmt.Fprintf(&b, " — %s", ext.URL)
		}
	}
	return b.String()
}
