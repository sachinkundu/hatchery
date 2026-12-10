package main

import (
	"bytes"
	"errors"
	"fmt"
	"image/png"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	xwebp "golang.org/x/image/webp"
)

const maxValidAssetDim = 1280

var markdownLinkPattern = regexp.MustCompile(`!?\[[^\]]*\]\(([^)]+)\)`)

func validateStageDir(dir string) error {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("resolve stage dir: %w", err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return fmt.Errorf("stage dir %q: %w", absDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("stage path %q is not a directory", absDir)
	}

	var violations []string
	violations = append(violations, validateWalkthrough(absDir)...)
	violations = append(violations, validateAssetsDir(absDir)...)
	violations = append(violations, validateSourceFilesOffline(absDir)...)

	if len(violations) > 0 {
		return fmt.Errorf("mockup validation failed (%d issue(s)):\n  - %s", len(violations), strings.Join(violations, "\n  - "))
	}
	return nil
}

func validateWalkthrough(stageDir string) []string {
	wtPath := filepath.Join(stageDir, "walkthrough.md")
	data, err := readSourceFile(wtPath)
	if err != nil {
		return []string{fmt.Sprintf("walkthrough.md missing or unreadable: %v", err)}
	}
	content := string(data)
	if strings.TrimSpace(content) == "" {
		return []string{"walkthrough.md is empty"}
	}

	links := extractAssetLinks(content)
	if len(links) == 0 {
		return []string{"walkthrough.md contains no relative assets/... links"}
	}

	assetsRoot := filepath.Join(stageDir, "assets")
	var violations []string
	for _, rawTarget := range links {
		if err := verifyAssetLinkExists(stageDir, assetsRoot, rawTarget); err != nil {
			violations = append(violations, err.Error())
		}
	}
	return violations
}

func extractAssetLinks(markdown string) []string {
	var links []string
	for _, m := range markdownLinkPattern.FindAllStringSubmatch(markdown, -1) {
		target := cleanMarkdownLinkTarget(m[1])
		if target == "" {
			continue
		}
		if strings.HasPrefix(target, "assets/") || strings.HasPrefix(target, "./assets/") {
			links = append(links, target)
		}
	}
	return links
}

func cleanMarkdownLinkTarget(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "<") {
		if end := strings.Index(trimmed, ">"); end > 1 {
			trimmed = strings.TrimSpace(trimmed[1:end])
		}
	} else if fields := strings.Fields(trimmed); len(fields) > 0 {
		trimmed = fields[0]
	}
	if idx := strings.IndexAny(trimmed, "?#"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	return strings.TrimSpace(trimmed)
}

func verifyAssetLinkExists(stageDir, assetsRoot, rawTarget string) error {
	cleanRel := filepath.Clean(filepath.FromSlash(rawTarget))
	if filepath.IsAbs(cleanRel) || strings.HasPrefix(cleanRel, "..") {
		return fmt.Errorf("walkthrough.md link %q escapes stage directory", rawTarget)
	}
	resolved := filepath.Join(stageDir, cleanRel)
	relToAssets, err := filepath.Rel(assetsRoot, resolved)
	if err != nil || relToAssets == "." || strings.HasPrefix(relToAssets, "..") {
		return fmt.Errorf("walkthrough.md link %q does not resolve inside assets/", rawTarget)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return fmt.Errorf("walkthrough.md references missing asset %q", rawTarget)
	}
	if info.IsDir() {
		return fmt.Errorf("walkthrough.md asset %q is a directory", rawTarget)
	}
	return nil
}

func validateAssetsDir(stageDir string) []string {
	assetsDir := filepath.Join(stageDir, "assets")
	info, err := os.Stat(assetsDir)
	if err != nil || !info.IsDir() {
		return []string{"assets/ directory is missing"}
	}

	var violations []string
	inspected := 0
	walkErr := filepath.WalkDir(assetsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			violations = append(violations, fmt.Sprintf("read %s: %v", path, err))
			return nil
		}
		if d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext != ".png" && ext != ".webp" {
			return nil
		}
		inspected++
		rel, _ := filepath.Rel(stageDir, path)
		if rel == "" {
			rel = path
		}
		if err := validateAssetFile(path, ext); err != nil {
			violations = append(violations, fmt.Sprintf("%s: %v", filepath.ToSlash(rel), err))
		}
		return nil
	})
	if walkErr != nil {
		violations = append(violations, fmt.Sprintf("walk assets/: %v", walkErr))
	}
	if inspected == 0 {
		violations = append(violations, "assets/ contains no .png or .webp files")
	}
	return violations
}

func validateAssetFile(path, ext string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st.Size() <= 0 {
		return errors.New("file is empty (0 bytes)")
	}
	if st.Size() > maxAssetBytes {
		return fmt.Errorf("file exceeds %d byte limit (%d bytes)", maxAssetBytes, st.Size())
	}
	data, err := os.ReadFile(path) //nolint:gosec // path comes from filepath.WalkDir inside validated assets directory
	if err != nil {
		return err
	}
	if ext == ".png" {
		return validatePNGBytes(data)
	}
	return validateWebPBytes(path, data)
}

func validatePNGBytes(data []byte) error {
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("invalid PNG: %w", err)
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return fmt.Errorf("invalid PNG dimensions %dx%d", w, h)
	}
	if w > maxValidAssetDim || h > maxValidAssetDim {
		return fmt.Errorf("PNG dimensions %dx%d exceed %dpx max side", w, h, maxValidAssetDim)
	}
	if isBlankImage(img) {
		return errors.New("PNG image is blank (uniform color)")
	}
	return nil
}

func validateWebPBytes(path string, data []byte) error {
	info, err := inspectWebP(data)
	if err != nil {
		return fmt.Errorf("invalid WebP: %w", err)
	}
	if info.Width <= 0 || info.Height <= 0 {
		return fmt.Errorf("invalid WebP dimensions %dx%d", info.Width, info.Height)
	}
	if info.Width > maxValidAssetDim || info.Height > maxValidAssetDim {
		return fmt.Errorf("WebP dimensions %dx%d exceed %dpx max side", info.Width, info.Height, maxValidAssetDim)
	}

	isMotionName := strings.HasSuffix(strings.ToLower(filepath.Base(path)), "-motion.webp")
	if isMotionName || info.Animated {
		if info.FrameCount <= 1 {
			return fmt.Errorf("animated WebP requires > 1 frame, got %d", info.FrameCount)
		}
		if info.NonEmptyFrames != info.FrameCount {
			return fmt.Errorf("animated WebP has empty frame(s): %d/%d non-empty", info.NonEmptyFrames, info.FrameCount)
		}
		return nil
	}

	img, err := xwebp.Decode(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("decode single-frame WebP: %w", err)
	}
	if isBlankImage(img) {
		return errors.New("single-frame WebP image is blank (uniform color)")
	}
	return nil
}

func validateSourceFilesOffline(stageDir string) []string {
	var violations []string
	walkErr := filepath.WalkDir(stageDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			violations = append(violations, fmt.Sprintf("read %s: %v", path, err))
			return nil
		}
		if d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext != ".html" && ext != ".htm" && ext != ".css" {
			return nil
		}
		rel, _ := filepath.Rel(stageDir, path)
		if rel == "" {
			rel = path
		}
		data, err := readSourceFile(path)
		if err != nil {
			violations = append(violations, fmt.Sprintf("%s: %v", filepath.ToSlash(rel), err))
			return nil
		}
		var external []string
		if ext == ".css" {
			external = findExternalResourceURLsInCSS(string(data))
		} else {
			external = findExternalResourceURLsInHTML(string(data))
		}
		for _, u := range external {
			violations = append(violations, fmt.Sprintf("%s: external resource URL forbidden: %s", filepath.ToSlash(rel), u))
		}
		return nil
	})
	if walkErr != nil {
		violations = append(violations, fmt.Sprintf("walk stage sources: %v", walkErr))
	}
	return violations
}
