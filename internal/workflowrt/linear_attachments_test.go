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
	"time"

	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/workflowrt/flowtest"
)

func TestExtractLinearUploadURLs(t *testing.T) {
	text := `
See ![Mockup](https://uploads.linear.app/org/u1/Screen%20Shot.png) and [Spec PDF](https://uploads.linear.app/org/u2/spec(1).pdf).
Also bare link: https://uploads.linear.app/org/u3/data.csv, and duplicate https://uploads.linear.app/org/u1/Screen%20Shot.png.
Angle link: <https://uploads.linear.app/org/u4/diagram.svg>
Explicit port 443: https://uploads.linear.app:443/org/u5/notes.md!
Markdown bold: **https://uploads.linear.app/org/u6/bold.pdf**
Markdown italic: *https://uploads.linear.app/org/u7/italic.png* and _https://uploads.linear.app/org/u8/under.webp_
Markdown strikethrough: ~~https://uploads.linear.app/org/u9/strike.txt~~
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
		"https://uploads.linear.app/org/u6/bold.pdf",
		"https://uploads.linear.app/org/u7/italic.png",
		"https://uploads.linear.app/org/u8/under.webp",
		"https://uploads.linear.app/org/u9/strike.txt",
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
	ic.AttachmentsTruncated = true
	ic.DocumentsTruncated = true
	ic.DocumentWarnings = []string{"Giant RFC: linear: graphql response exceeds 4194304 byte limit"}
	ic.Issue.Description = strings.Join([]string{
		"Build the sync queue per [Architecture PDF](https://uploads.linear.app/org/a1/Design%20Spec.pdf).",
		"Duplicate name in another folder: https://uploads.linear.app/org/a2/Design%20Spec.pdf",
		"No-ext upload: https://uploads.linear.app/org/a3/opaque-blob",
		"Disallowed archive: https://uploads.linear.app/org/a4/archive.zip",
		"Failing download: https://uploads.linear.app/org/a5/missing.png",
		"Oversize pdf: https://uploads.linear.app/org/a6/huge.pdf",
		"Bad MIME upload: https://uploads.linear.app/org/a7/unknown-bin",
		"HTML disguised as PDF: https://uploads.linear.app/org/a8/login-error.pdf",
	}, "\n")
	ic.Comments = append(ic.Comments, linear.Comment{
		ID:   "c-img",
		Body: "Screenshot from comment: ![Error](https://uploads.linear.app/org/c1/error.png)",
	})
	ic.Attachments = []linear.IssueAttachment{
		{ID: "att-ext", Title: "Figma Flow", Subtitle: "iOS Checkout", URL: "https://www.figma.com/file/checkout"},
		{ID: "att-up", Title: "Inline Upload.csv", URL: "https://uploads.linear.app/org/att1/metrics"},
		{ID: "att-uuid", Title: "Checkout Wireframe.pdf", URL: "https://uploads.linear.app/org/550e8400-e29b-41d4-a716-446655440000.pdf"},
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
				Err: fmt.Errorf("%w (%d byte limit)", linear.ErrUploadTooLarge, MaxFirecrackerLinearContextBundleBytes),
			},
			"https://uploads.linear.app/org/a7/unknown-bin": {
				Data:        []byte{0x00, 0x01, 0x02, 0x03},
				ContentType: "application/zip",
			},
			"https://uploads.linear.app/org/a8/login-error.pdf": {
				Data:        []byte("<!DOCTYPE html><html><body>Please sign in</body></html>"),
				ContentType: "application/pdf",
			},
			"https://uploads.linear.app/org/c1/error.png": {
				Data:        []byte("\x89PNG\r\n\x1a\npng-data"),
				ContentType: "image/png",
			},
			"https://uploads.linear.app/org/att1/metrics": {
				Data:        []byte("col1,col2\n1,2\n"),
				ContentType: "text/plain",
			},
			"https://uploads.linear.app/org/550e8400-e29b-41d4-a716-446655440000.pdf": {
				Data:        []byte("%PDF-1.7 wireframe bytes"),
				ContentType: "application/pdf",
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
	// Opaque UUID basename should prefer sanitized NameHint stem ("checkout-wireframe.pdf")
	if got := string(entries["attachments/checkout-wireframe.pdf"]); got != "%PDF-1.7 wireframe bytes" {
		t.Fatalf("expected UUID attachment to use NameHint stem checkout-wireframe.pdf, got keys=%v", sortedKeys(entries))
	}
	// HTML disguised as PDF must NOT be packed into archive
	if _, exists := entries["attachments/login-error.pdf"]; exists {
		t.Fatalf("expected HTML disguised as PDF to be rejected, got %v", sortedKeys(entries))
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

	// Verify prompt index includes docs, truncation notices, warnings, attachments, read_file guidance, skipped warnings, and external links
	for _, want := range []string{
		"### Linear Documents",
		"$HATCHERY_SCRATCH_DIR/linear/docs/offline-sync-prd.md",
		"Additional Linear Documents exist beyond the fetched page limit",
		"Documents with fetch warnings:",
		"Giant RFC",
		"### Attached Files",
		"full-fidelity raw files",
		"MUST inspect them directly with `read_file`",
		"do NOT run `cat`/`strings`",
		"$HATCHERY_SCRATCH_DIR/linear/attachments/design-spec.pdf",
		"$HATCHERY_SCRATCH_DIR/linear/attachments/checkout-wireframe.pdf",
		"`application/pdf`",
		"$HATCHERY_SCRATCH_DIR/linear/attachments/testflight-crash.webp",
		"Skipped attachments (not downloaded):",
		"archive.zip",
		"unsupported file extension",
		"missing.png",
		"HTTP 404",
		"huge.pdf",
		"Firecracker transfer budget",
		"unknown-bin",
		"unsupported content type",
		"login-error.pdf",
		"does not match .pdf format",
		"Additional issue attachments exist in Linear beyond the fetched page limit",
		"### External Attachment Links (metadata only — not fetched)",
		"**Figma Flow** — iOS Checkout (from `SAC-500`) — https://www.figma.com/file/checkout",
	} {
		if !strings.Contains(state.IssueLinks, want) {
			t.Errorf("IssueLinks missing %q\nfull IssueLinks:\n%s", want, state.IssueLinks)
		}
	}
}

func TestDownloadLinearAttachments_CountTotalCapsAndAggregateDeadline(t *testing.T) {
	var candidates []linearUploadCandidate
	for i := range 23 {
		candidates = append(candidates, linearUploadCandidate{
			URL:         fmt.Sprintf("https://uploads.linear.app/org/f-%02d.png", i),
			SourceIssue: "SAC-1",
		})
	}
	validPNG := []byte("\x89PNG\r\n\x1a\npng-body")
	lin := &flowtest.FakeLinearClient{
		DownloadUploadFn: func(_ context.Context, _ string, _ int64) ([]byte, string, error) {
			return validPNG, "image/png", nil
		},
	}
	streamBudget := linearAttachmentDownloadBudget{
		MaxCount:      MaxLinearAttachmentCount,
		MaxFileBytes:  MaxLinearAttachmentFileBytes,
		MaxTotalBytes: MaxLinearAttachmentsTotalBytes,
	}
	downloaded, skipped, files := downloadLinearAttachments(context.Background(), lin, candidates, streamBudget, nil)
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
	bigPayload := append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte("P"), (9<<20)-9)...)
	bigLin := &flowtest.FakeLinearClient{
		DownloadUploadFn: func(_ context.Context, _ string, maxBytes int64) ([]byte, string, error) {
			if int64(len(bigPayload)) > maxBytes {
				return nil, "", fmt.Errorf("%w (%d byte limit)", linear.ErrUploadTooLarge, maxBytes)
			}
			return bigPayload, "application/pdf", nil
		},
	}
	bigCandidates := []linearUploadCandidate{
		{URL: "https://uploads.linear.app/org/part1.pdf", SourceIssue: "SAC-2"},
		{URL: "https://uploads.linear.app/org/part2.pdf", SourceIssue: "SAC-2"},
		{URL: "https://uploads.linear.app/org/part3.pdf", SourceIssue: "SAC-2"},
	}
	dlBig, skipBig, _ := downloadLinearAttachments(context.Background(), bigLin, bigCandidates, streamBudget, nil)
	if len(dlBig) != 2 || len(skipBig) != 1 {
		t.Fatalf("got %d downloaded / %d skipped, want 2 / 1", len(dlBig), len(skipBig))
	}
	if !strings.Contains(skipBig[0].Reason, "exceeds remaining") {
		t.Fatalf("unexpected total cap skip reason: %q", skipBig[0].Reason)
	}

	// Test aggregate download deadline skips remaining candidates cleanly without extra HTTP calls
	origTimeout := linearAttachmentsDownloadTimeout
	linearAttachmentsDownloadTimeout = 40 * time.Millisecond
	t.Cleanup(func() { linearAttachmentsDownloadTimeout = origTimeout })

	slowCalls := 0
	slowLin := &flowtest.FakeLinearClient{
		DownloadUploadFn: func(ctx context.Context, _ string, _ int64) ([]byte, string, error) {
			slowCalls++
			select {
			case <-ctx.Done():
				return nil, "", ctx.Err()
			case <-time.After(80 * time.Millisecond):
				return validPNG, "image/png", nil
			}
		},
	}
	timeoutCandidates := []linearUploadCandidate{
		{URL: "https://uploads.linear.app/org/slow1.png", SourceIssue: "SAC-3"},
		{URL: "https://uploads.linear.app/org/slow2.png", SourceIssue: "SAC-3"},
		{URL: "https://uploads.linear.app/org/slow3.png", SourceIssue: "SAC-3"},
	}
	dlSlow, skipSlow, _ := downloadLinearAttachments(context.Background(), slowLin, timeoutCandidates, streamBudget, nil)
	if len(dlSlow) != 0 || len(skipSlow) != 3 {
		t.Fatalf("expected all 3 skipped on timeout, got dl=%d skip=%d", len(dlSlow), len(skipSlow))
	}
	if slowCalls != 1 {
		t.Fatalf("expected only 1 HTTP attempt before aggregate deadline aborted loop, got %d", slowCalls)
	}
	for _, s := range skipSlow {
		if !strings.Contains(s.Reason, "download time budget exceeded") {
			t.Errorf("unexpected timeout skip reason: %q", s.Reason)
		}
	}
}

type fakeStreamPublisherSandbox struct {
	flowtest.FakeSandboxRunner
}

var _ MacStreamBundlePublisher = (*fakeStreamPublisherSandbox)(nil)

func (f *fakeStreamPublisherSandbox) SupportsStreamBundles(string) bool { return true }
func (f *fakeStreamPublisherSandbox) PublishStreamBundle(_ context.Context, kind, targetDir string, _ []byte, maxBytes int64) (microvm.StreamBundle, error) {
	return microvm.StreamBundle{Kind: kind, Topic: "ios:bundle:linear:12345678", TargetDir: targetDir, MaxBytes: maxBytes}, nil
}

func TestApplyLinearIssueContext_FirecrackerAndInlineBudgets(t *testing.T) {
	// 1. Firecracker budget (3 MiB): 4 MiB PDF is gracefully skipped with clear Firecracker budget reason,
	// while a small 100 KiB PDF succeeds and stays well within chunk limits.
	smallPDF := append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte("S"), 1024)...)
	fourMiBPDF := append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte("L"), (4<<20)-9)...)
	ic := linear.IssueContext{
		Issue: linear.Issue{
			Identifier:  "SAC-900",
			Title:       "Budget test",
			Description: "Small: https://uploads.linear.app/org/small.pdf\nLarge: https://uploads.linear.app/org/four-mib.pdf",
		},
	}
	lin := &flowtest.FakeLinearClient{
		Uploads: map[string]flowtest.FakeLinearUpload{
			"https://uploads.linear.app/org/small.pdf":    {Data: smallPDF, ContentType: "application/pdf"},
			"https://uploads.linear.app/org/four-mib.pdf": {Data: fourMiBPDF, ContentType: "application/pdf"},
		},
	}

	trajDir := t.TempDir()
	var fcState DevFlowState
	fcRT := Runtime{Sandbox: &flowtest.FakeSandboxRunner{}, Linear: lin, TrajectoryDir: trajDir}
	if err := ApplyLinearIssueContext(context.Background(), fcRT, &fcState, ic); err != nil {
		t.Fatalf("ApplyLinearIssueContext (Firecracker): %v", err)
	}
	if !strings.Contains(fcState.IssueLinks, "$HATCHERY_SCRATCH_DIR/linear/attachments/small.pdf") {
		t.Fatalf("expected small.pdf hydrated on Firecracker, got:\n%s", fcState.IssueLinks)
	}
	if !strings.Contains(fcState.IssueLinks, "four-mib.pdf") || !strings.Contains(fcState.IssueLinks, "Firecracker transfer budget") {
		t.Fatalf("expected four-mib.pdf skipped with Firecracker transfer budget warning, got:\n%s", fcState.IssueLinks)
	}

	// 2. Stream-capable macOS sandbox gets the full 25 MiB stream budget and downloads the 4 MiB PDF cleanly.
	var macState DevFlowState
	macRT := Runtime{Sandbox: &fakeStreamPublisherSandbox{}, Linear: lin, TrajectoryDir: trajDir}
	if err := ApplyLinearIssueContext(context.Background(), macRT, &macState, ic); err != nil {
		t.Fatalf("ApplyLinearIssueContext (macOS stream): %v", err)
	}
	if !strings.Contains(macState.IssueLinks, "$HATCHERY_SCRATCH_DIR/linear/attachments/four-mib.pdf") {
		t.Fatalf("expected four-mib.pdf hydrated on stream-capable sandbox, got:\n%s", macState.IssueLinks)
	}

	// 3. Empty TrajectoryDir caps inline DevFlowState.LinearContextBundleB64 at 1 MiB raw (~1.33 MiB b64).
	twoMiBPDF := append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte("I"), (2<<20)-9)...)
	inlineIC := linear.IssueContext{
		Issue: linear.Issue{
			Identifier:  "SAC-901",
			Title:       "Inline budget test",
			Description: "Small: https://uploads.linear.app/org/small.pdf\nMedium: https://uploads.linear.app/org/two-mib.pdf",
		},
	}
	lin.Uploads["https://uploads.linear.app/org/two-mib.pdf"] = flowtest.FakeLinearUpload{Data: twoMiBPDF, ContentType: "application/pdf"}
	var inlineState DevFlowState
	inlineRT := Runtime{Sandbox: &flowtest.FakeSandboxRunner{}, Linear: lin, TrajectoryDir: ""}
	if err := ApplyLinearIssueContext(context.Background(), inlineRT, &inlineState, inlineIC); err != nil {
		t.Fatalf("ApplyLinearIssueContext (empty TrajectoryDir): %v", err)
	}
	if !strings.Contains(inlineState.IssueLinks, "inline Hatchet state budget") {
		t.Fatalf("expected two-mib.pdf skipped under inline Hatchet state budget, got:\n%s", inlineState.IssueLinks)
	}
	if exactBase64DecodedLen(inlineState.LinearContextBundleB64) > MaxInlineLinearContextBundleBytes {
		t.Fatalf("inline bundle exceeded %d bytes", MaxInlineLinearContextBundleBytes)
	}

	// 4. runMaterializeLinearContextSteps fails closed BEFORE booting any VMs when given > MaxFirecrackerLinearContextBundleBytes.
	rng := rand.New(rand.NewPCG(19, 23))
	oversizeRand := make([]byte, MaxFirecrackerLinearContextBundleBytes+(256<<10))
	for i := range oversizeRand {
		oversizeRand[i] = byte(rng.Uint32())
	}
	oversizeTar, err := PackLinearContextBundleBytes(map[string][]byte{"attachments/huge.pdf": oversizeRand})
	if err != nil {
		t.Fatalf("PackLinearContextBundleBytes: %v", err)
	}
	fcSandbox := &flowtest.FakeSandboxRunner{}
	err = runMaterializeLinearContextSteps(
		newFakeHatchetContext(context.Background(), "run-fc-guard"),
		Runtime{Sandbox: fcSandbox},
		&DevFlowState{WorkspaceJobID: "ws-1"},
		base64.StdEncoding.EncodeToString(oversizeTar),
		false,
		"",
	)
	if err == nil || !strings.Contains(err.Error(), "Firecracker transfer budget") {
		t.Fatalf("expected Firecracker transfer budget guard error, got: %v", err)
	}
	if len(fcSandbox.Calls) != 0 {
		t.Fatalf("expected 0 sandbox calls when chunked bundle exceeds Firecracker budget, got %d", len(fcSandbox.Calls))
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

	// Binary magic cross-check rejects spoofed HTML bodies for PDF/images while accepting valid magic headers
	for _, tc := range []struct {
		ext  string
		data []byte
		want bool
	}{
		{".pdf", []byte("%PDF-1.4\n"), true},
		{".pdf", []byte("<html>nope</html>"), false},
		{".png", pngHeader, true},
		{".png", []byte("not-a-png"), false},
		{".jpg", []byte{0xff, 0xd8, 0xff, 0xe0}, true},
		{".jpeg", []byte("not-a-jpg"), false},
		{".gif", []byte("GIF89a..."), true},
		{".gif", []byte("not-a-gif"), false},
		{".webp", []byte("RIFF1234WEBP"), true},
		{".webp", []byte("RIFF1234WAVE"), false},
		{".txt", []byte("plain text"), true},
	} {
		if got := matchesExpectedBinaryMagic(tc.ext, tc.data); got != tc.want {
			t.Errorf("matchesExpectedBinaryMagic(%q, %q) = %v, want %v", tc.ext, string(tc.data), got, tc.want)
		}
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

	// Compressed bundle trim drops trailing incompressible attachment gracefully under custom budget
	rng := rand.New(rand.NewPCG(7, 11))
	makeRand := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(rng.Uint32())
		}
		return b
	}
	chunk1 := makeRand(1400 << 10)
	chunk2 := makeRand(1400 << 10)
	chunk3 := makeRand(1400 << 10) // total ~4.2 MiB incompressible > 3 MiB Firecracker budget
	files := map[string][]byte{
		"SAC-800.md":            []byte("# Related\n"),
		"attachments/part1.pdf": chunk1,
		"attachments/part2.pdf": chunk2,
		"attachments/part3.pdf": chunk3,
	}
	downloaded := []MaterializedLinearAttachment{
		{Filename: "part1.pdf", ContentType: "application/pdf", SizeBytes: int64(len(chunk1)), SourceIssue: "SAC-800"},
		{Filename: "part2.pdf", ContentType: "application/pdf", SizeBytes: int64(len(chunk2)), SourceIssue: "SAC-800"},
		{Filename: "part3.pdf", ContentType: "application/pdf", SizeBytes: int64(len(chunk3)), SourceIssue: "SAC-800"},
	}
	var logged []string
	rawTarGz, kept, skipped, err := packLinearContextWithAttachmentTrim(files, downloaded, nil, MaxFirecrackerLinearContextBundleBytes, "Firecracker transfer budget (3.0 MiB)", func(s string) {
		logged = append(logged, s)
	})
	if err != nil {
		t.Fatalf("packLinearContextWithAttachmentTrim: %v", err)
	}
	if len(rawTarGz) == 0 || int64(len(rawTarGz)) > MaxFirecrackerLinearContextBundleBytes {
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
