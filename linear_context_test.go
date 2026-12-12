package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/prompts"
)

func sampleLinearIssueContext() linear.IssueContext {
	return linear.IssueContext{
		Issue: linear.Issue{
			ID:          "iss-500",
			Identifier:  "SAC-500",
			Title:       "Implement offline sync queue",
			Description: "Build durable offline queue for mutations.",
			URL:         "https://linear.app/team/issue/SAC-500",
		},
		Comments: []linear.Comment{
			{
				ID:        "c-1",
				Body:      "Make sure retries use exponential backoff.\nCap at 5 attempts.",
				CreatedAt: "2026-12-11T10:30:00Z",
				User:      &linear.Actor{ID: "u-1", Name: "Sachin"},
			},
			{
				ID:        "c-2",
				Body:      "   ",
				CreatedAt: "2026-12-11T11:00:00Z",
				User:      &linear.Actor{ID: "u-1", Name: "Sachin"},
			},
			{
				ID:        "c-3",
				Body:      "Confirmed schema migration landed.",
				CreatedAt: "2026-12-12T07:15:00Z",
				BotActor:  &linear.Actor{ID: "b-1", Name: "Hatchery"},
			},
		},
		Epic: &linear.RelatedIssue{
			ID:           "iss-400",
			Identifier:   "SAC-400",
			Title:        "Offline-First Sync Engine",
			Description:  "Top-level architecture for offline sync across iOS and backend.",
			URL:          "https://linear.app/team/issue/SAC-400",
			State:        linear.WorkflowState{Name: "In Progress"},
			Labels:       []linear.IssueLabel{{Name: "Epic"}, {Name: "Sync"}},
			RelationKind: linear.RelationEpic,
			Comments: []linear.Comment{
				{ID: "ec-1", Body: "Prefer SQLite WAL journal mode.", CreatedAt: "2026-12-10T09:00:00Z", User: &linear.Actor{Name: "Sachin"}},
			},
		},
		Parent: &linear.RelatedIssue{
			ID:           "iss-490",
			Identifier:   "SAC-490",
			Title:        "Mutation Queue Feature",
			Description:  "Parent feature covering queue persistence and replay.",
			URL:          "https://linear.app/team/issue/SAC-490",
			State:        linear.WorkflowState{Name: "In Progress"},
			RelationKind: linear.RelationParent,
		},
		Related: []linear.RelatedIssue{
			{
				ID:           "iss-498",
				Identifier:   "SAC-498",
				Title:        "Define mutation schema",
				Description:  "Schema tables and indices.",
				URL:          "https://linear.app/team/issue/SAC-498",
				State:        linear.WorkflowState{Name: "Done"},
				RelationKind: linear.RelationBlockedBy,
			},
			{
				ID:           "iss-502",
				Identifier:   "SAC-502",
				Title:        "Sync status indicator UI",
				Description:  "Display pending count in toolbar once queue exists.",
				URL:          "https://linear.app/team/issue/SAC-502",
				State:        linear.WorkflowState{Name: "Todo"},
				RelationKind: linear.RelationBlocks,
			},
			{
				ID:           "iss-505",
				Identifier:   "SAC-505",
				Title:        "Sync telemetry counters",
				Description:  "",
				URL:          "https://linear.app/team/issue/SAC-505",
				State:        linear.WorkflowState{Name: "Backlog"},
				RelationKind: linear.RelationRelated,
			},
		},
	}
}

func TestFormatLinearComments_AndTruncation(t *testing.T) {
	ic := sampleLinearIssueContext()
	got := formatLinearComments(ic.Comments, maxIssueCommentsBytes)
	if !strings.Contains(got, "- **Sachin** (2026-12-11 10:30 UTC):") {
		t.Fatalf("missing human comment header: %s", got)
	}
	if !strings.Contains(got, "  Make sure retries use exponential backoff.\n  Cap at 5 attempts.") {
		t.Fatalf("missing indented multiline comment body: %s", got)
	}
	if !strings.Contains(got, "- **Hatchery (bot)** (2026-12-12 07:15 UTC):") {
		t.Fatalf("missing bot comment header: %s", got)
	}

	// Unknown author & raw non-RFC3339 timestamp fallback
	unknown := formatLinearComments([]linear.Comment{{Body: "Note", CreatedAt: "yesterday"}}, 0)
	if !strings.Contains(unknown, "- **Unknown** (yesterday):") {
		t.Fatalf("unexpected unknown author format: %s", unknown)
	}

	// Empty comments produce empty string
	if empty := formatLinearComments([]linear.Comment{{Body: "  \n\t "}}, maxIssueCommentsBytes); empty != "" {
		t.Fatalf("expected empty string, got %q", empty)
	}

	// Budget truncation keeps most recent comments
	many := []linear.Comment{
		{Body: "OLDEST_COMMENT_" + strings.Repeat("a", 80), User: &linear.Actor{Name: "Alice"}},
		{Body: "MIDDLE_COMMENT_" + strings.Repeat("b", 80), User: &linear.Actor{Name: "Bob"}},
		{Body: "NEWEST_COMMENT", User: &linear.Actor{Name: "Carol"}},
	}
	capped := formatLinearComments(many, 160)
	if !strings.Contains(capped, "earlier comments omitted") {
		t.Fatalf("expected omission notice, got: %s", capped)
	}
	if !strings.Contains(capped, "NEWEST_COMMENT") {
		t.Fatalf("expected newest comment to be retained, got: %s", capped)
	}
	if strings.Contains(capped, "OLDEST_COMMENT") {
		t.Fatalf("expected oldest comment to be dropped, got: %s", capped)
	}
}

func TestFormatLinearRelatedLinks_AndFiles(t *testing.T) {
	ic := sampleLinearIssueContext()
	links := formatLinearRelatedLinks(ic)
	for _, want := range []string{
		".hatchery/linear/<ID>.md",
		"**Epic:** `SAC-400` — Offline-First Sync Engine (`In Progress`) — `.hatchery/linear/SAC-400.md`",
		"**Parent:** `SAC-490` — Mutation Queue Feature (`In Progress`) — `.hatchery/linear/SAC-490.md`",
		"**Blocked by (prerequisite):** `SAC-498` — Define mutation schema (`Done`) — `.hatchery/linear/SAC-498.md`",
		"**Blocks (unblocked when this issue is done):** `SAC-502` — Sync status indicator UI (`Todo`) — `.hatchery/linear/SAC-502.md`",
		"**Related:** `SAC-505` — Sync telemetry counters (`Backlog`) — `.hatchery/linear/SAC-505.md`",
	} {
		if !strings.Contains(links, want) {
			t.Errorf("links missing %q\nfull output:\n%s", want, links)
		}
	}

	// Single parent without Epic renders as "Parent / Epic"
	singleParent := linear.IssueContext{
		Parent: &linear.RelatedIssue{Identifier: "SAC-10", Title: "Top Issue", State: linear.WorkflowState{Name: "In Progress"}},
	}
	if got := formatLinearRelatedLinks(singleParent); !strings.Contains(got, "**Parent / Epic:** `SAC-10`") {
		t.Fatalf("expected Parent / Epic label, got: %s", got)
	}

	// Build markdown files and verify merged relationships & contents
	ic.Related = append(ic.Related, linear.RelatedIssue{
		Identifier:   "SAC-490",
		Title:        "Mutation Queue Feature",
		RelationKind: linear.RelationRelated,
	})
	files := buildLinearContextFiles(ic)
	if len(files) != 5 {
		t.Fatalf("expected 5 unique markdown files, got %d", len(files))
	}
	epicMD := string(files["SAC-400.md"])
	for _, want := range []string{
		"# SAC-400: Offline-First Sync Engine",
		"- **Relationship:** Epic",
		"- **Labels:** Epic, Sync",
		"Prefer SQLite WAL journal mode.",
	} {
		if !strings.Contains(epicMD, want) {
			t.Errorf("SAC-400.md missing %q:\n%s", want, epicMD)
		}
	}
	parentMD := string(files["SAC-490.md"])
	if !strings.Contains(parentMD, "- **Relationship:** Parent, Related") {
		t.Errorf("expected merged relationships in SAC-490.md:\n%s", parentMD)
	}
	relatedMD := string(files["SAC-505.md"])
	if !strings.Contains(relatedMD, "_No description provided._") {
		t.Errorf("expected empty description placeholder in SAC-505.md:\n%s", relatedMD)
	}
}

func TestLinearContextBundle_PackSaveLoadValidate(t *testing.T) {
	ic := sampleLinearIssueContext()
	files := buildLinearContextFiles(ic)
	raw, err := packLinearContextBundleBytes(files)
	if err != nil {
		t.Fatalf("packLinearContextBundleBytes: %v", err)
	}

	trajDir := t.TempDir()
	key, err := saveLinearContextBundleFile(trajDir, raw)
	if err != nil {
		t.Fatalf("saveLinearContextBundleFile: %v", err)
	}
	if !isValidApprovedDesignBundleKey(key) {
		t.Fatalf("unexpected bundle key: %q", key)
	}

	b64, err := loadLinearContextBundleB64(trajDir, devFlowState{LinearContextBundleKey: key})
	if err != nil {
		t.Fatalf("loadLinearContextBundleB64: %v", err)
	}
	if err := validateLinearContextArchive(b64); err != nil {
		t.Fatalf("validateLinearContextArchive: %v", err)
	}

	// Verify archive contents decode cleanly
	decoded, _ := base64.StdEncoding.DecodeString(b64)
	gz, err := gzip.NewReader(bytes.NewReader(decoded))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	var names []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		names = append(names, hdr.Name)
	}
	if !slices.Contains(names, "SAC-400.md") || !slices.Contains(names, "SAC-502.md") {
		t.Fatalf("unexpected archive files: %v", names)
	}

	// Corrupted bundle file fails SHA-256 verification
	corruptPath := filepath.Join(trajDir, linearContextBundlesSubdir, key+".tar.gz")
	if err := os.WriteFile(corruptPath, []byte("corrupt"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	if _, err := loadLinearContextBundleB64(trajDir, devFlowState{LinearContextBundleKey: key}); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch error, got: %v", err)
	}

	// Invalid key fails validation
	if _, err := loadLinearContextBundleB64(trajDir, devFlowState{LinearContextBundleKey: "../escape"}); err == nil {
		t.Fatal("expected error for invalid key")
	}

	// Unsafe archive entry fails validation
	var badBuf bytes.Buffer
	badGz := gzip.NewWriter(&badBuf)
	badTar := tar.NewWriter(badGz)
	_ = badTar.WriteHeader(&tar.Header{Name: "../evil.md", Mode: 0o644, Size: 2})
	_, _ = badTar.Write([]byte("hi"))
	_ = badTar.Close()
	_ = badGz.Close()
	if err := validateLinearContextArchive(base64.StdEncoding.EncodeToString(badBuf.Bytes())); err == nil {
		t.Fatal("expected unsafe path validation error")
	}
}

func TestHandleIntake_HydratesCommentsAndMaterializesLinearContext(t *testing.T) {
	ic := sampleLinearIssueContext()
	lin := &fakeLinearClient{issueContext: &ic}
	sandbox := &fakeSandboxRunner{}
	trajDir := t.TempDir()
	rt := devFlowRuntime{
		sandbox:       sandbox,
		linear:        lin,
		prompts:       mustTestPrompts(t),
		trajectoryDir: trajDir,
	}

	in := devFlowInput{
		IssueID:    "SAC-500",
		Title:      "Placeholder",
		Repo:       "sachin/demo",
		GitRemote:  "https://git.local/sachin/demo.git",
		BaseBranch: "main",
	}
	state, err := handleIntake(newFakeHatchetContext(context.Background(), "run-linear-context"), in, rt)
	if err != nil {
		t.Fatalf("handleIntake: %v", err)
	}

	if state.Title != "Implement offline sync queue" {
		t.Fatalf("expected hydrated title, got %q", state.Title)
	}
	if !strings.Contains(state.IssueComments, "exponential backoff") || !strings.Contains(state.IssueComments, "Hatchery (bot)") {
		t.Fatalf("expected own issue comments on state, got %q", state.IssueComments)
	}
	if !strings.Contains(state.IssueLinks, "SAC-400") || !strings.Contains(state.IssueLinks, "SAC-502") || !strings.Contains(state.IssueLinks, ".hatchery/linear/SAC-400.md") {
		t.Fatalf("expected related links on state, got %q", state.IssueLinks)
	}
	if !state.HasLinearContextFiles || state.LinearContextBundleKey == "" || state.LinearContextBundleB64 != "" {
		t.Fatalf("expected out-of-band linear context key, got has=%v key=%q b64len=%d", state.HasLinearContextFiles, state.LinearContextBundleKey, len(state.LinearContextBundleB64))
	}
	if !slices.Contains(state.Trace, linearContextMaterializedTrace) {
		t.Fatalf("expected %q in trace, got %v", linearContextMaterializedTrace, state.Trace)
	}

	// Verify sandbox ran intake clone followed by materialize-linear-context
	if len(sandbox.calls) != 2 || sandbox.calls[0].stage != "intake" || sandbox.calls[1].stage != "materialize-linear-context" {
		t.Fatalf("expected [intake, materialize-linear-context], got %+v", sandbox.calls)
	}
	if !strings.Contains(sandbox.calls[1].req.Command, ".hatchery/linear") {
		t.Fatalf("expected materialize command to target .hatchery/linear, got: %s", sandbox.calls[1].req.Command)
	}

	// Verify proposer prompt includes comments + links
	rendered, err := rt.renderPrompt(prompts.Proposer, state.proposerPromptData(""))
	if err != nil {
		t.Fatalf("render proposer prompt: %v", err)
	}
	for _, want := range []string{"Issue comments:", "exponential backoff", "Related Linear issues:", ".hatchery/linear/SAC-400.md", "Blocks (unblocked when this issue is done)"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("proposer prompt missing %q\n%s", want, rendered)
		}
	}
}

func TestHandleBugIntake_HydratesAndMaterializesLinearContext(t *testing.T) {
	ic := sampleLinearIssueContext()
	lin := &fakeLinearClient{issueContext: &ic}
	sandbox := &fakeSandboxRunner{}
	trajDir := t.TempDir()
	rt := devFlowRuntime{
		sandbox:       sandbox,
		linear:        lin,
		prompts:       mustTestPrompts(t),
		trajectoryDir: trajDir,
	}

	in := devFlowInput{
		IssueID:    "SAC-500",
		Repo:       "sachin/demo",
		GitRemote:  "https://git.local/sachin/demo.git",
		BaseBranch: "main",
	}
	state, err := handleBugIntake(newFakeHatchetContext(context.Background(), "run-linear-context"), in, rt)
	if err != nil {
		t.Fatalf("handleBugIntake: %v", err)
	}
	if !strings.Contains(state.IssueComments, "exponential backoff") {
		t.Fatalf("expected bug state to carry issue comments, got %q", state.IssueComments)
	}
	if !strings.Contains(state.IssueLinks, ".hatchery/linear/SAC-498.md") {
		t.Fatalf("expected bug state to carry related links, got %q", state.IssueLinks)
	}
	if !slices.Contains(state.Trace, linearContextMaterializedTrace) {
		t.Fatalf("expected %q in bug trace, got %v", linearContextMaterializedTrace, state.Trace)
	}

	// Verify bug clone & push commands exclude .hatchery
	if !strings.Contains(sandbox.calls[0].req.Command, ".hatchery/") {
		t.Fatalf("expected bug clone command to exclude .hatchery/, got: %s", sandbox.calls[0].req.Command)
	}
	if pushCmd := buildBugOpenPRPushCommand("hatchery/fix-sac-500", "main", "SAC-500", "Fix"); !strings.Contains(pushCmd, ":!.hatchery") {
		t.Fatalf("expected bug open PR push command to exclude .hatchery, got: %s", pushCmd)
	}
	if revPushCmd := buildBugReviewFixPushCommand("hatchery/fix-sac-500", "SAC-500", 1); !strings.Contains(revPushCmd, ":!.hatchery") {
		t.Fatalf("expected bug review fix push command to exclude .hatchery, got: %s", revPushCmd)
	}

	// Verify bug reproducer prompt includes comments and links
	reproPrompt, err := rt.renderPrompt(prompts.BugReproducer, state.bugReproducerPromptData(""))
	if err != nil {
		t.Fatalf("render bug_reproducer prompt: %v", err)
	}
	if !strings.Contains(reproPrompt, "Issue comments:") || !strings.Contains(reproPrompt, "Related Linear issues:") {
		t.Fatalf("bug_reproducer prompt missing enriched linear context:\n%s", reproPrompt)
	}
}

func TestMaterializeLinearContextBundle_ChunkedAndMacOS(t *testing.T) {
	// Create an incompressible bundle whose base64 exceeds 2 * 96 KiB to exercise start, append, and finish chunks.
	rng := rand.New(rand.NewPCG(42, 99))
	bigFiles := make(map[string][]byte, 3)
	for i := range 3 {
		rawBytes := make([]byte, 64*1024)
		for j := range rawBytes {
			rawBytes[j] = byte(rng.Uint32())
		}
		encoded := []byte(base64.StdEncoding.EncodeToString(rawBytes))
		bigFiles[linearIssueContextFilename(linear.RelatedIssue{Identifier: "SAC-" + string(rune('A'+i))})] = encoded
	}
	raw, err := packLinearContextBundleBytes(bigFiles)
	if err != nil {
		t.Fatalf("packLinearContextBundleBytes: %v", err)
	}
	b64 := base64.StdEncoding.EncodeToString(raw)
	if len(b64) <= maxMaterializeDesignChunkB64Bytes {
		t.Fatalf("expected > %d b64 bytes to trigger chunking, got %d", maxMaterializeDesignChunkB64Bytes, len(b64))
	}

	macSandbox := &fakeSandboxRunner{}
	rt := devFlowRuntime{sandbox: macSandbox}
	state := devFlowState{
		CodeRunner:             "macos",
		CodeWorkspaceJobID:     "mac-checkout-1",
		HasLinearContextFiles:  true,
		LinearContextBundleB64: b64,
	}

	if err := materializeLinearContextBundle(newFakeHatchetContext(context.Background(), "run-linear-context"), rt, &state, true, linearContextMacOSMaterialized, ""); err != nil {
		t.Fatalf("materializeLinearContextBundle: %v", err)
	}
	if len(macSandbox.calls) < 2 {
		t.Fatalf("expected multi-chunk materialization, got %d call(s)", len(macSandbox.calls))
	}
	if !strings.Contains(macSandbox.calls[0].req.Command, linearContextPartFile) {
		t.Fatalf("expected start chunk command to write %s", linearContextPartFile)
	}
	lastCmd := macSandbox.calls[len(macSandbox.calls)-1].req.Command
	if !strings.Contains(lastCmd, "tar -xzf") {
		t.Fatalf("expected finish chunk command to unpack tar archive, got: %s", lastCmd)
	}
	if state.LinearContextBundleB64 != "" {
		t.Fatalf("expected inline b64 cleared after macOS materialization")
	}
	if !slices.Contains(state.Trace, linearContextMacOSMaterialized) {
		t.Fatalf("expected %q in trace, got %v", linearContextMacOSMaterialized, state.Trace)
	}

	// Second call is an idempotent no-op
	prevCalls := len(macSandbox.calls)
	if err := materializeLinearContextBundle(newFakeHatchetContext(context.Background(), "run-linear-context"), rt, &state, true, linearContextMacOSMaterialized, ""); err != nil {
		t.Fatalf("second materializeLinearContextBundle: %v", err)
	}
	if len(macSandbox.calls) != prevCalls {
		t.Fatalf("expected idempotent no-op on second call")
	}
}

func TestFetchLinearIssueContext_FallbackToGetIssue(t *testing.T) {
	minimal := minimalGetIssueOnly{issue: linear.Issue{Identifier: "SAC-9", Title: "Fallback", Description: "Desc"}}
	ic, err := fetchLinearIssueContext(context.Background(), minimal, "SAC-9")
	if err != nil {
		t.Fatalf("fetchLinearIssueContext fallback: %v", err)
	}
	if ic.Issue.Identifier != "SAC-9" || ic.Issue.Title != "Fallback" {
		t.Fatalf("unexpected fallback context: %+v", ic)
	}
}

type minimalGetIssueOnly struct {
	issue linear.Issue
}

func (m minimalGetIssueOnly) GetIssue(_ context.Context, _ string) (linear.Issue, error) {
	return m.issue, nil
}
func (m minimalGetIssueOnly) MoveAndComment(_ context.Context, _, _ string, _ linear.CommentInput) error {
	return nil
}
func (m minimalGetIssueOnly) ListProjectIssues(_ context.Context, _ linear.ListProjectIssuesFilter) ([]linear.Issue, error) {
	return nil, nil
}
func (m minimalGetIssueOnly) ListIssueComments(_ context.Context, _ string) ([]linear.Comment, error) {
	return nil, nil
}
func (m minimalGetIssueOnly) ResolveProjectTarget(_ context.Context, _ string) (linear.ProjectTarget, error) {
	return linear.ProjectTarget{}, nil
}
func (m minimalGetIssueOnly) EnsureTeamWorkflowState(_ context.Context, _, _, _ string) (linear.WorkflowState, error) {
	return linear.WorkflowState{}, nil
}
func (m minimalGetIssueOnly) CreateIssue(_ context.Context, _ linear.CreateIssueInput) (linear.Issue, error) {
	return linear.Issue{}, nil
}

// Verify microvm import stays referenced when checking ResumeFrom chaining.
var _ = microvm.Request{}
