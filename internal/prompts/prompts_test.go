package prompts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func TestNewDirRenderer_RepoTemplates(t *testing.T) {
	promptsDir := filepath.Join("..", "..", "prompts")
	r, err := NewDirRenderer(promptsDir)
	if err != nil {
		t.Fatalf("NewDirRenderer(%q) failed: %v", promptsDir, err)
	}

	if got := len(AllNames()); got != 14 {
		t.Fatalf("len(AllNames()) = %d, want 14", got)
	}

	t.Run("proposer & proposal_reviewer", func(t *testing.T) {
		out, err := r.Render(Proposer, ProposerData{
			IssueID:          "SAC-1",
			Title:            "Add widget",
			IssueDescription: "Build a widget",
			Repo:             "sachin/hatchery-test",
			BaseBranch:       "main",
			ProposalBranch:   "hatchery/sac-1-proposal",
			ChangeID:         "sac-1",
			ChangeDir:        "openspec/changes/sac-1",
			Feedback:         "Add rollback note",
		})
		if err != nil {
			t.Fatalf("Render(Proposer) error: %v", err)
		}
		for _, want := range []string{
			"Hatchery OpenSpec Proposer for issue SAC-1: Add widget.",
			"openspec/changes/sac-1/proposal.md",
			"Feedback to address:\nAdd rollback note",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("proposer prompt missing %q\ngot:\n%s", want, out)
			}
		}

		rev, err := r.Render(ProposalReviewer, ProposalReviewerData{
			IssueID:    "SAC-1",
			Title:      "Add widget",
			BaseBranch: "main",
			ChangeID:   "sac-1",
			ChangeDir:  "openspec/changes/sac-1",
		})
		if err != nil || !strings.Contains(rev, `verdict "approve" or "revise"`) {
			t.Fatalf("ProposalReviewer = (%q, %v)", rev, err)
		}
	})

	t.Run("designer & design_reviewer", func(t *testing.T) {
		out, err := r.Render(Designer, DesignerData{
			IssueID:      "SAC-1",
			Title:        "Add widget",
			Repo:         "sachin/hatchery-test",
			BaseBranch:   "main",
			DesignBranch: "hatchery/sac-1-design",
			ChangeID:     "sac-1",
			ChangeDir:    "openspec/changes/sac-1",
			Feedback:     "Cite architecture.md",
		})
		if err != nil || !strings.Contains(out, "architecture.md") || !strings.Contains(out, "openspec/changes/sac-1/design.md") {
			t.Fatalf("Designer = (%q, %v)", out, err)
		}

		rev, err := r.Render(DesignReviewer, DesignReviewerData{
			IssueID:    "SAC-1",
			Title:      "Add widget",
			BaseBranch: "main",
			ChangeID:   "sac-1",
			ChangeDir:  "openspec/changes/sac-1",
		})
		if err != nil || !strings.Contains(rev, "design.md") {
			t.Fatalf("DesignReviewer = (%q, %v)", rev, err)
		}
	})

	t.Run("spec_tasks & spec_tasks_reviewer", func(t *testing.T) {
		out, err := r.Render(SpecTasks, SpecTasksData{
			IssueID:    "SAC-1",
			Title:      "Add widget",
			Repo:       "sachin/hatchery-test",
			BaseBranch: "main",
			ChangeID:   "sac-1",
			ChangeDir:  "openspec/changes/sac-1",
		})
		if err != nil || !strings.Contains(out, "tasks.md") || !strings.Contains(out, "openspec validate sac-1 --strict") {
			t.Fatalf("SpecTasks = (%q, %v)", out, err)
		}

		rev, err := r.Render(SpecTasksReviewer, SpecTasksReviewerData{
			IssueID:    "SAC-1",
			Title:      "Add widget",
			BaseBranch: "main",
			ChangeID:   "sac-1",
			ChangeDir:  "openspec/changes/sac-1",
		})
		if err != nil || !strings.Contains(rev, "tasks.md") {
			t.Fatalf("SpecTasksReviewer = (%q, %v)", rev, err)
		}
	})

	t.Run("implementer, review triad & archiver", func(t *testing.T) {
		impl, err := r.Render(Implementer, ImplementerData{
			IssueID:       "SAC-1",
			Title:         "Add widget",
			ChangeID:      "sac-1",
			ChangeDir:     "openspec/changes/sac-1",
			Feedback:      "Fix nil check",
			VerifyCommand: "make check",
			Branch:        "hatchery/sac-1",
			BaseBranch:    "main",
		})
		if err != nil || !strings.Contains(impl, "apply-change") || !strings.Contains(impl, "`make check`") {
			t.Fatalf("Implementer = (%q, %v)", impl, err)
		}

		ver, err := r.Render(OpenSpecVerifier, OpenSpecVerifierData{
			IssueID:    "SAC-1",
			Title:      "Add widget",
			ChangeID:   "sac-1",
			ChangeDir:  "openspec/changes/sac-1",
			Branch:     "hatchery/sac-1",
			BaseBranch: "main",
		})
		if err != nil || !strings.Contains(ver, "verify-change") {
			t.Fatalf("OpenSpecVerifier = (%q, %v)", ver, err)
		}

		codeRev, err := r.Render(CodeReviewer, CodeReviewerData{
			IssueID:    "SAC-1",
			Title:      "Add widget",
			ChangeID:   "sac-1",
			ChangeDir:  "openspec/changes/sac-1",
			Branch:     "hatchery/sac-1",
			BaseBranch: "main",
		})
		if err != nil || !strings.Contains(codeRev, "git diff main...HEAD") {
			t.Fatalf("CodeReviewer = (%q, %v)", codeRev, err)
		}

		secRev, err := r.Render(SecurityReviewer, SecurityReviewerData{
			IssueID:    "SAC-1",
			Title:      "Add widget",
			ChangeID:   "sac-1",
			ChangeDir:  "openspec/changes/sac-1",
			Branch:     "hatchery/sac-1",
			BaseBranch: "main",
		})
		if err != nil || !strings.Contains(secRev, "SAST") {
			t.Fatalf("SecurityReviewer = (%q, %v)", secRev, err)
		}

		arch, err := r.Render(Archiver, ArchiverData{
			IssueID:    "SAC-1",
			Title:      "Add widget",
			Repo:       "sachin/hatchery-test",
			PRURL:      "https://git.local/pr/42",
			ChangeID:   "sac-1",
			ChangeDir:  "openspec/changes/sac-1",
			BaseBranch: "main",
		})
		if err != nil || !strings.Contains(arch, "openspec archive sac-1 --yes") || !strings.Contains(arch, "https://git.local/pr/42") {
			t.Fatalf("Archiver = (%q, %v)", arch, err)
		}
	})

	t.Run("ci_fixer, pr_feedback & concluder", func(t *testing.T) {
		longLogs := strings.Repeat("x", 17000)
		ciOut, err := r.Render(CIFixer, CIFixerData{
			IssueID:       "SAC-1",
			Title:         "Add widget",
			ChangeID:      "sac-1",
			ChangeDir:     "openspec/changes/sac-1",
			Branch:        "hatchery/sac-1",
			BaseBranch:    "main",
			HeadSHA:       "abc123",
			FailingLogs:   longLogs,
			HumanGuidance: "check timeout",
		})
		if err != nil || !strings.Contains(ciOut, strings.Repeat("x", 16000)+"...") {
			t.Fatalf("CIFixer = (%v)", err)
		}

		fbOut, err := r.Render(PRFeedback, PRFeedbackData{
			IssueID:    "SAC-1",
			Title:      "Add widget",
			ChangeID:   "sac-1",
			ChangeDir:  "openspec/changes/sac-1",
			PRURL:      "https://git.local/pr/42",
			Branch:     "hatchery/sac-1",
			BaseBranch: "main",
			PRFeedback: "Rename foo to bar",
		})
		if err != nil || !strings.Contains(fbOut, "openspec/changes/sac-1") || !strings.Contains(fbOut, "Do NOT run `openspec archive`") {
			t.Fatalf("PRFeedback = (%q, %v)", fbOut, err)
		}

		longDiff := strings.Repeat("d", 4500)
		concOut, err := r.Render(Concluder, ConcluderData{
			IssueID:          "SAC-1",
			Title:            "Add widget",
			Repo:             "sachin/hatchery-test",
			BaseBranch:       "main",
			ChangeID:         "sac-1",
			ProposalPRURL:    "https://git.local/pr/40",
			DesignPRURL:      "https://git.local/pr/41",
			PRURL:            "https://git.local/pr/42",
			ProposalCycles:   1,
			DesignCycles:     2,
			SpecTasksCycles:  1,
			ImplCycles:       1,
			CICycles:         1,
			PRFeedbackCycles: 1,
			Diff:             longDiff,
		})
		if err != nil || !strings.Contains(concOut, "compound loop") || !strings.Contains(concOut, strings.Repeat("d", 4000)+"...") {
			t.Fatalf("Concluder = (%q, %v)", concOut, err)
		}
	})
}

func TestRenderer_LiveReloadFromDir(t *testing.T) {
	dir := t.TempDir()
	for _, name := range AllNames() {
		path := filepath.Join(dir, name.Filename())
		if err := os.WriteFile(path, []byte("v1 {{ .IssueID }}"), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	r, err := NewDirRenderer(dir)
	if err != nil {
		t.Fatalf("NewDirRenderer: %v", err)
	}
	got, err := r.Render(Proposer, ProposerData{IssueID: "SAC-9"})
	if err != nil || got != "v1 SAC-9" {
		t.Fatalf("first render = (%q, %v), want (%q, nil)", got, err, "v1 SAC-9")
	}

	if err := os.WriteFile(filepath.Join(dir, Proposer.Filename()), []byte("v2 {{ .IssueID }}"), 0o600); err != nil {
		t.Fatalf("rewrite proposer: %v", err)
	}
	got, err = r.Render(Proposer, ProposerData{IssueID: "SAC-9"})
	if err != nil || got != "v2 SAC-9" {
		t.Fatalf("second render = (%q, %v), want (%q, nil)", got, err, "v2 SAC-9")
	}
}

func TestRenderer_Errors(t *testing.T) {
	t.Run("empty dir", func(t *testing.T) {
		if _, err := NewDirLoader(""); err == nil {
			t.Fatal("expected error for empty dir")
		}
	})

	t.Run("missing dir", func(t *testing.T) {
		if _, err := NewDirRenderer(filepath.Join(t.TempDir(), "does-not-exist")); err == nil {
			t.Fatal("expected error for missing dir")
		}
	})

	t.Run("file instead of dir", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(f, []byte("hi"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewDirLoader(f); err == nil {
			t.Fatal("expected error when path is a file")
		}
	})

	t.Run("nil loader", func(t *testing.T) {
		if _, err := NewRenderer(nil); err == nil {
			t.Fatal("expected error for nil loader")
		}
	})

	t.Run("unknown prompt name", func(t *testing.T) {
		r, err := NewRenderer(NewFSLoader(fstest.MapFS{}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Render(Name("../etc/passwd"), nil); err == nil {
			t.Fatal("expected error for unknown prompt name")
		}
	})

	t.Run("missing template fails validation", func(t *testing.T) {
		r, err := NewRenderer(NewFSLoader(fstest.MapFS{
			"proposer.tmpl": {Data: []byte("hello {{ .IssueID }}")},
		}))
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Validate(); err == nil {
			t.Fatal("expected Validate error when templates are missing")
		}
	})

	t.Run("empty template fails", func(t *testing.T) {
		r, err := NewRenderer(NewFSLoader(fstest.MapFS{
			"proposer.tmpl": {Data: []byte("   \n")},
		}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Render(Proposer, ProposerData{}); err == nil {
			t.Fatal("expected error for empty template")
		}
	})

	t.Run("invalid template syntax", func(t *testing.T) {
		r, err := NewRenderer(NewFSLoader(fstest.MapFS{
			"proposer.tmpl": {Data: []byte("{{ .IssueID ")},
		}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Render(Proposer, ProposerData{}); err == nil {
			t.Fatal("expected parse error")
		}
	})

	t.Run("unknown field fails loudly", func(t *testing.T) {
		r, err := NewRenderer(NewFSLoader(fstest.MapFS{
			"proposer.tmpl": {Data: []byte("{{ .DoesNotExist }}")},
		}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Render(Proposer, ProposerData{}); err == nil {
			t.Fatal("expected render error for unknown field")
		}
	})
}
