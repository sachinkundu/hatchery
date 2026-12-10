package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	// Valid 4x4 lossless single-frame WebP fixtures (uniform solid vs checkerboard).
	blankSingleFrameWebPB64    = "UklGRh4AAABXRUJQVlA4TBEAAAAvA8AAAAfQ+tb3vv+BiOh/AAA="
	nonBlankSingleFrameWebPB64 = "UklGRioAAABXRUJQVlA4TB0AAAAvA8AAAA/wsvp/1L/8fv7jAWraNmDxlXRE9D84BwA="
)

func decodeB64Fixture(t *testing.T, raw string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		t.Fatalf("decode base64 fixture: %v", err)
	}
	return b
}

func writeValidStageDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	assetsDir := filepath.Join(dir, "assets")
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(assetsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(srcDir, 0o750); err != nil {
		t.Fatal(err)
	}

	walkthrough := `# Visual Proposal Walkthrough

Reference precedent: [Monzo iOS](https://mobbin.com/screens/example)

![Concept A](assets/concept-a.png)
![Sheet Spring Motion](./assets/sheet-motion.webp "Spring detent")
![Static WebP](assets/static-card.webp)
`
	if err := os.WriteFile(filepath.Join(dir, "walkthrough.md"), []byte(walkthrough), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assetsDir, "concept-a.png"), makeTestPNG(t, 200, 400, false), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assetsDir, "sheet-motion.webp"), makeAnimatedWebPFixture(590, 1280, 6, -1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assetsDir, "static-card.webp"), decodeB64Fixture(t, nonBlankSingleFrameWebPB64), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "board.html"), []byte(`<!doctype html><html><head><link rel="stylesheet" href="./tokens.css"></head><body><a href="https://mobbin.com/screens/x">ref</a></body></html>`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "tokens.css"), []byte(`:root { --bg: #0f172a; } .icon { background: url("data:image/svg+xml,<svg></svg>"); }`), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestValidateStageDirSuccess(t *testing.T) {
	dir := writeValidStageDir(t)
	if err := validateStageDir(dir); err != nil {
		t.Fatalf("expected valid stage dir to pass, got: %v", err)
	}
}

func TestValidateStageDirWalkthroughChecks(t *testing.T) {
	t.Run("missing walkthrough.md", func(t *testing.T) {
		dir := writeValidStageDir(t)
		_ = os.Remove(filepath.Join(dir, "walkthrough.md"))
		err := validateStageDir(dir)
		if err == nil || !strings.Contains(err.Error(), "walkthrough.md") {
			t.Fatalf("expected missing walkthrough error, got %v", err)
		}
	})

	t.Run("empty walkthrough.md", func(t *testing.T) {
		dir := writeValidStageDir(t)
		_ = os.WriteFile(filepath.Join(dir, "walkthrough.md"), []byte("   \n\t "), 0o600)
		err := validateStageDir(dir)
		if err == nil || !strings.Contains(err.Error(), "empty") {
			t.Fatalf("expected empty walkthrough error, got %v", err)
		}
	})

	t.Run("no relative assets links", func(t *testing.T) {
		dir := writeValidStageDir(t)
		_ = os.WriteFile(filepath.Join(dir, "walkthrough.md"), []byte("# Notes\nSee [Mobbin](https://mobbin.com/screens/1)\n"), 0o600)
		err := validateStageDir(dir)
		if err == nil || !strings.Contains(err.Error(), "no relative assets/... links") {
			t.Fatalf("expected missing asset link error, got %v", err)
		}
	})

	t.Run("broken relative asset link", func(t *testing.T) {
		dir := writeValidStageDir(t)
		_ = os.WriteFile(filepath.Join(dir, "walkthrough.md"), []byte("![Missing](assets/does-not-exist.png)\n"), 0o600)
		err := validateStageDir(dir)
		if err == nil || !strings.Contains(err.Error(), "missing asset") {
			t.Fatalf("expected broken asset link error, got %v", err)
		}
	})

	t.Run("path traversal asset link rejected", func(t *testing.T) {
		dir := writeValidStageDir(t)
		_ = os.WriteFile(filepath.Join(dir, "walkthrough.md"), []byte("![Escape](assets/../walkthrough.md)\n"), 0o600)
		err := validateStageDir(dir)
		if err == nil || !strings.Contains(err.Error(), "does not resolve inside assets/") {
			t.Fatalf("expected traversal rejection, got %v", err)
		}
	})
}

func TestValidateStageDirAssetInspection(t *testing.T) {
	t.Run("blank PNG rejected", func(t *testing.T) {
		dir := writeValidStageDir(t)
		_ = os.WriteFile(filepath.Join(dir, "assets", "concept-a.png"), makeTestPNG(t, 400, 800, true), 0o600)
		err := validateStageDir(dir)
		if err == nil || !strings.Contains(err.Error(), "blank") {
			t.Fatalf("expected blank PNG error, got %v", err)
		}
	})

	t.Run("PNG exceeding 1280px rejected", func(t *testing.T) {
		dir := writeValidStageDir(t)
		_ = os.WriteFile(filepath.Join(dir, "assets", "concept-a.png"), makeTestPNG(t, 600, 1400, false), 0o600)
		err := validateStageDir(dir)
		if err == nil || !strings.Contains(err.Error(), "exceed 1280px") {
			t.Fatalf("expected max dimension error, got %v", err)
		}
	})

	t.Run("single-frame blank WebP rejected", func(t *testing.T) {
		dir := writeValidStageDir(t)
		_ = os.WriteFile(filepath.Join(dir, "assets", "static-card.webp"), decodeB64Fixture(t, blankSingleFrameWebPB64), 0o600)
		err := validateStageDir(dir)
		if err == nil || !strings.Contains(err.Error(), "single-frame WebP image is blank") {
			t.Fatalf("expected blank single-frame WebP error, got %v", err)
		}
	})

	t.Run("motion WebP with only 1 frame rejected", func(t *testing.T) {
		dir := writeValidStageDir(t)
		_ = os.WriteFile(filepath.Join(dir, "assets", "sheet-motion.webp"), decodeB64Fixture(t, nonBlankSingleFrameWebPB64), 0o600)
		err := validateStageDir(dir)
		if err == nil || !strings.Contains(err.Error(), "requires > 1 frame") {
			t.Fatalf("expected multi-frame motion WebP error, got %v", err)
		}
	})

	t.Run("ANIM WebP with single ANMF frame rejected", func(t *testing.T) {
		dir := writeValidStageDir(t)
		_ = os.WriteFile(filepath.Join(dir, "assets", "static-card.webp"), makeAnimatedWebPFixture(400, 800, 1, -1), 0o600)
		err := validateStageDir(dir)
		if err == nil || !strings.Contains(err.Error(), "requires > 1 frame") {
			t.Fatalf("expected animated single-frame WebP error, got %v", err)
		}
	})

	t.Run("animated WebP with empty frame rejected", func(t *testing.T) {
		dir := writeValidStageDir(t)
		_ = os.WriteFile(filepath.Join(dir, "assets", "sheet-motion.webp"), makeAnimatedWebPFixture(400, 800, 3, 2), 0o600)
		err := validateStageDir(dir)
		if err == nil || !strings.Contains(err.Error(), "empty frame") {
			t.Fatalf("expected empty frame error, got %v", err)
		}
	})

	t.Run("asset exceeding 8 MiB rejected", func(t *testing.T) {
		dir := writeValidStageDir(t)
		huge := make([]byte, maxAssetBytes+1)
		_ = os.WriteFile(filepath.Join(dir, "assets", "concept-a.png"), huge, 0o600)
		err := validateStageDir(dir)
		if err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("expected 8 MiB size error, got %v", err)
		}
	})

	t.Run("empty 0-byte asset rejected", func(t *testing.T) {
		dir := writeValidStageDir(t)
		_ = os.WriteFile(filepath.Join(dir, "assets", "concept-a.png"), nil, 0o600)
		err := validateStageDir(dir)
		if err == nil || !strings.Contains(err.Error(), "0 bytes") {
			t.Fatalf("expected 0-byte error, got %v", err)
		}
	})
}

func TestValidateStageDirOfflineSources(t *testing.T) {
	t.Run("rejects external stylesheet in src HTML", func(t *testing.T) {
		dir := writeValidStageDir(t)
		_ = os.WriteFile(
			filepath.Join(dir, "src", "board.html"),
			[]byte(`<link rel="stylesheet" href="https://fonts.googleapis.com/css2?family=Inter">`),
			0o600,
		)
		err := validateStageDir(dir)
		if err == nil || !strings.Contains(err.Error(), "https://fonts.googleapis.com/css2?family=Inter") {
			t.Fatalf("expected external HTML URL error, got %v", err)
		}
	})

	t.Run("rejects external url() in src CSS", func(t *testing.T) {
		dir := writeValidStageDir(t)
		_ = os.WriteFile(
			filepath.Join(dir, "src", "tokens.css"),
			[]byte(`body { background: url(https://cdn.example.com/bg.png); }`),
			0o600,
		)
		err := validateStageDir(dir)
		if err == nil || !strings.Contains(err.Error(), "https://cdn.example.com/bg.png") {
			t.Fatalf("expected external CSS URL error, got %v", err)
		}
	})
}
