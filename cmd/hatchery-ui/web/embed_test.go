package web

import (
	"bytes"
	"io/fs"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestAssetsServesRequiredFiles(t *testing.T) {
	assets := Assets()
	required := []string{
		"index.html",
		"styles.css",
		"motion.css",
		"models-drawer.css",
		"app.js",
		"sheet.js",
		"stream-motion.js",
		"models-drawer.js",
	}

	for _, name := range required {
		data, err := fs.ReadFile(assets, name)
		if err != nil {
			t.Fatalf("expected embedded asset %q to exist: %v", name, err)
		}
		if len(bytes.TrimSpace(data)) == 0 {
			t.Fatalf("expected embedded asset %q to be non-empty", name)
		}
	}
}

func TestAssetsHaveZeroExternalCDNs(t *testing.T) {
	assets := Assets()
	forbidden := []string{
		"https://",
		"http://",
		"tailwindcss",
		"iconify",
		"fonts.googleapis",
		"fontshare",
		"cdn.",
	}

	err := fs.WalkDir(assets, ".", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		if ext != ".html" && ext != ".css" && ext != ".js" {
			return nil
		}
		raw, err := fs.ReadFile(assets, path)
		if err != nil {
			return err
		}
		lower := strings.ToLower(string(raw))
		for _, needle := range forbidden {
			if strings.Contains(lower, needle) {
				t.Errorf("asset %q contains forbidden external CDN reference %q", path, needle)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk embedded assets: %v", err)
	}
}

func TestEmbeddedFontsHaveValidWOFF2Magic(t *testing.T) {
	assets := Assets()
	entries, err := fs.ReadDir(assets, "fonts")
	if err != nil {
		t.Fatalf("read fonts directory: %v", err)
	}

	woff2Magic := []byte{'w', 'O', 'F', '2'}
	var fontCount int
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".woff2" {
			continue
		}
		fontCount++
		data, readErr := fs.ReadFile(assets, filepath.Join("fonts", entry.Name()))
		if readErr != nil {
			t.Fatalf("read font %q: %v", entry.Name(), readErr)
		}
		if len(data) < 4 || !bytes.Equal(data[:4], woff2Magic) {
			t.Errorf("font %q does not start with valid wOF2 magic bytes (len=%d)", entry.Name(), len(data))
		}
	}
	if fontCount == 0 {
		t.Fatal("expected at least one bundled .woff2 font file under assets/fonts/")
	}
}

func TestBlueprintDomainInvariants(t *testing.T) {
	assets := Assets()
	checkedFiles := []string{"index.html", "app.js", "sheet.js"}
	forbiddenTokens := []string{
		"01.",
		"02.",
		"03.",
		"approved in",
		"adv. review",
		"round 1",
		"2 rounds",
		"hatchet",
		"langfuse",
		"raw stdout",
		"stdout.log",
	}

	for _, name := range checkedFiles {
		raw, err := fs.ReadFile(assets, name)
		if err != nil {
			t.Fatalf("read %q: %v", name, err)
		}
		lower := strings.ToLower(string(raw))
		for _, token := range forbiddenTokens {
			if strings.Contains(lower, token) {
				t.Errorf("asset %q contains forbidden domain token %q", name, token)
			}
		}
	}
}

func TestIndexHTMLMountPointsAndContracts(t *testing.T) {
	raw, err := fs.ReadFile(Assets(), "index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	html := string(raw)

	requiredSnippets := []string{
		`id="admin-models-slot"`,
		`id="inspection-sheet-root"`,
		`sheet-card`,
		`id="models-drawer-root"`,
		`id="slot-linux-vm"`,
		`id="slot-macos-ios"`,
		`data-env="prod"`,
		`data-env="staging"`,
		`hatchery-cockpit-theme`,
		`href="./styles.css"`,
		`href="./motion.css"`,
		`href="./models-drawer.css"`,
		`src="./app.js"`,
		`src="./sheet.js"`,
		`src="./stream-motion.js"`,
		`src="./models-drawer.js"`,
	}
	for _, snippet := range requiredSnippets {
		if !strings.Contains(html, snippet) {
			t.Errorf("index.html missing required snippet %q", snippet)
		}
	}

	buttonRe := regexp.MustCompile(`<button\b[^>]*>`)
	for _, tag := range buttonRe.FindAllString(html, -1) {
		if !strings.Contains(tag, `type="button"`) {
			t.Errorf("button tag in index.html missing type=\"button\": %s", tag)
		}
	}
}

func TestStylesAndRegistryContracts(t *testing.T) {
	cssRaw, err := fs.ReadFile(Assets(), "styles.css")
	if err != nil {
		t.Fatalf("read styles.css: %v", err)
	}
	if strings.Contains(strings.ToLower(string(cssRaw)), "box-shadow") {
		t.Error("styles.css must maintain flat 2D Blueprint aesthetic with zero box-shadow")
	}

	jsRaw, err := fs.ReadFile(Assets(), "app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	js := string(jsRaw)
	requiredExports := []string{
		"globalThis.HatcheryCockpit",
		"getState",
		"setState",
		"fetchFloor",
		"selectRun",
		"setEnv",
		"renderFloor",
		"onStateChange",
		"registerSheetRenderer",
		"registerStreamModule",
		"registerModelsModule",
		"appendLiveActivity",
		"updateRunDetail",
		"getActiveRunDetail",
		"formatDuration",
		"escapeHTML",
	}
	for _, symbol := range requiredExports {
		if !strings.Contains(js, symbol) {
			t.Errorf("app.js missing required registry symbol %q", symbol)
		}
	}
}

func TestInspectionSheetContracts(t *testing.T) {
	assets := Assets()

	cssRaw, err := fs.ReadFile(assets, "styles.css")
	if err != nil {
		t.Fatalf("read styles.css: %v", err)
	}
	css := string(cssRaw)
	requiredCSS := []string{
		".sheet-card",
		".artifact-chip",
		"height: 22px;",
		".artifact-chip--empty",
		"border-style: dashed;",
		".adversary-well",
		"max-height: 160px;",
		"overflow-y: auto;",
		".step-failed",
		".step-failure-callout",
		".jump-to-live-btn",
		".disclosure-chevron",
	}
	for _, snippet := range requiredCSS {
		if !strings.Contains(css, snippet) {
			t.Errorf("styles.css missing required inspection sheet CSS %q", snippet)
		}
	}

	sheetRaw, err := fs.ReadFile(assets, "sheet.js")
	if err != nil {
		t.Fatalf("read sheet.js: %v", err)
	}
	sheet := string(sheetRaw)
	requiredSheet := []string{
		"registerSheetRenderer",
		"/api/v1/runs/",
		`width="10" height="10"`,
		"artifact-chip--link",
		"artifact-chip--empty",
		"data-heartbeat-dot",
		"data-heartbeat-label",
		"data-run-cost",
		"data-run-tokens",
		"data-live-activity-dot",
		"data-live-feed",
		"data-jump-to-live",
		"adversary-drawer",
		"adversary-well",
		"step-failure-callout",
		"jump-to-live-btn",
		"stream-entry",
		"appendLiveActivity",
		"updateRunDetail",
		"getActiveRunDetail",
	}
	for _, snippet := range requiredSheet {
		if !strings.Contains(sheet, snippet) {
			t.Errorf("sheet.js missing required inspection sheet contract %q", snippet)
		}
	}

	buttonRe := regexp.MustCompile(`<button\b[^>]*>`)
	for _, tag := range buttonRe.FindAllString(sheet, -1) {
		if !strings.Contains(tag, `type="button"`) {
			t.Errorf("button tag in sheet.js missing type=\"button\": %s", tag)
		}
	}
}

func TestEmbeddedJavaScriptSyntax(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed in PATH; skipping JS syntax check")
	}

	jsFiles := []string{
		"app.js",
		"sheet.js",
		"stream-motion.js",
		"models-drawer.js",
	}
	for _, name := range jsFiles {
		fullPath := filepath.Join("assets", name)
		out, runErr := exec.Command(nodeBin, "--check", fullPath).CombinedOutput()
		if runErr != nil {
			t.Errorf("node --check failed for %s: %v\n%s", name, runErr, string(out))
		}
	}
}
