package workflowrt

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hatchery/internal/linear"
	"hatchery/internal/workflowrt/flowtest"
)

func TestExtractLinearUploadURLs(t *testing.T) {
	text := `
See ![Mockup](https://uploads.linear.app/org/u1/Screen%20Shot.png) and [Spec PDF](https://uploads.linear.app/org/u2/spec(1).pdf).
Also bare link: https://uploads.linear.app/org/u3/data.csv, and duplicate https://uploads.linear.app/org/u1/Screen%20Shot.png.
Angle link: <https://uploads.linear.app/org/u4/diagram.svg>
Explicit port 443: https://uploads.linear.app:443/org/u5/notes.md!
Ignore spoofed host: https://uploads.linear.app.evil.com/org/bad.pdf
Ignore HTTP: http://uploads.linear.app/org/insecure.png
Ignore external: https://example.com/a.pdf
`
	got := ExtractLinearUploadURLs(text)
	want := []string{
		"https://uploads.linear.app/org/u1/Screen%20Shot.png",
		"https://uploads.linear.app/org/u2/spec(1).pdf",
		"https://uploads.linear.app/org/u3/data.csv",
		"https://uploads.linear.app/org/u4/diagram.svg",
		"https://uploads.linear.app:443/org/u5/notes.md",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ExtractLinearUploadURLs =\n%#v\nwant:\n%#v", got, want)
	}
}

func TestIsSafeLinearContextFilename(t *testing.T) {
	valid := []string{
		"SAC-400.md",
		"docs/sync-architecture.md",
		"docs/rfc-1234abcd.md",
		"attachments/spec.pdf",
		"attachments/shot-1.png",
		"attachments/photo.jpg",
		"attachments/photo.jpeg",
		"attachments/anim.webp",
		"attachments/clip.gif",
		"attachments/icon.svg",
		"attachments/readme.md",
		"attachments/log.txt",
		"attachments/table.csv",
		"attachments/config.json",
		"attachments/schema.yaml",
		"attachments/schema.yml",
	}
	for _, name := range valid {
		if !IsSafeLinearContextFilename(name) {
			t.Errorf("IsSafeLinearContextFilename(%q) = false, want true", name)
		}
	}

	invalid := []string{
		"",
		".md",
		"../evil.md",
		"/etc/passwd",
		"docs/../evil.md",
		"docs/sub/nested.md",
		"docs/.hidden.md",
		"docs/spec.pdf",
		"attachments/sub/file.pdf",
		"attachments/.hidden.pdf",
		"attachments/.pdf",
		"attachments/malware.sh",
		"attachments/archive.zip",
		"attachments/video.mov",
		"attachments\\spec.pdf",
		"other/file.md",
		"spec.pdf",
	}
	for _, name := range invalid {
		if IsSafeLinearContextFilename(name) {
			t.Errorf("IsSafeLinearContextFilename(%q) = true, want false", name)
		}
	}
}

func TestApplyLinearIssueContext_DocsAttachmentsGracefulDegradationAndIndex(t *testing.T) {
	ic := sampleLinearIssueContext()
	ic.Issue.Description = strings.Join([]string{
		"Build the sync queue per [Architecture PDF](https://uploads.linear.app/org/a1/Design%20Spec.pdf).",
		"Duplicate name in another folder: https://uploads.linear.app/org/a2/Design%20Spec.pdf",
		"No-ext upload: https://uploads.linear.app/org/a3/opaque-blob",
		"Disallowed archive: https://uploads.linear.app/org/a4/archive.zip",
		"Failing download: https://uploads.linear.app/org/a5/missing.png",
		"Oversize pdf: https://uploads.linear.app/org/a6/huge.pdf",
		"Bad MIME upload: https://uploads.linear.app/org/a7/unknown-bin",
	}, "\n")
	ic.Comments = append(ic.Comments, linear.Comment{
		ID:   "c-img",
		Body: "Screenshot from comment: ![Error](https://uploads.linear.app/org/c1/error.png)",
	})
	ic.Attachments = []linear.IssueAttachment{
		{ID: "att-ext", Title: "Figma Flow", Subtitle: "iOS Checkout", URL: "https://www.figma.com/file/checkout"},
		{ID: "att-up", Title: "Inline Upload.csv", URL: "https://uploads.linear.app/org/att1/metrics"},
	}
	ic.Documents = []linear.LinearDocument{
		{
			ID:        "doc-1",
			Title:     "Offline Sync PRD",
			Content:   "# PRD\nEmbedded diagram: ![](https://uploads.linear.app/org/d1/flow.svg)",
			URL:       "https://linear.app/team/document/prd",
			UpdatedAt: "2026-12-12T05:00:00Z",
		},
		{
			ID:        "doc-2",
			Title:     "Offline Sync PRD", // intentional title collision with different ID
			Content:   "# PRD v2\nUpdated constraints.",
			URL:       "https://linear.app/team/document/prd-v2",
			UpdatedAt: "2026-12-12T06:00:00Z",
		},
	}
	ic.Epic.Documents = []linear.LinearDocument{
		{
			ID:      "doc-epic",
			Title:   "Epic Architecture",
			Content: "Shared architecture constraints.",
			URL:     "https://linear.app/team/document/epic-arch",
		},
	}
	ic.Related[0].Comments = []linear.Comment{
		{
			ID:   "rc-shot",
			Body: "TestFlight feedback screenshot: ![Crash](https://uploads.linear.app/org/tf1/testflight-crash.webp)",
		},
	}

	lin := &flowtest.FakeLinearClient{
		Uploads: map[string]flowtest.FakeLinearUpload{
			"https://uploads.linear.app/org/a1/Design%20Spec.pdf": {
				Data:        []byte("%PDF-1.7 primary spec bytes"),
				ContentType: "application/pdf",
			},
			"https://uploads.linear.app/org/a2/Design%20Spec.pdf": {
				Data:        []byte("%PDF-1.7 second spec bytes"),
				ContentType: "application/pdf",
			},
			"https://uploads.linear.app/org/a3/opaque-blob": {
				Data:        []byte("%PDF-1.7 detected from content type"),
				ContentType: "application/pdf; charset=binary",
			},
			"https://uploads.linear.app/org/a5/missing.png": {
				Err: errors.New("linear: upload download returned HTTP 404"),
			},
			"https://uploads.linear.app/org/a6/huge.pdf": {
				Err: fmt.Errorf("linear: upload exceeds %d byte limit", MaxLinearAttachmentFileBytes),
			},
			"https://uploads.linear.app/org/a7/unknown-bin": {
				Data:        []byte{0x00, 0x01, 0x02, 0x03},
				ContentType: "application/zip",
			},
			"https://uploads.linear.app/org/c1/error.png": {
				Data:        []byte("\x89PNG\r\n\x1a\npng-data"),
				ContentType: "image/png",
			},
			"https://uploads.linear.app/org/att1/metrics": {
				Data:        []byte("col1,col2\n1,2\n"),
				ContentType: "text/plain",
			},
			"https://uploads.linear.app/org/d1/flow.svg": {
				Data:        []byte("<svg></svg>"),
				ContentType: "image/svg+xml",
			},
			"https://uploads.linear.app/org/tf1/testflight-crash.webp": {
				Data:        []byte("RIFFxxxxWEBPVP8 "),
				ContentType: "image/webp",
			},
		},
	}

	trajDir := t.TempDir()
	rt := Runtime{
		Linear:        lin,
		TrajectoryDir: trajDir,
	}
	var state DevFlowState
	fctx := newFakeHatchetContext(context.Background(), "run-attachments")

	if err := ApplyLinearIssueContext(fctx, rt, &state, ic); err != nil {
		t.Fatalf("ApplyLinearIssueContext: %v", err)
	}

	// Verify archive.zip was rejected pre-download (never fetched)
	if slices.Contains(lin.DownloadedURLs, "https://uploads.linear.app/org/a4/archive.zip") {
		t.Fatalf("expected .zip URL to be skipped before download, downloaded=%v", lin.DownloadedURLs)
	}

	// Verify state remains tiny (out-of-band key only)
	if !state.HasLinearContextFiles || state.LinearContextBundleKey == "" || state.LinearContextBundleB64 != "" {
		t.Fatalf("expected out-of-band bundle key, got has=%v key=%q b64len=%d",
			state.HasLinearContextFiles, state.LinearContextBundleKey, len(state.LinearContextBundleB64))
	}

	// Load and unpack archive entries
	b64, err := LoadLinearContextBundleB64(trajDir, state)
	if err != nil {
		t.Fatalf("LoadLinearContextBundleB64: %v", err)
	}
	if err := ValidateLinearContextArchive(b64); err != nil {
		t.Fatalf("ValidateLinearContextArchive: %v", err)
	}
	entries := readTarGzEntries(t, b64)

	// Related issues present
	if _, ok := entries["SAC-400.md"]; !ok {
		t.Fatalf("missing SAC-400.md in archive: %v", sortedKeys(entries))
	}
	// Docs present (including collision-deduped doc)
	if docBody := string(entries["docs/offline-sync-prd.md"]); !strings.Contains(docBody, "# Offline Sync PRD") || !strings.Contains(docBody, "Embedded diagram") {
		t.Fatalf("unexpected docs/offline-sync-prd.md: %q", docBody)
	}
	if _, ok := entries["docs/epic-architecture.md"]; !ok {
		t.Fatalf("missing docs/epic-architecture.md in archive: %v", sortedKeys(entries))
	}
	hasCollisionDoc := false
	for k := range entries {
		if strings.HasPrefix(k, "docs/offline-sync-prd-") && strings.HasSuffix(k, ".md") {
			hasCollisionDoc = true
		}
	}
	if !hasCollisionDoc {
		t.Fatalf("expected collision-deduped doc in archive, got %v", sortedKeys(entries))
	}

	// Attachments present at full fidelity (raw bytes untouched!)
	if got := string(entries["attachments/design-spec.pdf"]); got != "%PDF-1.7 primary spec bytes" {
		t.Fatalf("attachments/design-spec.pdf = %q", got)
	}
	hasCollisionPDF := false
	for k, v := range entries {
		if strings.HasPrefix(k, "attachments/design-spec-") && strings.HasSuffix(k, ".pdf") && string(v) == "%PDF-1.7 second spec bytes" {
			hasCollisionPDF = true
		}
	}
	if !hasCollisionPDF {
		t.Fatalf("expected collision-deduped design-spec-<hash>.pdf, got %v", sortedKeys(entries))
	}
	if got := string(entries["attachments/opaque-blob.pdf"]); got != "%PDF-1.7 detected from content type" {
		t.Fatalf("attachments/opaque-blob.pdf = %q", got)
	}
	if got := string(entries["attachments/error.png"]); got != "\x89PNG\r\n\x1a\npng-data" {
		t.Fatalf("attachments/error.png = %q", got)
	}
	if got := string(entries["attachments/metrics.csv"]); got != "col1,col2\n1,2\n" {
		t.Fatalf("attachments/metrics.csv = %q", got)
	}
	if got := string(entries["attachments/flow.svg"]); got != "<svg></svg>" {
		t.Fatalf("attachments/flow.svg = %q", got)
	}
	if got := string(entries["attachments/testflight-crash.webp"]); got != "RIFFxxxxWEBPVP8 " {
		t.Fatalf("attachments/testflight-crash.webp = %q", got)
	}

	// Verify prompt index includes docs, attachments, raw-file read_file guidance, skipped warnings, and external links
	for _, want := range []string{
		"### Linear Documents",
		"$HATCHERY_SCRATCH_DIR/linear/docs/offline-sync-prd.md",
		"### Attached Files",
		"full-fidelity raw files",
		"MUST inspect them directly with `read_file`",
		"do NOT run `cat`/`strings`",
		"$HATCHERY_SCRATCH_DIR/linear/attachments/design-spec.pdf",
		"`application/pdf`",
		"$HATCHERY_SCRATCH_DIR/linear/attachments/testflight-crash.webp",
		"Skipped attachments (not downloaded):",
		"archive.zip",
		"unsupported file extension",
		"missing.png",
		"HTTP 404",
		"huge.pdf",
		"exceeds per-file limit",
		"unknown-bin",
		"unsupported content type",
		"### External Attachment Links (metadata only — not fetched)",
		"**Figma Flow** — iOS Checkout (from `SAC-500`) — https://www.figma.com/file/checkout",
	} {
		if !strings.Contains(state.IssueLinks, want) {
			t.Errorf("IssueLinks missing %q\nfull IssueLinks:\n%s", want, state.IssueLinks)
		}
	}
}

func TestDownloadLinearAttachments_CountAndTotalCaps(t *testing.T) {
	var candidates []linearUploadCandidate
	for i := range 23 {
		candidates = append(candidates, linearUploadCandidate{
			URL:         fmt.Sprintf("https://uploads.linear.app/org/f-%02d.png", i),
			SourceIssue: "SAC-1",
		})
	}
	lin := &flowtest.FakeLinearClient{
		DownloadUploadFn: func(_ context.Context, _ string, _ int64) ([]byte, string, error) {
			return []byte("png"), "image/png", nil
		},
	}
	downloaded, skipped, files := downloadLinearAttachments(context.Background(), lin, candidates, MaxLinearAttachmentCount, nil)
	if len(downloaded) != MaxLinearAttachmentCount || len(files) != MaxLinearAttachmentCount {
		t.Fatalf("got %d downloaded / %d files, want %d", len(downloaded), len(files), MaxLinearAttachmentCount)
	}
	if len(skipped) != 3 {
		t.Fatalf("got %d skipped, want 3: %+v", len(skipped), skipped)
	}
	if !strings.Contains(skipped[0].Reason, "max attachment count") {
		t.Fatalf("unexpected skip reason: %q", skipped[0].Reason)
	}

	// Test total bytes cap (3 files x 9 MiB -> third exceeds 25 MiB remaining budget)
	bigPayload := bytes.Repeat([]byte("P"), 9<<20)
	bigLin := &flowtest.FakeLinearClient{
		DownloadUploadFn: func(_ context.Context, _ string, maxBytes int64) ([]byte, string, error) {
			if int64(len(bigPayload)) > maxBytes {
				return nil, "", fmt.Errorf("linear: upload exceeds %d byte limit", maxBytes)
			}
			return bigPayload, "application/pdf", nil
		},
	}
	bigCandidates := []linearUploadCandidate{
		{URL: "https://uploads.linear.app/org/part1.pdf", SourceIssue: "SAC-2"},
		{URL: "https://uploads.linear.app/org/part2.pdf", SourceIssue: "SAC-2"},
		{URL: "https://uploads.linear.app/org/part3.pdf", SourceIssue: "SAC-2"},
	}
	dlBig, skipBig, _ := downloadLinearAttachments(context.Background(), bigLin, bigCandidates, MaxLinearAttachmentCount, nil)
	if len(dlBig) != 2 || len(skipBig) != 1 {
		t.Fatalf("got %d downloaded / %d skipped, want 2 / 1", len(dlBig), len(skipBig))
	}
	if !strings.Contains(skipBig[0].Reason, "remaining total attachment budget") {
		t.Fatalf("unexpected total cap skip reason: %q", skipBig[0].Reason)
	}
}

func TestBuildMaterializeLinearContextCommand_UnpacksSubdirsCleanGitStatus(t *testing.T) {
	repoDir := t.TempDir()
	scratchDir := t.TempDir()

	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "README.md"}, {"commit", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	raw, err := PackLinearContextBundleBytes(map[string][]byte{
		"SAC-400.md":             []byte("# Epic\n"),
		"docs/prd.md":            []byte("# PRD\n"),
		"attachments/spec.pdf":   []byte("%PDF-1.7 raw binary\x00\x01\xff"),
		"attachments/screen.png": []byte("\x89PNG\r\n\x1a\nraw"),
	})
	if err != nil {
		t.Fatalf("PackLinearContextBundleBytes: %v", err)
	}

	script := BuildMaterializeLinearContextCommand(base64.StdEncoding.EncodeToString(raw))
	cmd := exec.Command("sh", "-c", script)
	cmd.Dir = repoDir
	cmd.Env = append(os.Environ(), EnvScratchDir+"="+scratchDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("materialize script failed: %v\n%s", err, out)
	}

	pdfBytes, err := os.ReadFile(filepath.Join(scratchDir, ScratchSubpathLinear, "attachments", "spec.pdf"))
	if err != nil || string(pdfBytes) != "%PDF-1.7 raw binary\x00\x01\xff" {
		t.Fatalf("spec.pdf = %q (err=%v)", pdfBytes, err)
	}
	docBytes, err := os.ReadFile(filepath.Join(scratchDir, ScratchSubpathLinear, "docs", "prd.md"))
	if err != nil || string(docBytes) != "# PRD\n" {
		t.Fatalf("prd.md = %q (err=%v)", docBytes, err)
	}
	relBytes, err := os.ReadFile(filepath.Join(scratchDir, ScratchSubpathLinear, "SAC-400.md"))
	if err != nil || string(relBytes) != "# Epic\n" {
		t.Fatalf("SAC-400.md = %q (err=%v)", relBytes, err)
	}
}

func TestApplyLinearIssueContext_ExternalLinksOnlyNoEmptyBundle(t *testing.T) {
	ic := linear.IssueContext{
		Issue: linear.Issue{Identifier: "SAC-700", Title: "Only external link"},
		Attachments: []linear.IssueAttachment{
			{ID: "a1", Title: "PRD Link", URL: "https://docs.example.com/prd"},
		},
	}
	var state DevFlowState
	if err := ApplyLinearIssueContext(context.Background(), Runtime{}, &state, ic); err != nil {
		t.Fatalf("ApplyLinearIssueContext: %v", err)
	}
	if state.HasLinearContextFiles {
		t.Fatal("expected HasLinearContextFiles=false when only external metadata links exist")
	}
	if !strings.Contains(state.IssueLinks, "https://docs.example.com/prd") {
		t.Fatalf("expected external link in IssueLinks, got: %q", state.IssueLinks)
	}
}

func TestFormatHumanByteSize(t *testing.T) {
	if got := formatHumanByteSize(512); got != "512 B" {
		t.Errorf("got %q, want 512 B", got)
	}
	if got := formatHumanByteSize(2048); got != "2.0 KiB" {
		t.Errorf("got %q, want 2.0 KiB", got)
	}
	if got := formatHumanByteSize(3 << 20); got != "3.0 MiB" {
		t.Errorf("got %q, want 3.0 MiB", got)
	}
}

func TestLinearAttachmentEdgeCases_MIMEAndDocDedupAndTrim(t *testing.T) {
	// Magic-byte detection when URL lacks extension and header is application/octet-stream
	ext, ct, ok := resolveAttachmentExtAndMIME("", "", "application/octet-stream", []byte("%PDF-1.7 body"))
	if !ok || ext != ".pdf" || ct != "application/pdf" {
		t.Fatalf("PDF magic detection = (%q, %q, %v)", ext, ct, ok)
	}
	pngHeader := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13}
	ext, ct, ok = resolveAttachmentExtAndMIME("", "", "", pngHeader)
	if !ok || ext != ".png" || ct != "image/png" {
		t.Fatalf("PNG magic detection = (%q, %q, %v)", ext, ct, ok)
	}

	// Bracket/brace punctuation trimming
	urls := ExtractLinearUploadURLs("[link](https://uploads.linear.app/org/a.pdf]) {https://uploads.linear.app/org/b.png}")
	want := []string{
		"https://uploads.linear.app/org/a.pdf",
		"https://uploads.linear.app/org/b.png",
	}
	if !slices.Equal(urls, want) {
		t.Fatalf("ExtractLinearUploadURLs punctuation = %v, want %v", urls, want)
	}

	// Doc dedup by URL and content + empty doc skipping
	ic := linear.IssueContext{
		Issue: linear.Issue{Identifier: "SAC-800"},
		Documents: []linear.LinearDocument{
			{Title: "", Content: "   "},
			{Title: "By URL", Content: "Body A", URL: "https://linear.app/doc/1"},
			{Title: "By URL Dup", Content: "Body A2", URL: "https://linear.app/doc/1"},
			{Title: "By Body", Content: "Same body"},
			{Title: "By Body", Content: "Same body"},
			{Title: "No Content Only Title"},
		},
	}
	docs, docFiles := collectLinearDocuments(ic, 10)
	if len(docs) != 3 || len(docFiles) != 3 {
		t.Fatalf("expected 3 deduped docs, got %d docs / %d files", len(docs), len(docFiles))
	}
	if !strings.Contains(string(docFiles["docs/no-content-only-title.md"]), "_No document content._") {
		t.Fatalf("expected empty content placeholder, got %q", string(docFiles["docs/no-content-only-title.md"]))
	}

	// Compressed bundle trim drops trailing incompressible attachment gracefully
	rng := rand.New(rand.NewPCG(7, 11))
	makeRand := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(rng.Uint32())
		}
		return b
	}
	chunk9MiB := makeRand(9 << 20)
	chunk8MiB := makeRand(8 << 20)
	chunk9MiB2 := makeRand(9 << 20) // total 26 MiB incompressible > 25 MiB compressed limit
	files := map[string][]byte{
		"SAC-800.md":            []byte("# Related\n"),
		"attachments/part1.pdf": chunk9MiB,
		"attachments/part2.pdf": chunk8MiB,
		"attachments/part3.pdf": chunk9MiB2,
	}
	downloaded := []MaterializedLinearAttachment{
		{Filename: "part1.pdf", ContentType: "application/pdf", SizeBytes: int64(len(chunk9MiB)), SourceIssue: "SAC-800"},
		{Filename: "part2.pdf", ContentType: "application/pdf", SizeBytes: int64(len(chunk8MiB)), SourceIssue: "SAC-800"},
		{Filename: "part3.pdf", ContentType: "application/pdf", SizeBytes: int64(len(chunk9MiB2)), SourceIssue: "SAC-800"},
	}
	var logged []string
	rawTarGz, kept, skipped, err := packLinearContextWithAttachmentTrim(files, downloaded, nil, func(s string) {
		logged = append(logged, s)
	})
	if err != nil {
		t.Fatalf("packLinearContextWithAttachmentTrim: %v", err)
	}
	if len(rawTarGz) == 0 || int64(len(rawTarGz)) > MaxLinearContextBundleBytes {
		t.Fatalf("unexpected packed size: %d", len(rawTarGz))
	}
	if len(kept) != 2 || len(skipped) != 1 || skipped[0].Label != "part3.pdf" {
		t.Fatalf("expected part3.pdf trimmed, got kept=%d skipped=%+v", len(kept), skipped)
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "part3.pdf") {
		t.Fatalf("expected drop warning log, got %v", logged)
	}
}

func readTarGzEntries(t *testing.T, rawB64 string) map[string][]byte {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(rawB64)
	if err != nil {
		t.Fatalf("decode b64: %v", err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	out := make(map[string][]byte)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read %s: %v", hdr.Name, err)
		}
		out[hdr.Name] = body
	}
	return out
}

func sortedKeys(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
