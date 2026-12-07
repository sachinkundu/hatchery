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

	t.Run("planner", func(t *testing.T) {
		out, err := r.Render(Planner, PlannerData{
			IssueID:          "SAC-1",
			Title:            "Add widget",
			IssueDescription: "Build a widget",
			Repo:             "sachin/hatchery-test",
			Branch:           "hatchery/sac-1",
			BaseBranch:       "main",
			Plan:             "Old plan",
			Feedback:         "Add edge cases",
		})
		if err != nil {
			t.Fatalf("Render(Planner) error: %v", err)
		}
		for _, want := range []string{
			"Hatchery Planner for issue SAC-1: Add widget.",
			"Issue description:\nBuild a widget",
			"Repository: sachin/hatchery-test (branch: hatchery/sac-1, base: main).",
			"Previous plan:\nOld plan",
			"Feedback to address:\nAdd edge cases",
			"Do not modify files.",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("planner prompt missing %q\ngot:\n%s", want, out)
			}
		}
	})

	t.Run("plan_reviewer", func(t *testing.T) {
		out, err := r.Render(PlanReviewer, PlanReviewerData{
			IssueID:          "SAC-1",
			Title:            "Add widget",
			IssueDescription: "Build a widget",
			Plan:             "Step 1: create widget.go",
		})
		if err != nil {
			t.Fatalf("Render(PlanReviewer) error: %v", err)
		}
		for _, want := range []string{
			"Hatchery Plan Reviewer for issue SAC-1: Add widget.",
			"Proposed implementation plan:\nStep 1: create widget.go",
			`verdict "approve" or "revise"`,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("plan_reviewer prompt missing %q\ngot:\n%s", want, out)
			}
		}
	})

	t.Run("implementer", func(t *testing.T) {
		out, err := r.Render(Implementer, ImplementerData{
			IssueID:       "SAC-1",
			Title:         "Add widget",
			Plan:          "Step 1",
			Feedback:      "Fix nil check",
			VerifyCommand: "make check",
			Branch:        "hatchery/sac-1",
			BaseBranch:    "main",
		})
		if err != nil {
			t.Fatalf("Render(Implementer) error: %v", err)
		}
		for _, want := range []string{
			"Hatchery Implementer for issue SAC-1: Add widget.",
			"Code review feedback to address:\nFix nil check",
			"Project verification command: `make check`",
			"You are on git branch hatchery/sac-1 (base main).",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("implementer prompt missing %q\ngot:\n%s", want, out)
			}
		}
	})

	t.Run("code_reviewer", func(t *testing.T) {
		out, err := r.Render(CodeReviewer, CodeReviewerData{
			IssueID:    "SAC-1",
			Title:      "Add widget",
			Plan:       "Step 1",
			Branch:     "hatchery/sac-1",
			BaseBranch: "main",
		})
		if err != nil {
			t.Fatalf("Render(CodeReviewer) error: %v", err)
		}
		for _, want := range []string{
			"Hatchery Code Reviewer for issue SAC-1: Add widget.",
			"git diff main...HEAD",
			"on branch hatchery/sac-1",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("code_reviewer prompt missing %q\ngot:\n%s", want, out)
			}
		}
	})

	t.Run("ci_fixer truncates long logs", func(t *testing.T) {
		longLogs := strings.Repeat("x", 17000)
		out, err := r.Render(CIFixer, CIFixerData{
			IssueID:       "SAC-1",
			Title:         "Add widget",
			Branch:        "hatchery/sac-1",
			BaseBranch:    "main",
			HeadSHA:       "abc123",
			Summary:       "unit tests failed",
			FailingLogs:   longLogs,
			HumanGuidance: "check timeout",
			VerifyCommand: "go test ./...",
		})
		if err != nil {
			t.Fatalf("Render(CIFixer) error: %v", err)
		}
		if strings.Contains(out, longLogs) {
			t.Error("expected failing logs to be truncated")
		}
		if !strings.Contains(out, strings.Repeat("x", 16000)+"...") {
			t.Error("expected failing logs to be truncated at 16000 chars with ellipsis")
		}
		if !strings.Contains(out, "Human guidance:\ncheck timeout") {
			t.Errorf("ci_fixer prompt missing human guidance\ngot:\n%s", out)
		}
	})

	t.Run("pr_feedback", func(t *testing.T) {
		out, err := r.Render(PRFeedback, PRFeedbackData{
			IssueID:        "SAC-1",
			Title:          "Add widget",
			Plan:           "Step 1",
			PRURL:          "https://git.local/pr/42",
			Branch:         "hatchery/sac-1",
			PRFeedback:     "Please rename foo to bar",
			ReviewFeedback: "Add doc comment",
			VerifyCommand:  "make check",
		})
		if err != nil {
			t.Fatalf("Render(PRFeedback) error: %v", err)
		}
		for _, want := range []string{
			"Human PR review feedback on https://git.local/pr/42 (branch hatchery/sac-1):\nPlease rename foo to bar",
			"Internal code reviewer feedback to address:\nAdd doc comment",
			"Project verification command: `make check`",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("pr_feedback prompt missing %q\ngot:\n%s", want, out)
			}
		}
	})

	t.Run("concluder truncates plan and diff", func(t *testing.T) {
		longPlan := strings.Repeat("p", 4500)
		longDiff := strings.Repeat("d", 4500)
		out, err := r.Render(Concluder, ConcluderData{
			IssueID:          "SAC-1",
			Title:            "Add widget",
			Repo:             "sachin/hatchery-test",
			BaseBranch:       "main",
			PRURL:            "https://git.local/pr/42",
			PlanCycles:       2,
			ImplCycles:       1,
			CICycles:         1,
			PRFeedbackCycles: 2,
			Plan:             longPlan,
			Diff:             longDiff,
		})
		if err != nil {
			t.Fatalf("Render(Concluder) error: %v", err)
		}
		if !strings.Contains(out, "plan_cycles=2, impl_cycles=1, ci_cycles=1, pr_feedback_cycles=2.") {
			t.Errorf("concluder prompt missing workflow summary\ngot:\n%s", out)
		}
		if !strings.Contains(out, strings.Repeat("p", 4000)+"...") {
			t.Error("expected concluder plan to be truncated at 4000 chars")
		}
		if !strings.Contains(out, strings.Repeat("d", 4000)+"...") {
			t.Error("expected concluder diff to be truncated at 4000 chars")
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
	got, err := r.Render(Planner, PlannerData{IssueID: "SAC-9"})
	if err != nil || got != "v1 SAC-9" {
		t.Fatalf("first render = (%q, %v), want (%q, nil)", got, err, "v1 SAC-9")
	}

	// Editing a template on disk takes effect on the next render without restart.
	if err := os.WriteFile(filepath.Join(dir, Planner.Filename()), []byte("v2 {{ .IssueID }}"), 0o600); err != nil {
		t.Fatalf("rewrite planner: %v", err)
	}
	got, err = r.Render(Planner, PlannerData{IssueID: "SAC-9"})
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
			"planner.tmpl": {Data: []byte("hello {{ .IssueID }}")},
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
			"planner.tmpl": {Data: []byte("   \n")},
		}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Render(Planner, PlannerData{}); err == nil {
			t.Fatal("expected error for empty template")
		}
	})

	t.Run("invalid template syntax", func(t *testing.T) {
		r, err := NewRenderer(NewFSLoader(fstest.MapFS{
			"planner.tmpl": {Data: []byte("{{ .IssueID ")},
		}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Render(Planner, PlannerData{}); err == nil {
			t.Fatal("expected parse error")
		}
	})

	t.Run("unknown field fails loudly", func(t *testing.T) {
		r, err := NewRenderer(NewFSLoader(fstest.MapFS{
			"planner.tmpl": {Data: []byte("{{ .DoesNotExist }}")},
		}))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Render(Planner, PlannerData{}); err == nil {
			t.Fatal("expected render error for unknown field")
		}
	})
}
