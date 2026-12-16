package packs

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"hatchery/internal/prompts"
)

func TestLoadProjectDeltaZeroConfigAndSiblingDirs(t *testing.T) {
	t.Parallel()

	t.Run("missing .hatchery directory returns empty delta without error", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		delta, err := LoadProjectDelta(repo)
		if err != nil {
			t.Fatalf("LoadProjectDelta() error = %v", err)
		}
		if delta.HasConfig || len(delta.Agents) != 0 {
			t.Fatalf("expected empty delta, got %+v", delta)
		}
		for _, hat := range AllHats() {
			if delta.HasAgentDelta(hat) || delta.AgentGuidance(hat) != "" {
				t.Fatalf("expected no agent delta for hat %q", hat)
			}
		}
		if delta.StageDelta(prompts.Implementer) != "" {
			t.Fatal("expected empty StageDelta on zero-config repo")
		}
	})

	t.Run(".hatchery with sibling demo and design dirs only is valid", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		writeRepoFile(t, repo, ".hatchery/demo/run.sh", "#!/bin/sh\necho ok\n")
		writeRepoFile(t, repo, ".hatchery/design/approved/screen.png", "png")

		delta, err := LoadProjectDelta(repo)
		if err != nil {
			t.Fatalf("LoadProjectDelta() error = %v", err)
		}
		if delta.HasConfig || len(delta.Agents) != 0 {
			t.Fatalf("expected empty delta when only sibling dirs exist, got %+v", delta)
		}
	})
}

func TestLoadProjectDeltaFullConfigAndAgents(t *testing.T) {
	t.Parallel()

	repo := t.TempDir()
	writeRepoFile(t, repo, ".hatchery/config.yaml", `
setup_command: "  make bootstrap  "
verify_command: "make verify"
fast_verify_command: "make check-unit"
explore_command: "make explore"
focus_hints:
  - "  auth token refresh  "
  - ""
  - "offline sync queue"
committed_ui_tests: true
ui_design:
  design_system_path: "./docs/design/tokens.md"
  screens_path: "docs/design/screens.md"
  mobbin_collections:
    - "Core iOS Flows"
    - "   "
    - "Motion Patterns"
  mockup_viewport: " 393x852 "
`)
	writeRepoFile(t, repo, ".hatchery/agents/architect.md", "  # Architect Delta\nUse SwiftData models.\n")
	writeRepoFile(t, repo, ".hatchery/agents/builder.md", "# Builder Delta\nUse Swift closures: `{ item in item.id }` and JSON `{\"ok\": true}`.\n")
	writeRepoFile(t, repo, ".hatchery/agents/reviewer.md", "# Reviewer Delta\nVerify accessibility labels.\n")
	writeRepoFile(t, repo, ".hatchery/agents/qa.md", "# QA Delta\nExercise offline retry.\n")

	delta, err := LoadProjectDelta(repo)
	if err != nil {
		t.Fatalf("LoadProjectDelta() error = %v", err)
	}
	if !delta.HasConfig {
		t.Fatal("expected HasConfig == true")
	}
	cfg := delta.Config
	if cfg.SetupCommand != "make bootstrap" ||
		cfg.VerifyCommand != "make verify" ||
		cfg.FastVerifyCommand != "make check-unit" ||
		cfg.ExploreCommand != "make explore" {
		t.Fatalf("unexpected commands: %+v", cfg)
	}
	if !slices.Equal(cfg.FocusHints, []string{"auth token refresh", "offline sync queue"}) {
		t.Fatalf("FocusHints = %v", cfg.FocusHints)
	}
	if cfg.CommittedUITests == nil || !*cfg.CommittedUITests {
		t.Fatalf("CommittedUITests = %v, want *true", cfg.CommittedUITests)
	}
	if cfg.UIDesign.DesignSystemPath != "docs/design/tokens.md" ||
		cfg.UIDesign.ScreensPath != "docs/design/screens.md" ||
		cfg.UIDesign.MockupViewport != "393x852" ||
		!slices.Equal(cfg.UIDesign.MobbinCollections, []string{"Core iOS Flows", "Motion Patterns"}) {
		t.Fatalf("unexpected UIDesign: %+v", cfg.UIDesign)
	}

	// Verify agent deltas and StageDelta resolution.
	for _, hat := range AllHats() {
		if !delta.HasAgentDelta(hat) {
			t.Fatalf("expected HasAgentDelta(%q) == true", hat)
		}
		if delta.AgentGuidance(hat) == "" {
			t.Fatalf("expected non-empty AgentGuidance(%q)", hat)
		}
	}
	if delta.HasAgentDelta(HatNone) || delta.AgentGuidance(HatNone) != "" {
		t.Fatal("expected HatNone to return false/empty")
	}
	if got := delta.StageDelta(prompts.Proposer); got != "# Architect Delta\nUse SwiftData models." {
		t.Fatalf("StageDelta(Proposer) = %q", got)
	}
	if got := delta.StageDelta(prompts.Implementer); !strings.Contains(got, "Swift closures") {
		t.Fatalf("StageDelta(Implementer) = %q", got)
	}
	if got := delta.StageDelta(prompts.CodeReviewer); !strings.Contains(got, "accessibility labels") {
		t.Fatalf("StageDelta(CodeReviewer) = %q", got)
	}
	if got := delta.StageDelta(prompts.ExploratoryTester); !strings.Contains(got, "offline retry") {
		t.Fatalf("StageDelta(ExploratoryTester) = %q", got)
	}
	if got := delta.StageDelta(prompts.Archiver); got != "" {
		t.Fatalf("expected empty StageDelta for hat-neutral Archiver, got %q", got)
	}
	if got := delta.StageDelta(prompts.Name("unknown")); got != "" {
		t.Fatalf("expected empty StageDelta for unknown stage, got %q", got)
	}
}

func TestLoadProjectDeltaCommittedUITestsFalseAndEmptyConfig(t *testing.T) {
	t.Parallel()

	t.Run("committed_ui_tests explicitly false is preserved", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		writeRepoFile(t, repo, ".hatchery/config.yaml", "committed_ui_tests: false\n")
		delta, err := LoadProjectDelta(repo)
		if err != nil {
			t.Fatalf("LoadProjectDelta() error = %v", err)
		}
		if !delta.HasConfig {
			t.Fatal("expected HasConfig == true")
		}
		if delta.Config.CommittedUITests == nil || *delta.Config.CommittedUITests {
			t.Fatalf("expected CommittedUITests == *false, got %v", delta.Config.CommittedUITests)
		}
	})

	t.Run("empty and comment-only config.yaml parses cleanly", func(t *testing.T) {
		t.Parallel()
		for _, body := range []string{"", "   \n", "# placeholder config\n"} {
			repo := t.TempDir()
			writeRepoFile(t, repo, ".hatchery/config.yaml", body)
			delta, err := LoadProjectDelta(repo)
			if err != nil {
				t.Fatalf("LoadProjectDelta(%q) error = %v", body, err)
			}
			if !delta.HasConfig || delta.Config.CommittedUITests != nil {
				t.Fatalf("unexpected delta for %q: %+v", body, delta)
			}
		}
	})

	t.Run("whitespace-only agent delta is treated as absent", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		writeRepoFile(t, repo, ".hatchery/agents/builder.md", "  \n\t \n")
		delta, err := LoadProjectDelta(repo)
		if err != nil {
			t.Fatalf("LoadProjectDelta() error = %v", err)
		}
		if delta.HasAgentDelta(HatBuilder) || delta.Agents != nil {
			t.Fatalf("expected whitespace-only agent delta to be omitted, got %+v", delta.Agents)
		}
	})
}

func TestLoadProjectDeltaConfigValidationErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		yamlBody  string
		wantError string
	}{
		{
			name:      "malformed YAML",
			yamlBody:  "setup_command: [unclosed",
			wantError: "parse .hatchery/config.yaml",
		},
		{
			name:      "unknown field rejected by KnownFields",
			yamlBody:  "setup_command: make build\nunknown_key: true\n",
			wantError: "unknown_key",
		},
		{
			name:      "unknown ui_design field rejected",
			yamlBody:  "ui_design:\n  provider: mobbin\n",
			wantError: "provider",
		},
		{
			name:      "multi-document YAML rejected",
			yamlBody:  "setup_command: make a\n---\nsetup_command: make b\n",
			wantError: "single YAML document",
		},
		{
			name:      "path traversal in design_system_path",
			yamlBody:  "ui_design:\n  design_system_path: ../secrets.md\n",
			wantError: "path traversal",
		},
		{
			name:      "nested path traversal in screens_path",
			yamlBody:  "ui_design:\n  screens_path: docs/../../etc/passwd\n",
			wantError: "path traversal",
		},
		{
			name:      "absolute path in design_system_path",
			yamlBody:  "ui_design:\n  design_system_path: /etc/design.md\n",
			wantError: "safe relative path",
		},
		{
			name:      "backslash in screens_path",
			yamlBody:  "ui_design:\n  screens_path: docs\\screens.md\n",
			wantError: "safe relative path",
		},
		{
			name:      "NUL byte in design_system_path",
			yamlBody:  "ui_design:\n  design_system_path: \"docs/a\\x00b.md\"\n",
			wantError: "safe relative path",
		},
		{
			name:      "drive letter in screens_path",
			yamlBody:  "ui_design:\n  screens_path: C:screens.md\n",
			wantError: "safe relative path",
		},
		{
			name:      "dot path in design_system_path",
			yamlBody:  "ui_design:\n  design_system_path: .\n",
			wantError: "is invalid",
		},
		{
			name:      "invalid mockup_viewport format",
			yamlBody:  "ui_design:\n  mockup_viewport: 393*852\n",
			wantError: "invalid ui_design.mockup_viewport",
		},
		{
			name:      "out of range mockup_viewport",
			yamlBody:  "ui_design:\n  mockup_viewport: 5000x852\n",
			wantError: "dimensions must be between",
		},
		{
			name:      "multiline verify_command rejected",
			yamlBody:  "verify_command: \"make check\\nwhoami\"\n",
			wantError: "single-line command",
		},
		{
			name:      "NUL in focus_hints rejected",
			yamlBody:  "focus_hints:\n  - \"bad\\x00hint\"\n",
			wantError: "NUL bytes",
		},
		{
			name:      "NUL in mobbin_collections rejected",
			yamlBody:  "ui_design:\n  mobbin_collections:\n    - \"bad\\x00col\"\n",
			wantError: "NUL bytes",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := t.TempDir()
			writeRepoFile(t, repo, ".hatchery/config.yaml", tc.yamlBody)
			_, err := LoadProjectDelta(repo)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantError)
			}
			if !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantError)
			}
		})
	}
}

func TestLoadProjectDeltaAgentRestrictionsAndTemplateRejection(t *testing.T) {
	t.Parallel()

	t.Run("unknown filename in .hatchery/agents rejected", func(t *testing.T) {
		t.Parallel()
		for _, badName := range []string{"README.md", "custom.md", "Builder.md", ".DS_Store", "builder.txt"} {
			repo := t.TempDir()
			writeRepoFile(t, repo, ".hatchery/agents/"+badName, "# nope\n")
			_, err := LoadProjectDelta(repo)
			if err == nil || !strings.Contains(err.Error(), "unsupported file") {
				t.Fatalf("filename %q: expected unsupported file error, got %v", badName, err)
			}
		}
	})

	t.Run("subdirectory in .hatchery/agents rejected", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		writeRepoFile(t, repo, ".hatchery/agents/nested/builder.md", "# nested\n")
		_, err := LoadProjectDelta(repo)
		if err == nil || !strings.Contains(err.Error(), "subdirectory") {
			t.Fatalf("expected subdirectory error, got %v", err)
		}
	})

	t.Run("Go template delimiters rejected with offending filename", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			file string
			body string
		}{
			{file: "builder.md", body: "Never use {{ .Secret }} in logs"},
			{file: "reviewer.md", body: "Only open delimiter {{ here"},
			{file: "qa.md", body: "Only close delimiter }} here"},
			{file: "architect.md", body: "Template block {{if .X}}hi{{end}}"},
		}
		for _, tc := range cases {
			repo := t.TempDir()
			writeRepoFile(t, repo, ".hatchery/agents/"+tc.file, tc.body)
			_, err := LoadProjectDelta(repo)
			if err == nil {
				t.Fatalf("%s: expected template syntax error, got nil", tc.file)
			}
			if !strings.Contains(err.Error(), ".hatchery/agents/"+tc.file) || !strings.Contains(err.Error(), "Go template") {
				t.Fatalf("%s: unexpected error %q", tc.file, err.Error())
			}
		}
	})
}

func TestLoadProjectDeltaSymlinksOversizeAndRootErrors(t *testing.T) {
	t.Parallel()

	t.Run("empty or invalid repoRoot rejected", func(t *testing.T) {
		t.Parallel()
		if _, err := LoadProjectDelta("   "); err == nil {
			t.Fatal("expected error for blank repoRoot")
		}
		if _, err := LoadProjectDelta(filepath.Join(t.TempDir(), "missing")); err == nil {
			t.Fatal("expected error for nonexistent repoRoot")
		}
		filePath := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(filePath, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadProjectDelta(filePath); err == nil {
			t.Fatal("expected error for file repoRoot")
		}
		if _, err := LoadProjectDeltaFromFS(nil); err == nil {
			t.Fatal("expected error for nil FS")
		}
	})

	t.Run("symlinked .hatchery directory rejected", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		writeRepoFile(t, repo, "real-hatchery/config.yaml", "verify_command: make test\n")
		if err := os.Symlink("real-hatchery", filepath.Join(repo, ".hatchery")); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadProjectDelta(repo); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error for .hatchery, got %v", err)
		}
	})

	t.Run("symlinked .hatchery/config.yaml rejected (intra-root and escaping)", func(t *testing.T) {
		t.Parallel()
		// Intra-root
		repo := t.TempDir()
		writeRepoFile(t, repo, "other.yaml", "verify_command: make test\n")
		if err := os.MkdirAll(filepath.Join(repo, ".hatchery"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../other.yaml", filepath.Join(repo, ".hatchery", "config.yaml")); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadProjectDelta(repo); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected intra-root symlink error for config.yaml, got %v", err)
		}

		// Escaping
		outside := t.TempDir()
		outsideFile := filepath.Join(outside, "config.yaml")
		if err := os.WriteFile(outsideFile, []byte("verify_command: make test\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		repo2 := t.TempDir()
		if err := os.MkdirAll(filepath.Join(repo2, ".hatchery"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, filepath.Join(repo2, ".hatchery", "config.yaml")); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadProjectDelta(repo2); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected escaping symlink error for config.yaml, got %v", err)
		}
	})

	t.Run("symlinked .hatchery/agents dir and agent file rejected", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		writeRepoFile(t, repo, "real-agents/builder.md", "# hi\n")
		if err := os.MkdirAll(filepath.Join(repo, ".hatchery"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../real-agents", filepath.Join(repo, ".hatchery", "agents")); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadProjectDelta(repo); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error for .hatchery/agents, got %v", err)
		}

		repo2 := t.TempDir()
		writeRepoFile(t, repo2, "README.md", "# readme\n")
		if err := os.MkdirAll(filepath.Join(repo2, ".hatchery", "agents"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../README.md", filepath.Join(repo2, ".hatchery", "agents", "builder.md")); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadProjectDelta(repo2); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error for agent file, got %v", err)
		}
	})

	t.Run("non-directory .hatchery or .hatchery/agents rejected", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		writeRepoFile(t, repo, ".hatchery", "not a dir")
		if _, err := LoadProjectDelta(repo); err == nil || !strings.Contains(err.Error(), "must be a directory") {
			t.Fatalf("expected directory error for .hatchery file, got %v", err)
		}

		repo2 := t.TempDir()
		writeRepoFile(t, repo2, ".hatchery/agents", "not a dir")
		if _, err := LoadProjectDelta(repo2); err == nil || !strings.Contains(err.Error(), "must be a directory") {
			t.Fatalf("expected directory error for .hatchery/agents file, got %v", err)
		}

		repo3 := t.TempDir()
		if err := os.MkdirAll(filepath.Join(repo3, ".hatchery", "config.yaml"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadProjectDelta(repo3); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected regular file error for config.yaml dir, got %v", err)
		}
	})

	t.Run("oversized config.yaml and agent delta rejected while exact limit passes", func(t *testing.T) {
		t.Parallel()
		repoCfg := t.TempDir()
		overCfg := "# " + strings.Repeat("a", int(maxRepoConfigBytes)) + "\n"
		writeRepoFile(t, repoCfg, ".hatchery/config.yaml", overCfg)
		if _, err := LoadProjectDelta(repoCfg); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected oversize error for config.yaml, got %v", err)
		}

		repoAgent := t.TempDir()
		overAgent := strings.Repeat("b", int(maxAgentDeltaBytes)+1)
		writeRepoFile(t, repoAgent, ".hatchery/agents/builder.md", overAgent)
		if _, err := LoadProjectDelta(repoAgent); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected oversize error for builder.md, got %v", err)
		}

		repoExact := t.TempDir()
		exactAgent := strings.Repeat("c", int(maxAgentDeltaBytes))
		writeRepoFile(t, repoExact, ".hatchery/agents/builder.md", exactAgent)
		delta, err := LoadProjectDelta(repoExact)
		if err != nil {
			t.Fatalf("expected exact-limit builder.md to succeed, got %v", err)
		}
		if len(delta.AgentGuidance(HatBuilder)) != int(maxAgentDeltaBytes) {
			t.Fatalf("unexpected exact builder.md length: %d", len(delta.AgentGuidance(HatBuilder)))
		}
	})
}

func TestLoadProjectDeltaFromFSInMemory(t *testing.T) {
	t.Parallel()

	memFS := fstest.MapFS{
		".hatchery/config.yaml": &fstest.MapFile{
			Data: []byte("verify_command: go test ./...\nfocus_hints:\n  - parser edge cases\n"),
		},
		".hatchery/agents/reviewer.md": &fstest.MapFile{
			Data: []byte("# Reviewer\nCheck error wrapping.\n"),
		},
	}

	delta, err := LoadProjectDeltaFromFS(memFS)
	if err != nil {
		t.Fatalf("LoadProjectDeltaFromFS() error = %v", err)
	}
	if !delta.HasConfig || delta.Config.VerifyCommand != "go test ./..." {
		t.Fatalf("unexpected config: %+v", delta)
	}
	if !slices.Equal(delta.Config.FocusHints, []string{"parser edge cases"}) {
		t.Fatalf("unexpected FocusHints: %v", delta.Config.FocusHints)
	}
	if got := delta.AgentGuidance(HatReviewer); got != "# Reviewer\nCheck error wrapping." {
		t.Fatalf("unexpected reviewer delta: %q", got)
	}

	// Symlink inside MapFS must also be rejected.
	symFS := fstest.MapFS{
		".hatchery/agents/builder.md": &fstest.MapFile{
			Data: []byte("../../README.md"),
			Mode: fs.ModeSymlink,
		},
	}
	if _, err := LoadProjectDeltaFromFS(symFS); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected MapFS symlink error, got %v", err)
	}
}

func writeRepoFile(t *testing.T, repoRoot, relPath, content string) {
	t.Helper()
	full := filepath.Join(repoRoot, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(full), err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}
