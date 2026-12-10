package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6455 Section 4.2.2 requires SHA-1 for Sec-WebSocket-Accept handshake
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	xdraw "golang.org/x/image/draw"
)

const (
	maxSourceFileBytes = 10 << 20
	maxWSFrameBytes    = 64 << 20
	wsGUID             = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	blankChannelTol    = 2
)

type captureRequest struct {
	HTMLPath   string
	Width      int
	Height     int
	Scale      float64
	Mobile     bool
	Animated   bool
	DurationMS int
	FPS        int
}

type frameCapturer interface {
	Capture(ctx context.Context, req captureRequest) ([][]byte, error)
}

func executeRender(ctx context.Context, cfg renderConfig, capturer frameCapturer, encoder webpEncoder) error {
	if capturer == nil {
		return errors.New("frame capturer is not configured")
	}
	absHTML, err := filepath.Abs(cfg.InPath)
	if err != nil {
		return fmt.Errorf("resolve input path: %w", err)
	}
	info, err := os.Stat(absHTML)
	if err != nil {
		return fmt.Errorf("stat input HTML: %w", err)
	}
	if info.IsDir() {
		return fmt.Errorf("input path %q is a directory", absHTML)
	}

	if err := scanHTMLAndLocalCSSForExternalURLs(absHTML); err != nil {
		return err
	}

	req := captureRequest{
		HTMLPath:   absHTML,
		Width:      cfg.Width,
		Height:     cfg.Height,
		Scale:      cfg.Scale,
		Mobile:     cfg.Mobile,
		Animated:   cfg.Animated,
		DurationMS: cfg.DurationMS,
		FPS:        cfg.FPS,
	}
	frames, err := capturer.Capture(ctx, req)
	if err != nil {
		return fmt.Errorf("capture mockup: %w", err)
	}

	if !cfg.Animated {
		return finishStaticPNG(cfg.OutPath, frames, cfg.MaxDim)
	}
	return finishAnimatedWebP(ctx, cfg, frames, encoder)
}

func finishStaticPNG(outPath string, frames [][]byte, maxDim int) error {
	if len(frames) == 0 {
		return errors.New("capturer returned zero PNG frames")
	}
	outBytes, err := processStaticPNG(frames[0], maxDim)
	if err != nil {
		return err
	}
	if len(outBytes) > maxAssetBytes {
		return fmt.Errorf("rendered PNG exceeds %d byte limit (%d bytes)", maxAssetBytes, len(outBytes))
	}
	return writeFileAtomic(outPath, outBytes, 0o600)
}

func finishAnimatedWebP(ctx context.Context, cfg renderConfig, frames [][]byte, encoder webpEncoder) error {
	if encoder == nil {
		return errors.New("webp encoder is not configured")
	}
	if len(frames) < 2 {
		return fmt.Errorf("animated render requires at least 2 frames, got %d", len(frames))
	}
	scaledFrames, err := processAnimatedFrames(frames, cfg.MaxDim)
	if err != nil {
		return err
	}
	webpData, err := encoder.EncodeAnimated(ctx, scaledFrames, cfg.FPS)
	if err != nil {
		return err
	}
	if len(webpData) > maxAssetBytes {
		return fmt.Errorf("animated webp exceeds %d byte limit (%d bytes)", maxAssetBytes, len(webpData))
	}
	info, err := inspectWebP(webpData)
	if err != nil {
		return fmt.Errorf("inspect rendered webp: %w", err)
	}
	if info.FrameCount <= 1 {
		return fmt.Errorf("animated webp has only %d frame(s)", info.FrameCount)
	}
	return writeFileAtomic(cfg.OutPath, webpData, 0o600)
}

func processStaticPNG(raw []byte, maxDim int) ([]byte, error) {
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("decode captured PNG: %w", err)
	}
	if isBlankImage(img) {
		return nil, errors.New("captured PNG is blank (uniform color)")
	}
	scaled, didScale := downscaleImage(img, maxDim)
	if !didScale {
		return raw, nil
	}
	return encodePNG(scaled)
}

func processAnimatedFrames(frames [][]byte, maxDim int) ([][]byte, error) {
	out := make([][]byte, 0, len(frames))
	nonBlank := 0
	for i, raw := range frames {
		img, err := png.Decode(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("decode frame %d PNG: %w", i, err)
		}
		if !isBlankImage(img) {
			nonBlank++
		}
		scaled, didScale := downscaleImage(img, maxDim)
		if !didScale {
			out = append(out, raw)
			continue
		}
		encoded, err := encodePNG(scaled)
		if err != nil {
			return nil, fmt.Errorf("encode scaled frame %d: %w", i, err)
		}
		out = append(out, encoded)
	}
	if nonBlank == 0 {
		return nil, errors.New("all captured animation frames are blank")
	}
	return out, nil
}

func encodePNG(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, fmt.Errorf("encode PNG: %w", err)
	}
	return buf.Bytes(), nil
}

func downscaleImage(img image.Image, maxDim int) (image.Image, bool) {
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if maxDim <= 0 || (w <= maxDim && h <= maxDim) {
		return img, false
	}
	var newW, newH int
	if w >= h {
		newW = maxDim
		newH = max(1, int(math.Round(float64(h)*float64(maxDim)/float64(w))))
	} else {
		newH = maxDim
		newW = max(1, int(math.Round(float64(w)*float64(maxDim)/float64(h))))
	}
	dst := image.NewNRGBA(image.Rect(0, 0, newW, newH))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), img, bounds, xdraw.Over, nil)
	return dst, true
}

func isBlankImage(img image.Image) bool {
	bounds := img.Bounds()
	if bounds.Empty() {
		return true
	}
	r0, g0, b0, a0 := pixelRGBA8(img, bounds.Min.X, bounds.Min.Y)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r, g, b, a := pixelRGBA8(img, x, y)
			if absInt(r-r0) > blankChannelTol ||
				absInt(g-g0) > blankChannelTol ||
				absInt(b-b0) > blankChannelTol ||
				absInt(a-a0) > blankChannelTol {
				return false
			}
		}
	}
	return true
}

func pixelRGBA8(img image.Image, x, y int) (int, int, int, int) {
	r, g, b, a := img.At(x, y).RGBA()
	return int(r >> 8), int(g >> 8), int(b >> 8), int(a >> 8)
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	cleanPath := filepath.Clean(path)
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".hatchery-mockup-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp output file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("write temp output file: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return fmt.Errorf("chmod temp output file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close temp output file: %w", err)
	}
	if err := os.Rename(tmpName, cleanPath); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename output file: %w", err)
	}
	return nil
}

// --- Offline External Resource Scanning ---

var (
	htmlCommentPattern = regexp.MustCompile(`<!--[\s\S]*?-->`)
	cssCommentPattern  = regexp.MustCompile(`/\*[\s\S]*?\*/`)
	htmlTagPattern     = regexp.MustCompile(`(?is)<(script|link|img|source|iframe|embed|object|audio|video)\b([^>]*)>`)
	styleBlockPattern  = regexp.MustCompile(`(?is)<style\b[^>]*>([\s\S]*?)</style>`)
	inlineStylePattern = regexp.MustCompile(`(?is)\bstyle\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	htmlAttrPattern    = regexp.MustCompile(`(?is)([a-zA-Z_:][-a-zA-Z0-9_:.]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>` + "`" + `]+))`)
	cssImportPattern   = regexp.MustCompile(`(?i)@import\s+(?:url\(\s*)?(?:"([^"]+)"|'([^']+)'|([^)\s;]+))`)
	cssURLPattern      = regexp.MustCompile(`(?i)url\(\s*(?:"([^"]*)"|'([^']*)'|([^)"'\s]+))\s*\)`)
)

func scanHTMLAndLocalCSSForExternalURLs(htmlPath string) error {
	visited := make(map[string]bool)
	var violations []string
	if err := scanHTMLFileRecursive(htmlPath, visited, &violations); err != nil {
		return err
	}
	if len(violations) > 0 {
		return fmt.Errorf("external resource URLs are forbidden in offline mockups:\n  - %s", strings.Join(violations, "\n  - "))
	}
	return nil
}

func scanHTMLFileRecursive(path string, visited map[string]bool, violations *[]string) error {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if visited[absPath] {
		return nil
	}
	visited[absPath] = true

	data, err := readSourceFile(absPath)
	if err != nil {
		return fmt.Errorf("read HTML %s: %w", absPath, err)
	}
	content := string(data)
	for _, u := range findExternalResourceURLsInHTML(content) {
		*violations = append(*violations, fmt.Sprintf("%s: %s", absPath, u))
	}

	baseDir := filepath.Dir(absPath)
	for _, localCSS := range extractLocalCSSImportsFromHTML(content) {
		target := resolveLocalAssetPath(baseDir, localCSS)
		if target == "" {
			continue
		}
		if err := scanCSSFileRecursive(target, visited, violations); err != nil {
			return err
		}
	}
	return nil
}

func scanCSSFileRecursive(path string, visited map[string]bool, violations *[]string) error {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if visited[absPath] {
		return nil
	}
	visited[absPath] = true

	info, err := os.Stat(absPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat CSS %s: %w", absPath, err)
	}
	if info.IsDir() {
		return nil
	}
	data, err := readSourceFile(absPath)
	if err != nil {
		return fmt.Errorf("read CSS %s: %w", absPath, err)
	}
	content := string(data)
	for _, u := range findExternalResourceURLsInCSS(content) {
		*violations = append(*violations, fmt.Sprintf("%s: %s", absPath, u))
	}

	baseDir := filepath.Dir(absPath)
	for _, imp := range extractLocalCSSImportsFromCSS(content) {
		target := resolveLocalAssetPath(baseDir, imp)
		if target == "" {
			continue
		}
		if err := scanCSSFileRecursive(target, visited, violations); err != nil {
			return err
		}
	}
	return nil
}

func readSourceFile(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // path is a user-supplied or workspace HTML/CSS mockup source file
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxSourceFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxSourceFileBytes {
		return nil, fmt.Errorf("file exceeds %d byte limit", maxSourceFileBytes)
	}
	return data, nil
}

func findExternalResourceURLsInHTML(raw string) []string {
	cleaned := htmlCommentPattern.ReplaceAllString(raw, "")
	var found []string

	for _, m := range htmlTagPattern.FindAllStringSubmatch(cleaned, -1) {
		tag := strings.ToLower(m[1])
		attrs := parseHTMLAttrs(m[2])
		found = append(found, checkTagExternalURLs(tag, attrs)...)
	}
	for _, m := range styleBlockPattern.FindAllStringSubmatch(cleaned, -1) {
		found = append(found, findExternalResourceURLsInCSS(m[1])...)
	}
	for _, m := range inlineStylePattern.FindAllStringSubmatch(cleaned, -1) {
		css := m[1]
		if css == "" {
			css = m[2]
		}
		found = append(found, findExternalResourceURLsInCSS(css)...)
	}
	return found
}

func checkTagExternalURLs(tag string, attrs map[string]string) []string {
	var found []string
	switch tag {
	case "link":
		if isResourceLinkRel(attrs["rel"]) {
			if href := strings.TrimSpace(attrs["href"]); isExternalURL(href) {
				found = append(found, fmt.Sprintf("<link href=%q>", href))
			}
		}
	case "object":
		if dataURL := strings.TrimSpace(attrs["data"]); isExternalURL(dataURL) {
			found = append(found, fmt.Sprintf("<object data=%q>", dataURL))
		}
	default:
		if src := strings.TrimSpace(attrs["src"]); isExternalURL(src) {
			found = append(found, fmt.Sprintf("<%s src=%q>", tag, src))
		}
		for _, candidate := range parseSrcsetURLs(attrs["srcset"]) {
			if isExternalURL(candidate) {
				found = append(found, fmt.Sprintf("<%s srcset=%q>", tag, candidate))
			}
		}
	}
	return found
}

func isResourceLinkRel(rel string) bool {
	trimmed := strings.TrimSpace(strings.ToLower(rel))
	if trimmed == "" {
		return true
	}
	for tok := range strings.FieldsSeq(trimmed) {
		switch tok {
		case "stylesheet", "preload", "icon", "shortcut", "apple-touch-icon",
			"mask-icon", "modulepreload", "font", "prefetch", "preconnect",
			"dns-prefetch", "manifest":
			return true
		}
	}
	return false
}

func parseHTMLAttrs(attrText string) map[string]string {
	attrs := make(map[string]string)
	for _, m := range htmlAttrPattern.FindAllStringSubmatch(attrText, -1) {
		key := strings.ToLower(m[1])
		val := m[2]
		if val == "" && m[3] != "" {
			val = m[3]
		} else if val == "" && m[4] != "" {
			val = m[4]
		}
		attrs[key] = val
	}
	return attrs
}

func parseSrcsetURLs(srcset string) []string {
	if strings.TrimSpace(srcset) == "" {
		return nil
	}
	var urls []string
	for part := range strings.SplitSeq(srcset, ",") {
		fields := strings.Fields(strings.TrimSpace(part))
		if len(fields) > 0 {
			urls = append(urls, fields[0])
		}
	}
	return urls
}

func findExternalResourceURLsInCSS(raw string) []string {
	cleaned := cssCommentPattern.ReplaceAllString(raw, "")
	var found []string

	for _, m := range cssImportPattern.FindAllStringSubmatch(cleaned, -1) {
		u := firstNonEmpty(m[1], m[2], m[3])
		if isExternalURL(u) {
			found = append(found, fmt.Sprintf("@import %q", u))
		}
	}
	for _, m := range cssURLPattern.FindAllStringSubmatch(cleaned, -1) {
		u := firstNonEmpty(m[1], m[2], m[3])
		if isExternalURL(u) {
			found = append(found, fmt.Sprintf("url(%q)", u))
		}
	}
	return found
}

func extractLocalCSSImportsFromHTML(raw string) []string {
	cleaned := htmlCommentPattern.ReplaceAllString(raw, "")
	var locals []string
	for _, m := range htmlTagPattern.FindAllStringSubmatch(cleaned, -1) {
		if strings.ToLower(m[1]) != "link" {
			continue
		}
		attrs := parseHTMLAttrs(m[2])
		if !isStylesheetLinkRel(attrs["rel"]) {
			continue
		}
		href := strings.TrimSpace(attrs["href"])
		if href != "" && !isExternalURL(href) && !strings.HasPrefix(strings.ToLower(href), "data:") {
			locals = append(locals, href)
		}
	}
	for _, m := range styleBlockPattern.FindAllStringSubmatch(cleaned, -1) {
		locals = append(locals, extractLocalCSSImportsFromCSS(m[1])...)
	}
	return locals
}

func isStylesheetLinkRel(rel string) bool {
	for tok := range strings.FieldsSeq(strings.ToLower(rel)) {
		if tok == "stylesheet" {
			return true
		}
	}
	return false
}

func extractLocalCSSImportsFromCSS(raw string) []string {
	cleaned := cssCommentPattern.ReplaceAllString(raw, "")
	var locals []string
	for _, m := range cssImportPattern.FindAllStringSubmatch(cleaned, -1) {
		u := firstNonEmpty(m[1], m[2], m[3])
		if u != "" && !isExternalURL(u) && !strings.HasPrefix(strings.ToLower(u), "data:") {
			locals = append(locals, u)
		}
	}
	return locals
}

func resolveLocalAssetPath(baseDir, ref string) string {
	trimmed := strings.TrimSpace(ref)
	if idx := strings.IndexAny(trimmed, "?#"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(trimmed), "file://") {
		u, err := url.Parse(trimmed)
		if err != nil {
			return ""
		}
		return filepath.Clean(u.Path)
	}
	if filepath.IsAbs(trimmed) {
		return filepath.Clean(trimmed)
	}
	return filepath.Join(baseDir, trimmed)
}

func isExternalURL(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "//")
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

// --- Chromium Discovery, Process Management & CDP WebSocket ---

func findChromiumBinary() (string, error) {
	if override := strings.TrimSpace(os.Getenv("HATCHERY_CHROMIUM_BIN")); override != "" {
		cleanOverride := filepath.Clean(override)
		if p, err := exec.LookPath(cleanOverride); err == nil {
			return p, nil
		}
		if info, err := os.Stat(cleanOverride); err == nil && !info.IsDir() { //nolint:gosec // HATCHERY_CHROMIUM_BIN is an explicit operator-configured executable path
			return cleanOverride, nil
		}
		return "", fmt.Errorf("HATCHERY_CHROMIUM_BIN %q not found or not executable", override)
	}

	candidates := []string{"chromium", "chromium-browser", "google-chrome"}
	for _, name := range candidates {
		if p, err := exec.LookPath(name); err == nil && p != "" {
			return p, nil
		}
	}
	macPaths := []string{
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
	}
	for _, p := range macPaths {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p, nil
		}
	}
	return "", errors.New("chromium/chrome binary not found (set HATCHERY_CHROMIUM_BIN or install chromium)")
}

func chromiumArgs(userDataDir string) []string {
	return []string{
		"--headless=new",
		"--disable-gpu",
		"--disable-dev-shm-usage",
		"--no-sandbox",
		"--hide-scrollbars",
		"--allow-file-access-from-files",
		"--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE localhost",
		"--remote-debugging-port=0",
		"--user-data-dir=" + userDataDir,
		"--no-first-run",
		"--no-default-browser-check",
		"about:blank",
	}
}

type chromiumCapturer struct {
	findBin func() (string, error)
}

func (c *chromiumCapturer) Capture(ctx context.Context, req captureRequest) ([][]byte, error) {
	finder := c.findBin
	if finder == nil {
		finder = findChromiumBinary
	}
	bin, err := finder()
	if err != nil {
		return nil, err
	}

	userDataDir, err := os.MkdirTemp("", "hatchery-mockup-chrome-*")
	if err != nil {
		return nil, fmt.Errorf("create chromium profile dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(userDataDir) }()

	proc, browserWSURL, err := startChromium(ctx, bin, userDataDir)
	if err != nil {
		return nil, err
	}
	defer proc.stop()

	pageWSURL, err := resolvePageWSURL(ctx, browserWSURL)
	if err != nil {
		return nil, err
	}

	client, err := dialCDP(ctx, pageWSURL)
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()

	return captureWithCDP(ctx, client, req)
}

type chromiumProcess struct {
	cmd *exec.Cmd
}

func (p *chromiumProcess) stop() {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return
	}
	_ = p.cmd.Process.Kill()
	_ = p.cmd.Wait()
}

func startChromium(ctx context.Context, bin, userDataDir string) (*chromiumProcess, string, error) {
	cmd := exec.CommandContext(ctx, bin, chromiumArgs(userDataDir)...) //nolint:gosec // bin resolved by findChromiumBinary with fixed offline flags
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, "", fmt.Errorf("chromium stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, "", fmt.Errorf("start chromium: %w", err)
	}
	proc := &chromiumProcess{cmd: cmd}

	wsURL, err := waitForDevToolsURL(ctx, stderrPipe)
	if err != nil {
		proc.stop()
		return nil, "", err
	}
	return proc, wsURL, nil
}

func waitForDevToolsURL(ctx context.Context, stderr io.Reader) (string, error) {
	type scanRes struct {
		wsURL string
		err   error
	}
	ch := make(chan scanRes, 1)
	go func() {
		scanner := bufio.NewScanner(stderr)
		var tail []string
		for scanner.Scan() {
			line := scanner.Text()
			if _, after, ok := strings.Cut(line, "DevTools listening on "); ok {
				ch <- scanRes{wsURL: strings.TrimSpace(after)}
				_, _ = io.Copy(io.Discard, stderr)
				return
			}
			tail = append(tail, line)
			if len(tail) > 10 {
				tail = tail[1:]
			}
		}
		if err := scanner.Err(); err != nil {
			ch <- scanRes{err: fmt.Errorf("read chromium stderr: %w", err)}
			return
		}
		ch <- scanRes{err: fmt.Errorf("chromium exited before DevTools ready: %s", strings.Join(tail, " | "))}
	}()

	select {
	case <-ctx.Done():
		return "", fmt.Errorf("timed out waiting for chromium DevTools: %w", ctx.Err())
	case res := <-ch:
		return res.wsURL, res.err
	}
}

type devtoolsTarget struct {
	Type                 string `json:"type"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

func resolvePageWSURL(ctx context.Context, browserWSURL string) (string, error) {
	u, err := url.Parse(browserWSURL)
	if err != nil {
		return "", fmt.Errorf("parse browser DevTools URL %q: %w", browserWSURL, err)
	}
	listURL := fmt.Sprintf("http://%s/json/list", u.Host)
	client := &http.Client{Timeout: 5 * time.Second}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		wsURL, found, err := queryPageTarget(ctx, client, listURL)
		if err == nil && found {
			return wsURL, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("no DevTools page target found at %s", listURL)
}

func queryPageTarget(ctx context.Context, client *http.Client, listURL string) (string, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL, http.NoBody)
	if err != nil {
		return "", false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("status %d", resp.StatusCode)
	}
	var targets []devtoolsTarget
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&targets); err != nil {
		return "", false, err
	}
	for _, t := range targets {
		if t.Type == "page" && strings.TrimSpace(t.WebSocketDebuggerURL) != "" {
			return t.WebSocketDebuggerURL, true, nil
		}
	}
	return "", false, nil
}

func captureWithCDP(ctx context.Context, client *cdpClient, req captureRequest) ([][]byte, error) {
	if _, err := client.Call(ctx, "Page.enable", nil); err != nil {
		return nil, fmt.Errorf("cdp Page.enable: %w", err)
	}
	if _, err := client.Call(ctx, "Runtime.enable", nil); err != nil {
		return nil, fmt.Errorf("cdp Runtime.enable: %w", err)
	}
	metrics := map[string]any{
		"width":             req.Width,
		"height":            req.Height,
		"deviceScaleFactor": req.Scale,
		"mobile":            req.Mobile,
	}
	if _, err := client.Call(ctx, "Emulation.setDeviceMetricsOverride", metrics); err != nil {
		return nil, fmt.Errorf("cdp Emulation.setDeviceMetricsOverride: %w", err)
	}

	fileURL := (&url.URL{Scheme: "file", Path: filepath.ToSlash(req.HTMLPath)}).String()
	loadCh := client.Subscribe("Page.loadEventFired")
	if _, err := client.Call(ctx, "Page.navigate", map[string]any{"url": fileURL}); err != nil {
		return nil, fmt.Errorf("cdp Page.navigate: %w", err)
	}
	if err := waitChannel(ctx, loadCh, "Page.loadEventFired"); err != nil {
		return nil, err
	}
	_, _ = client.Call(ctx, "Runtime.evaluate", map[string]any{
		"expression":   "(document.fonts && document.fonts.ready) ? document.fonts.ready.then(() => true) : true",
		"awaitPromise": true,
	})

	if !req.Animated {
		frame, err := captureScreenshotPNG(ctx, client)
		if err != nil {
			return nil, err
		}
		return [][]byte{frame}, nil
	}
	return captureAnimatedFramesCDP(ctx, client, req)
}

func captureAnimatedFramesCDP(ctx context.Context, client *cdpClient, req captureRequest) ([][]byte, error) {
	if _, err := client.Call(ctx, "Emulation.setVirtualTimePolicy", map[string]any{"policy": "pause"}); err != nil {
		return nil, fmt.Errorf("pause virtual time: %w", err)
	}

	count := max(2, req.DurationMS*req.FPS/1000)
	stepMS := 1000.0 / float64(req.FPS)
	frames := make([][]byte, 0, count)

	for i := range count {
		if i > 0 {
			expiredCh := client.Subscribe("Emulation.virtualTimeBudgetExpired")
			params := map[string]any{
				"policy": "pauseIfNetworkFetchesPending",
				"budget": stepMS,
			}
			if _, err := client.Call(ctx, "Emulation.setVirtualTimePolicy", params); err != nil {
				return nil, fmt.Errorf("advance virtual time frame %d: %w", i, err)
			}
			if err := waitChannel(ctx, expiredCh, "Emulation.virtualTimeBudgetExpired"); err != nil {
				return nil, fmt.Errorf("frame %d: %w", i, err)
			}
		}

		tMS := float64(i) * stepMS
		expr := fmt.Sprintf("(function(t){ if (typeof window.__hatcheryAdvanceFrame === 'function') { return window.__hatcheryAdvanceFrame(t); } return null; })(%f)", tMS)
		if _, err := client.Call(ctx, "Runtime.evaluate", map[string]any{
			"expression":   expr,
			"awaitPromise": true,
		}); err != nil {
			return nil, fmt.Errorf("advance frame hook %d: %w", i, err)
		}

		pngBytes, err := captureScreenshotPNG(ctx, client)
		if err != nil {
			return nil, fmt.Errorf("capture frame %d: %w", i, err)
		}
		frames = append(frames, pngBytes)
	}
	return frames, nil
}

func captureScreenshotPNG(ctx context.Context, client *cdpClient) ([]byte, error) {
	raw, err := client.Call(ctx, "Page.captureScreenshot", map[string]any{"format": "png"})
	if err != nil {
		return nil, fmt.Errorf("cdp Page.captureScreenshot: %w", err)
	}
	var res struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("decode screenshot payload: %w", err)
	}
	decoded, err := base64.StdEncoding.DecodeString(res.Data)
	if err != nil {
		return nil, fmt.Errorf("base64 decode screenshot: %w", err)
	}
	return decoded, nil
}

func waitChannel(ctx context.Context, ch <-chan struct{}, name string) error {
	select {
	case <-ctx.Done():
		return fmt.Errorf("waiting for %s: %w", name, ctx.Err())
	case <-ch:
		return nil
	}
}

// --- Minimal Pure-Go RFC 6455 WebSocket + CDP JSON-RPC Client ---

type cdpClient struct {
	conn      net.Conn
	br        *bufio.Reader
	writeMu   sync.Mutex
	nextID    atomic.Int64
	mu        sync.Mutex
	pending   map[int64]chan cdpResponse
	events    map[string][]chan struct{}
	closedErr error
	done      chan struct{}
}

type cdpResponse struct {
	Result json.RawMessage
	Err    error
}

type cdpWireMessage struct {
	ID     int64           `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func dialCDP(ctx context.Context, rawURL string) (*cdpClient, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse ws URL: %w", err)
	}
	if u.Scheme != "ws" {
		return nil, fmt.Errorf("unsupported ws scheme %q", u.Scheme)
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return nil, fmt.Errorf("dial CDP %s: %w", u.Host, err)
	}
	br, err := performWSHandshake(conn, u)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	c := &cdpClient{
		conn:    conn,
		br:      br,
		pending: make(map[int64]chan cdpResponse),
		events:  make(map[string][]chan struct{}),
		done:    make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

func performWSHandshake(conn net.Conn, u *url.URL) (*bufio.Reader, error) {
	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		return nil, fmt.Errorf("generate ws key: %w", err)
	}
	wsKey := base64.StdEncoding.EncodeToString(keyBytes)

	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	reqText := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		path, u.Host, wsKey,
	)
	if _, err := io.WriteString(conn, reqText); err != nil {
		return nil, fmt.Errorf("write ws handshake: %w", err)
	}

	br := bufio.NewReaderSize(conn, 64<<10)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		return nil, fmt.Errorf("read ws handshake: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, fmt.Errorf("ws handshake rejected with status %d", resp.StatusCode)
	}
	expected := computeWSAccept(wsKey)
	if strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")) != expected {
		return nil, errors.New("ws handshake invalid Sec-WebSocket-Accept")
	}
	return br, nil
}

func computeWSAccept(key string) string {
	sum := sha1.Sum([]byte(key + wsGUID)) //nolint:gosec // RFC 6455 Section 4.2.2 mandates SHA-1
	return base64.StdEncoding.EncodeToString(sum[:])
}

func (c *cdpClient) Close() error {
	return c.conn.Close()
}

func (c *cdpClient) Subscribe(method string) <-chan struct{} {
	ch := make(chan struct{}, 1)
	c.mu.Lock()
	c.events[method] = append(c.events[method], ch)
	c.mu.Unlock()
	return ch
}

func (c *cdpClient) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	payload, err := json.Marshal(struct {
		ID     int64  `json:"id"`
		Method string `json:"method"`
		Params any    `json:"params,omitempty"`
	}{
		ID:     id,
		Method: method,
		Params: params,
	})
	if err != nil {
		return nil, err
	}

	respCh := make(chan cdpResponse, 1)
	c.mu.Lock()
	if c.closedErr != nil {
		err := c.closedErr
		c.mu.Unlock()
		return nil, err
	}
	c.pending[id] = respCh
	c.mu.Unlock()

	if err := c.writeFrame(0x1, payload); err != nil {
		c.removePending(id)
		return nil, err
	}

	select {
	case <-ctx.Done():
		c.removePending(id)
		return nil, ctx.Err()
	case res := <-respCh:
		return res.Result, res.Err
	}
}

func (c *cdpClient) removePending(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *cdpClient) readLoop() {
	defer close(c.done)
	for {
		opcode, payload, err := c.readMessage()
		if err != nil {
			c.failAllPending(err)
			return
		}
		if opcode == 0x8 {
			c.failAllPending(io.EOF)
			return
		}
		if opcode == 0x9 {
			_ = c.writeFrame(0xA, payload)
			continue
		}
		if opcode != 0x1 && opcode != 0x2 {
			continue
		}
		c.dispatchMessage(payload)
	}
}

func (c *cdpClient) dispatchMessage(payload []byte) {
	var msg cdpWireMessage
	if err := json.Unmarshal(payload, &msg); err != nil {
		return
	}
	if msg.ID > 0 {
		c.mu.Lock()
		ch, ok := c.pending[msg.ID]
		delete(c.pending, msg.ID)
		c.mu.Unlock()
		if !ok {
			return
		}
		if msg.Error != nil {
			ch <- cdpResponse{Err: fmt.Errorf("CDP error %d: %s", msg.Error.Code, msg.Error.Message)}
			return
		}
		ch <- cdpResponse{Result: msg.Result}
		return
	}
	if msg.Method != "" {
		c.mu.Lock()
		waiters := c.events[msg.Method]
		delete(c.events, msg.Method)
		c.mu.Unlock()
		for _, ch := range waiters {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
}

func (c *cdpClient) failAllPending(err error) {
	c.mu.Lock()
	c.closedErr = err
	for id, ch := range c.pending {
		ch <- cdpResponse{Err: err}
		delete(c.pending, id)
	}
	c.mu.Unlock()
}

func (c *cdpClient) readMessage() (byte, []byte, error) {
	var full bytes.Buffer
	var firstOp byte
	for {
		fin, op, frameData, err := readWSFrame(c.br)
		if err != nil {
			return 0, nil, err
		}
		if op >= 0x8 {
			return op, frameData, nil
		}
		if firstOp == 0 {
			firstOp = op
		}
		if full.Len()+len(frameData) > maxWSFrameBytes {
			return 0, nil, fmt.Errorf("ws message exceeds %d byte limit", maxWSFrameBytes)
		}
		full.Write(frameData)
		if fin {
			return firstOp, full.Bytes(), nil
		}
	}
}

func readWSFrame(br *bufio.Reader) (bool, byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin := hdr[0]&0x80 != 0
	opcode := hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	payloadLen, err := readWSPayloadLen(br, hdr[1]&0x7f)
	if err != nil {
		return false, 0, nil, err
	}
	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(br, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}
	data := make([]byte, payloadLen)
	if _, err := io.ReadFull(br, data); err != nil {
		return false, 0, nil, err
	}
	if masked {
		for i := range data {
			data[i] ^= maskKey[i%4]
		}
	}
	return fin, opcode, data, nil
}

func readWSPayloadLen(br *bufio.Reader, code byte) (uint64, error) {
	var payloadLen uint64
	switch code {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, err
		}
		payloadLen = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, err
		}
		payloadLen = binary.BigEndian.Uint64(ext[:])
	default:
		payloadLen = uint64(code)
	}
	if payloadLen > maxWSFrameBytes {
		return 0, fmt.Errorf("ws frame exceeds %d byte limit", maxWSFrameBytes)
	}
	return payloadLen, nil
}

func (c *cdpClient) writeFrame(opcode byte, payload []byte) error {
	var maskKey [4]byte
	if _, err := rand.Read(maskKey[:]); err != nil {
		return err
	}
	frame := buildMaskedWSFrame(opcode, payload, maskKey)

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err := c.conn.Write(frame)
	return err
}

func buildMaskedWSFrame(opcode byte, payload []byte, maskKey [4]byte) []byte {
	n := len(payload)
	header := make([]byte, 0, 14)
	header = append(header, 0x80|(opcode&0x0f))
	switch {
	case n < 126:
		header = append(header, 0x80|byte(n))
	case n <= 0xffff:
		header = append(header, 0x80|126)
		header = binary.BigEndian.AppendUint16(header, uint16(n))
	default:
		header = append(header, 0x80|127)
		header = binary.BigEndian.AppendUint64(header, uint64(n))
	}
	header = append(header, maskKey[:]...)
	out := make([]byte, len(header)+n)
	copy(out, header)
	for i := range n {
		out[len(header)+i] = payload[i] ^ maskKey[i%4]
	}
	return out
}
