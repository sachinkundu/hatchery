package microvm

import (
	"path"
	"strings"
)

const (
	// LinearContextDocsSubdir stores rendered native Linear Documents inside $HATCHERY_SCRATCH_DIR/linear.
	LinearContextDocsSubdir = "docs"
	// LinearContextAttachmentsSubdir stores raw downloaded Linear uploads inside $HATCHERY_SCRATCH_DIR/linear.
	LinearContextAttachmentsSubdir = "attachments"
)

var linearAttachmentAllowedExts = map[string]string{
	".pdf":  "application/pdf",
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".webp": "image/webp",
	".gif":  "image/gif",
	".svg":  "image/svg+xml",
	".md":   "text/markdown",
	".txt":  "text/plain",
	".csv":  "text/csv",
	".json": "application/json",
	".yaml": "application/yaml",
	".yml":  "application/yaml",
}

// LinearAttachmentAllowedExtMIME returns the canonical MIME type for an allowlisted
// lowercase attachment file extension (including leading dot), or false if disallowed.
func LinearAttachmentAllowedExtMIME(ext string) (string, bool) {
	mimeType, ok := linearAttachmentAllowedExts[strings.ToLower(ext)]
	return mimeType, ok
}

// IsSafeFlatArchiveFilename validates a single flat archive filename with no path
// separators, traversal segments, leading dots, surrounding whitespace, or control chars.
func IsSafeFlatArchiveFilename(name string) bool {
	if name == "" || name != strings.TrimSpace(name) {
		return false
	}
	if name == "." || name == ".." || strings.HasPrefix(name, ".") {
		return false
	}
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// IsSafeLinearContextFilename enforces the strict single-source-of-truth archive path
// allowlist shared by Firecracker packing/validation and macOS stream extraction:
//   - `<ID>.md` (flat related-issue Markdown at bundle root)
//   - `docs/<slug>.md` (flat Linear Document Markdown under docs/)
//   - `attachments/<filename>` (flat raw upload with allowlisted extension under attachments/)
func IsSafeLinearContextFilename(name string) bool {
	if name == "" || strings.Contains(name, "\\") || strings.Contains(name, "..") || strings.HasPrefix(name, "/") {
		return false
	}
	if base, ok := strings.CutPrefix(name, LinearContextDocsSubdir+"/"); ok {
		return isSafeLinearMarkdownFilename(base)
	}
	if base, ok := strings.CutPrefix(name, LinearContextAttachmentsSubdir+"/"); ok {
		return isSafeLinearAttachmentFilename(base)
	}
	return isSafeLinearMarkdownFilename(name)
}

func isSafeLinearMarkdownFilename(name string) bool {
	if !strings.HasSuffix(name, ".md") || len(name) <= 3 {
		return false
	}
	return IsSafeFlatArchiveFilename(name)
}

func isSafeLinearAttachmentFilename(name string) bool {
	if !IsSafeFlatArchiveFilename(name) {
		return false
	}
	ext := strings.ToLower(path.Ext(name))
	if _, ok := LinearAttachmentAllowedExtMIME(ext); !ok {
		return false
	}
	return len(name) > len(ext)
}
