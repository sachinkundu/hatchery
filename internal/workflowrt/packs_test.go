package workflowrt

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/packs"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt/flowtest"
)

func writeCustomPackDir(t *testing.T, root, name, runner, ciMode, architectGuide string) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir pack dir: %v", err)
	}
	manifest := "name: " + name + "\nrunner: " + runner + "\nci_mode: " + ciMode + "\n"
	if err := os.WriteFile(filepath.Join(dir, "pack.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write pack.yaml: %v", err)
	}
	files := map[string]string{
		"architect.md": architectGuide,
		"builder.md":   "# " + name + " custom builder guide",
		"reviewer.md":  "# " + name + " custom reviewer guide",
		"qa.md":        "# " + name + " custom qa guide",
	}
	for fname, body := range files {
		if err := os.WriteFile(filepath.Join(dir, fname), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", fname, err)
		}
	}
}

func TestRuntimeEffectivePackLoaderAndEnvInit(t *testing.T) {
	t.Run("zero-value Runtime falls back to cached embedded pack loader", func(t *testing.T) {
		var zero Runtime
		l1, err := zero.EffectivePackLoader()
		if err != nil {
			t.Fatalf("EffectivePackLoader() error: %v", err)
		}
		l2, err := zero.EffectivePackLoader()
		if err != nil {
			t.Fatalf("second EffectivePackLoader() error: %v", err)
		}
		if l1 == nil || l1 != l2 {
			t.Fatalf("expected cached non-nil embedded loader instance, got l1=%p l2=%p", l1, l2)
		}
		platforms := l1.Platforms()
		if !slices.Contains(platforms, "default") || !slices.Contains(platforms, "ios") {
			t.Fatalf("expected embedded default and ios packs, got %v", platforms)
		}
	})

	t.Run("NewDevFlowRuntime initializes Packs from HATCHERY_PACKS_DIR", func(t *testing.T) {
		customDir := t.TempDir()
		writeCustomPackDir(t, customDir, "default", "firecracker", "local", "CUSTOM_DEFAULT_ARCHITECT_MARKER")
		writeCustomPackDir(t, customDir, "ios", "macos", "forge", "CUSTOM_IOS_ARCHITECT_MARKER")

		t.Setenv(packs.EnvPacksDir, customDir)
		t.Setenv("HATCHERY_PROMPTS_DIR", filepath.Join("..", "..", "prompts"))
		t.Setenv("HATCHERY_PROJECTS_FILE", "")
		t.Setenv("LINEAR_CLIENT_ID", "")
		t.Setenv("LINEAR_CLIENT_SECRET", "")

		rt, err := NewDevFlowRuntime(nil, nil, nil)
		if err != nil {
			t.Fatalf("NewDevFlowRuntime: %v", err)
		}
		if rt.Packs == nil {
			t.Fatal("expected NewDevFlowRuntime to initialize rt.Packs")
		}
		if rt.RepoFiles == nil {
			t.Fatal("expected NewDevFlowRuntime to initialize rt.RepoFiles")
		}
		loader, err := rt.EffectivePackLoader()
		if err != nil || loader != rt.Packs {
			t.Fatalf("EffectivePackLoader() = (%p, %v), want rt.Packs=%p", loader, err, rt.Packs)
		}
		iosPack, err := rt.LoadPack("ios")
		if err != nil {
			t.Fatalf("LoadPack(ios): %v", err)
		}
		if !strings.Contains(iosPack.HatGuide(packs.HatArchitect), "CUSTOM_IOS_ARCHITECT_MARKER") {
			t.Fatalf("expected custom HATCHERY_PACKS_DIR guide, got %q", iosPack.HatGuide(packs.HatArchitect))
		}
	})

	t.Run("NewDevFlowRuntime fails fast on invalid HATCHERY_PACKS_DIR", func(t *testing.T) {
		t.Setenv(packs.EnvPacksDir, filepath.Join(t.TempDir(), "does-not-exist"))
		t.Setenv("HATCHERY_PROMPTS_DIR", filepath.Join("..", "..", "prompts"))
		if _, err := NewDevFlowRuntime(nil, nil, nil); err == nil || !strings.Contains(err.Error(), "load platform packs") {
			t.Fatalf("expected pack loading error, got %v", err)
		}
	})
}

func TestDevFlowStatePlatformUIDesignAndProjectDeltaJSON(t *testing.T) {
	t.Run("EffectivePlatform precedence and inference", func(t *testing.T) {
		cases := []struct {
			name  string
			state DevFlowState
			want  string
		}{
			{
				name:  "zero state defaults to default",
				state: DevFlowState{},
				want:  linear.PlatformDefault,
			},
			{
				name:  "explicit Platform wins over CodeRunner and UIDesign",
				state: DevFlowState{Platform: "  DEFAULT  ", CodeRunner: "macos", UIDesign: linear.UIDesignConfig{Platform: "ios"}},
				want:  linear.PlatformDefault,
			},
			{
				name:  "macos CodeRunner infers ios",
				state: DevFlowState{CodeRunner: "macos"},
				want:  linear.PlatformIOS,
			},
			{
				name:  "UIDesign platform ios infers ios",
				state: DevFlowState{UIDesign: linear.UIDesignConfig{Platform: "IOS"}},
				want:  linear.PlatformIOS,
			},
			{
				name:  "explicit ios platform",
				state: DevFlowState{Platform: "ios"},
				want:  linear.PlatformIOS,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := tc.state.EffectivePlatform(); got != tc.want {
					t.Fatalf("EffectivePlatform() = %q, want %q", got, tc.want)
				}
			})
		}
	})

	t.Run("HasUIDesign and HasMobbinUIDesign", func(t *testing.T) {
		iosMinimal := DevFlowState{
			Platform: "ios",
			UIDesign: linear.UIDesignConfig{Enabled: true},
		}
		if !iosMinimal.HasUIDesign() || !iosMinimal.HasMobbinUIDesign() {
			t.Fatalf("expected enabled UI design on platform=ios to enable Mobbin: ui=%+v", iosMinimal.UIDesign)
		}

		disabledProvider := DevFlowState{
			Platform: "ios",
			UIDesign: linear.UIDesignConfig{Enabled: true, Provider: linear.UIProviderNone},
		}
		if disabledProvider.HasUIDesign() || disabledProvider.HasMobbinUIDesign() {
			t.Fatalf("expected provider=none to disable UI design: ui=%+v", disabledProvider.UIDesign)
		}

		defaultPlatformUI := DevFlowState{
			Platform: "default",
			UIDesign: linear.UIDesignConfig{Enabled: true},
		}
		if !defaultPlatformUI.HasUIDesign() {
			t.Fatal("expected HasUIDesign() == true when enabled without provider=none")
		}
		if defaultPlatformUI.HasMobbinUIDesign() {
			t.Fatal("expected default platform without explicit mobbin provider to have HasMobbinUIDesign() == false")
		}
	})

	t.Run("DevFlowState ProjectDelta JSON round-trip and omitzero", func(t *testing.T) {
		emptyState := DevFlowState{IssueID: "SAC-551", Title: "Empty delta", Repo: "sachin/hatchery-test"}
		rawEmpty, err := json.Marshal(emptyState)
		if err != nil {
			t.Fatalf("marshal empty state: %v", err)
		}
		if strings.Contains(string(rawEmpty), `"project_delta"`) {
			t.Fatalf("expected zero ProjectDelta to be omitted from JSON, got %s", rawEmpty)
		}

		uiTests := true
		populated := DevFlowState{
			IssueID:  "SAC-551",
			Title:    "Populated delta",
			Repo:     "sachin/polestr",
			Platform: "ios",
			ProjectDelta: packs.ProjectDelta{
				HasConfig: true,
				Config: packs.RepoConfig{
					SetupCommand:      "make generate",
					VerifyCommand:     "make check",
					FastVerifyCommand: "make check-fast",
					ExploreCommand:    "make explore",
					FocusHints:        []string{"timeline", "paywall"},
					CommittedUITests:  &uiTests,
					UIDesign: packs.RepoUIDesignConfig{
						DesignSystemPath:  "docs/design/design-system.md",
						ScreensPath:       "docs/design/screens.md",
						MobbinCollections: []string{"Polestr Core"},
						MockupViewport:    "402x874",
					},
				},
				Agents: map[packs.Hat]string{
					packs.HatArchitect: "Keep SwiftData models actor-isolated.",
					packs.HatBuilder:   "Run make generate after adding Swift files.",
				},
			},
		}
		raw, err := json.Marshal(populated)
		if err != nil {
			t.Fatalf("marshal populated state: %v", err)
		}
		var roundTripped DevFlowState
		if err := json.Unmarshal(raw, &roundTripped); err != nil {
			t.Fatalf("unmarshal populated state: %v", err)
		}
		if roundTripped.Platform != "ios" ||
			!roundTripped.ProjectDelta.HasConfig ||
			roundTripped.ProjectDelta.Config.FastVerifyCommand != "make check-fast" ||
			roundTripped.ProjectDelta.Config.CommittedUITests == nil ||
			!*roundTripped.ProjectDelta.Config.CommittedUITests ||
			roundTripped.ProjectDelta.AgentGuidance(packs.HatArchitect) != "Keep SwiftData models actor-isolated." ||
			roundTripped.ProjectDelta.AgentGuidance(packs.HatBuilder) != "Run make generate after adding Swift files." {
			t.Fatalf("ProjectDelta JSON round-trip mismatch:\ngot:  %+v\nwant: %+v", roundTripped.ProjectDelta, populated.ProjectDelta)
		}
	})
}

func TestResolveDevFlowAndBugFlowInputPropagatesPlatform(t *testing.T) {
	rt := Runtime{
		Projects: map[string]linear.ProjectConfig{
			"polestr": {
				Repo:       "sachin/polestr",
				CodeRunner: "macos",
			},
			"hatchery-test": {
				Repo:     "sachin/hatchery-test",
				Platform: "default",
			},
		},
	}

	devIn, err := rt.ResolveDevFlowInput(DevFlowInput{IssueID: "SAC-551", Repo: "sachin/polestr"}, "")
	if err != nil {
		t.Fatalf("ResolveDevFlowInput: %v", err)
	}
	if devIn.Platform != "ios" {
		t.Fatalf("ResolveDevFlowInput Platform = %q, want ios", devIn.Platform)
	}

	bugIn, err := rt.ResolveBugFlowInput(DevFlowInput{IssueID: "SAC-552", Repo: "sachin/polestr"}, "")
	if err != nil {
		t.Fatalf("ResolveBugFlowInput: %v", err)
	}
	if bugIn.Platform != "ios" {
		t.Fatalf("ResolveBugFlowInput Platform = %q, want ios", bugIn.Platform)
	}

	explicitIn, err := rt.ResolveDevFlowInput(DevFlowInput{IssueID: "SAC-553", Repo: "sachin/polestr", Platform: "DEFAULT"}, "")
	if err != nil {
		t.Fatalf("ResolveDevFlowInput explicit: %v", err)
	}
	if explicitIn.Platform != "default" {
		t.Fatalf("explicit Platform = %q, want default", explicitIn.Platform)
	}

	pinnedState := DevFlowState{
		Repo:           "sachin/polestr",
		Platform:       "ios",
		ResolvedModels: devIn.Models,
	}
	forStateIn, err := rt.ResolveDevFlowInputForState(DevFlowInput{IssueID: "SAC-551", Repo: "sachin/polestr"}, pinnedState)
	if err != nil {
		t.Fatalf("ResolveDevFlowInputForState: %v", err)
	}
	if forStateIn.Platform != "ios" {
		t.Fatalf("ResolveDevFlowInputForState Platform = %q, want ios", forStateIn.Platform)
	}

	bugStateIn, err := rt.ResolveBugFlowInputForState(DevFlowInput{IssueID: "SAC-552", Repo: "sachin/polestr"}, pinnedState)
	if err != nil {
		t.Fatalf("ResolveBugFlowInputForState: %v", err)
	}
	if bugStateIn.Platform != "ios" {
		t.Fatalf("ResolveBugFlowInputForState Platform = %q, want ios", bugStateIn.Platform)
	}

	projState := ProjectDevFlowState(rt.Projects["polestr"])
	if projState.Platform != "ios" {
		t.Fatalf("ProjectDevFlowState Platform = %q, want ios", projState.Platform)
	}
}

func TestLoadRepoProjectDelta_ForgejoAndGitHubHTTP(t *testing.T) {
	t.Run("Forgejo 404 returns empty ProjectDelta in one request", func(t *testing.T) {
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if got := r.Header.Get("Authorization"); got != "token test-forgejo-tok" {
				t.Errorf("Authorization header = %q, want token test-forgejo-tok", got)
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		reader, err := NewForgejoRepoFileReader(srv.URL, "test-forgejo-tok", srv.Client())
		if err != nil {
			t.Fatalf("NewForgejoRepoFileReader: %v", err)
		}
		rt := Runtime{
			RepoFiles: func(_, _ string) (RepoFileReader, error) { return reader, nil },
		}
		delta, err := rt.LoadRepoProjectDelta(context.Background(), "sachin/hatchery-test", "main")
		if err != nil {
			t.Fatalf("LoadRepoProjectDelta 404 error: %v", err)
		}
		if delta.HasConfig || len(delta.Agents) != 0 {
			t.Fatalf("expected empty ProjectDelta on 404, got %+v", delta)
		}
		if calls != 1 {
			t.Fatalf("expected 1 HTTP call for missing .hatchery dir, got %d", calls)
		}
	})

	t.Run("Forgejo valid config and agents load cleanly", func(t *testing.T) {
		cfgYAML := "fast_verify_command: make check-fast\nverify_command: make check\nui_design:\n  mockup_viewport: 402x874\n"
		builderMD := "Always run `make generate` after adding Swift files."
		reviewerMD := "Flag any unguarded main-thread disk I/O."

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if gotRef := r.URL.Query().Get("ref"); gotRef != "feature/x" {
				t.Errorf("ref query = %q, want feature/x", gotRef)
			}
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/repos/sachin/polestr/contents/.hatchery":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"name": "config.yaml", "type": "file"},
					{"name": "agents", "type": "dir"},
					{"name": "Dockerfile", "type": "file"},
				})
			case "/api/v1/repos/sachin/polestr/contents/.hatchery/config.yaml":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":     "config.yaml",
					"type":     "file",
					"encoding": "base64",
					"content":  base64.StdEncoding.EncodeToString([]byte(cfgYAML)),
					"size":     len(cfgYAML),
				})
			case "/api/v1/repos/sachin/polestr/contents/.hatchery/agents":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"name": "builder.md", "type": "file"},
					{"name": "reviewer.md", "type": "file"},
				})
			case "/api/v1/repos/sachin/polestr/contents/.hatchery/agents/builder.md":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":     "builder.md",
					"type":     "file",
					"encoding": "base64",
					"content":  base64.StdEncoding.EncodeToString([]byte(builderMD)),
					"size":     len(builderMD),
				})
			case "/api/v1/repos/sachin/polestr/contents/.hatchery/agents/reviewer.md":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":     "reviewer.md",
					"type":     "file",
					"encoding": "base64",
					"content":  base64.StdEncoding.EncodeToString([]byte(reviewerMD)),
					"size":     len(reviewerMD),
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		reader, err := NewForgejoRepoFileReader(srv.URL, "tok", srv.Client())
		if err != nil {
			t.Fatalf("NewForgejoRepoFileReader: %v", err)
		}
		rt := Runtime{
			Projects: map[string]linear.ProjectConfig{
				"polestr": {
					Repo:        "sachin/polestr",
					GitProvider: "forgejo",
					GitRemote:   srv.URL + "/sachin/polestr.git",
					BaseBranch:  "main",
					Platform:    "ios",
				},
			},
			RepoFiles: func(_, _ string) (RepoFileReader, error) { return reader, nil },
		}

		delta, err := rt.LoadRepoProjectDelta(context.Background(), "sachin/polestr", "feature/x")
		if err != nil {
			t.Fatalf("LoadRepoProjectDelta: %v", err)
		}
		if !delta.HasConfig || delta.Config.FastVerifyCommand != "make check-fast" || delta.Config.UIDesign.MockupViewport != "402x874" {
			t.Fatalf("unexpected delta config: %+v", delta.Config)
		}
		if delta.AgentGuidance(packs.HatBuilder) != builderMD {
			t.Fatalf("builder delta = %q, want %q", delta.AgentGuidance(packs.HatBuilder), builderMD)
		}
		if delta.AgentGuidance(packs.HatReviewer) != reviewerMD {
			t.Fatalf("reviewer delta = %q, want %q", delta.AgentGuidance(packs.HatReviewer), reviewerMD)
		}
	})

	t.Run("GitHub multiline base64 content and Bearer header work", func(t *testing.T) {
		qaMD := "Exercise the live HTTP health endpoint twice."
		encoded := base64.StdEncoding.EncodeToString([]byte(qaMD))
		multiline := encoded[:10] + "\n" + encoded[10:] + "\n"

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("Authorization"); got != "Bearer gh-tok" {
				t.Errorf("Authorization = %q, want Bearer gh-tok", got)
			}
			if got := r.Header.Get("Accept"); got != "application/vnd.github+json" {
				t.Errorf("Accept = %q", got)
			}
			switch r.URL.Path {
			case "/repos/org/app/contents/.hatchery":
				_ = json.NewEncoder(w).Encode([]map[string]any{{"name": "agents", "type": "dir"}})
			case "/repos/org/app/contents/.hatchery/agents":
				_ = json.NewEncoder(w).Encode([]map[string]any{{"name": "qa.md", "type": "file"}})
			case "/repos/org/app/contents/.hatchery/agents/qa.md":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":     "qa.md",
					"type":     "file",
					"encoding": "base64",
					"content":  multiline,
					"size":     len(qaMD),
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		reader, err := NewGitHubRepoFileReader(srv.URL, forge.StaticTokenSource("gh-tok"), srv.Client())
		if err != nil {
			t.Fatalf("NewGitHubRepoFileReader: %v", err)
		}
		delta, err := LoadRepoProjectDeltaWithReader(context.Background(), reader, "org/app", "main")
		if err != nil {
			t.Fatalf("LoadRepoProjectDeltaWithReader: %v", err)
		}
		if delta.AgentGuidance(packs.HatQA) != qaMD {
			t.Fatalf("qa delta = %q, want %q", delta.AgentGuidance(packs.HatQA), qaMD)
		}
	})

	t.Run("rejects malformed YAML, unknown agent files, template delimiters, and symlinks", func(t *testing.T) {
		cases := []struct {
			name    string
			handler http.HandlerFunc
			wantErr string
		}{
			{
				name: "malformed config.yaml",
				handler: func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v1/repos/o/r/contents/.hatchery":
						_ = json.NewEncoder(w).Encode([]map[string]any{{"name": "config.yaml", "type": "file"}})
					case "/api/v1/repos/o/r/contents/.hatchery/config.yaml":
						bad := "unknown_key: true\n"
						_ = json.NewEncoder(w).Encode(map[string]any{
							"name": "config.yaml", "type": "file", "encoding": "base64",
							"content": base64.StdEncoding.EncodeToString([]byte(bad)), "size": len(bad),
						})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				},
				wantErr: "parse .hatchery/config.yaml",
			},
			{
				name: "unknown agent filename",
				handler: func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v1/repos/o/r/contents/.hatchery":
						_ = json.NewEncoder(w).Encode([]map[string]any{{"name": "agents", "type": "dir"}})
					case "/api/v1/repos/o/r/contents/.hatchery/agents":
						_ = json.NewEncoder(w).Encode([]map[string]any{{"name": "rogue.md", "type": "file"}})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				},
				wantErr: "unsupported file \"rogue.md\"",
			},
			{
				name: "template delimiters in agent markdown",
				handler: func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v1/repos/o/r/contents/.hatchery":
						_ = json.NewEncoder(w).Encode([]map[string]any{{"name": "agents", "type": "dir"}})
					case "/api/v1/repos/o/r/contents/.hatchery/agents":
						_ = json.NewEncoder(w).Encode([]map[string]any{{"name": "builder.md", "type": "file"}})
					case "/api/v1/repos/o/r/contents/.hatchery/agents/builder.md":
						bad := "Do not inject {{ .Secret }}"
						_ = json.NewEncoder(w).Encode(map[string]any{
							"name": "builder.md", "type": "file", "encoding": "base64",
							"content": base64.StdEncoding.EncodeToString([]byte(bad)), "size": len(bad),
						})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				},
				wantErr: "Go template delimiters",
			},
			{
				name: "symlink agent entry rejected",
				handler: func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v1/repos/o/r/contents/.hatchery":
						_ = json.NewEncoder(w).Encode([]map[string]any{{"name": "agents", "type": "dir"}})
					case "/api/v1/repos/o/r/contents/.hatchery/agents":
						_ = json.NewEncoder(w).Encode([]map[string]any{{"name": "builder.md", "type": "symlink"}})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				},
				wantErr: "symlink",
			},
			{
				name: "oversized config.yaml rejected",
				handler: func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v1/repos/o/r/contents/.hatchery":
						_ = json.NewEncoder(w).Encode([]map[string]any{{"name": "config.yaml", "type": "file"}})
					case "/api/v1/repos/o/r/contents/.hatchery/config.yaml":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"name": "config.yaml", "type": "file", "encoding": "base64",
							"content": "", "size": maxRepoDeltaFileBytes + 1,
						})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				},
				wantErr: "exceeds maximum size",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(tc.handler)
				defer srv.Close()

				reader, err := NewForgejoRepoFileReader(srv.URL, "tok", srv.Client())
				if err != nil {
					t.Fatalf("NewForgejoRepoFileReader: %v", err)
				}
				_, err = LoadRepoProjectDeltaWithReader(context.Background(), reader, "o/r", "main")
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("LoadRepoProjectDeltaWithReader error = %v, want substring %q", err, tc.wantErr)
				}
			})
		}
	})
}

type mapOnlyRepoFileReader map[string][]byte

func (m mapOnlyRepoFileReader) ReadRepoFile(_ context.Context, _, _, filePath string) ([]byte, bool, error) {
	data, ok := m[filePath]
	if !ok {
		return nil, false, nil
	}
	return data, true, nil
}

func TestLoadRepoProjectDelta_DirectReaderAndLocalDirAndResolveContext(t *testing.T) {
	t.Run("direct RepoFileReader without RepoDirLister", func(t *testing.T) {
		reader := mapOnlyRepoFileReader{
			".hatchery/config.yaml":         []byte("verify_command: go test ./...\n"),
			".hatchery/agents/architect.md": []byte("Prefer explicit interfaces over concrete types."),
		}
		rt := Runtime{
			RepoFiles: func(_, _ string) (RepoFileReader, error) { return reader, nil },
		}
		reg := linear.ProjectConfig{
			Repo:       "sachin/demo",
			BaseBranch: "main",
			Platform:   "default",
		}
		pctx, err := rt.ResolveProjectContext(context.Background(), reg, "")
		if err != nil {
			t.Fatalf("ResolveProjectContext: %v", err)
		}
		if pctx.Pack.Config.Name != "default" {
			t.Fatalf("Pack.Config.Name = %q, want default", pctx.Pack.Config.Name)
		}
		if pctx.Effective.VerifyCommand != "go test ./..." {
			t.Fatalf("Effective.VerifyCommand = %q, want go test ./...", pctx.Effective.VerifyCommand)
		}
		if pctx.Delta.AgentGuidance(packs.HatArchitect) != "Prefer explicit interfaces over concrete types." {
			t.Fatalf("unexpected architect delta: %q", pctx.Delta.AgentGuidance(packs.HatArchitect))
		}
	})

	t.Run("zero-value Runtime returns empty delta safely", func(t *testing.T) {
		var rt Runtime
		delta, err := rt.LoadRepoProjectDelta(context.Background(), "sachin/demo", "main")
		if err != nil {
			t.Fatalf("zero Runtime LoadRepoProjectDelta error: %v", err)
		}
		if delta.HasConfig || len(delta.Agents) != 0 {
			t.Fatalf("expected empty delta, got %+v", delta)
		}
	})

	t.Run("local dir ResolveProjectContextFromDir and MergeEffectiveProjectConfig precedence", func(t *testing.T) {
		repoDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(repoDir, "Makefile"), []byte("generate:\n\techo gen\ncheck-fast:\n\techo fast\ncheck:\n\techo full\n"), 0o644); err != nil {
			t.Fatalf("write Makefile: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(repoDir, ".hatchery", "agents"), 0o755); err != nil {
			t.Fatalf("mkdir .hatchery: %v", err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, ".hatchery", "config.yaml"), []byte("fast_verify_command: make fast-repo\nverify_command: make verify-repo\n"), 0o644); err != nil {
			t.Fatalf("write config.yaml: %v", err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, ".hatchery", "agents", "builder.md"), []byte("Use repo-specific SwiftLint rules."), 0o644); err != nil {
			t.Fatalf("write builder.md: %v", err)
		}

		reg := linear.ProjectConfig{
			Repo:          "sachin/polestr",
			Platform:      "ios",
			VerifyCommand: "make verify-registry",
		}
		var rt Runtime
		pctx, err := rt.ResolveProjectContextFromDir(reg, repoDir)
		if err != nil {
			t.Fatalf("ResolveProjectContextFromDir: %v", err)
		}
		// Precedence: Pack (make generate) < Repo (make fast-repo) < Registry (make verify-registry)
		if pctx.Effective.SetupCommand != "make generate" {
			t.Fatalf("SetupCommand = %q, want make generate (from pack)", pctx.Effective.SetupCommand)
		}
		if pctx.Effective.FastVerifyCommand != "make fast-repo" {
			t.Fatalf("FastVerifyCommand = %q, want make fast-repo (from .hatchery/config.yaml)", pctx.Effective.FastVerifyCommand)
		}
		if pctx.Effective.VerifyCommand != "make verify-registry" {
			t.Fatalf("VerifyCommand = %q, want make verify-registry (from registry)", pctx.Effective.VerifyCommand)
		}

		merged, err := rt.MergeEffectiveProjectConfig("ios", reg, pctx.Delta, repoDir)
		if err != nil {
			t.Fatalf("MergeEffectiveProjectConfig: %v", err)
		}
		if merged.VerifyCommand != "make verify-registry" || merged.FastVerifyCommand != "make fast-repo" || merged.SetupCommand != "make generate" {
			t.Fatalf("unexpected MergeEffectiveProjectConfig result: %+v", merged)
		}
	})
}

func TestBuildStagePackContextAndAllPromptDataPackInjection(t *testing.T) {
	store := flowtest.MustTestPrompts(t)
	rt := Runtime{Prompts: store}
	delta := packs.ProjectDelta{
		Agents: map[packs.Hat]string{
			packs.HatArchitect: "ARCH_DELTA_MARKER",
			packs.HatBuilder:   "BUILDER_DELTA_MARKER",
			packs.HatReviewer:  "REVIEWER_DELTA_MARKER",
			packs.HatQA:        "QA_DELTA_MARKER",
		},
	}

	t.Run("hat-neutral stages omit pack guidance and project delta", func(t *testing.T) {
		for _, stage := range []prompts.Name{prompts.Archiver, prompts.Compounder} {
			pc := rt.BuildStagePackContext("ios", delta, stage)
			if pc.PackGuidance != "" || pc.ProjectDelta != "" {
				t.Fatalf("stage %s expected empty PackGuidance/ProjectDelta, got %+v", stage, pc)
			}
		}
	})

	t.Run("RenderStagePrompt composes 3-part prompts across all workflow prompt types", func(t *testing.T) {
		samples := []struct {
			stage      prompts.Name
			data       any
			wantDelta  string
			hatNeutral bool
		}{
			{prompts.Proposer, prompts.ProposerData{IssueID: "SAC-1", Title: "T", Repo: "o/r"}, "ARCH_DELTA_MARKER", false},
			{prompts.ProposalReviewer, prompts.ProposalReviewerData{IssueID: "SAC-1", Title: "T"}, "REVIEWER_DELTA_MARKER", false},
			{prompts.Designer, prompts.DesignerData{IssueID: "SAC-1", Title: "T", Repo: "o/r"}, "ARCH_DELTA_MARKER", false},
			{prompts.DesignReviewer, prompts.DesignReviewerData{IssueID: "SAC-1", Title: "T"}, "REVIEWER_DELTA_MARKER", false},
			{prompts.SpecTasks, prompts.SpecTasksData{IssueID: "SAC-1", Title: "T", Repo: "o/r"}, "ARCH_DELTA_MARKER", false},
			{prompts.SpecTasksReviewer, prompts.SpecTasksReviewerData{IssueID: "SAC-1", Title: "T"}, "REVIEWER_DELTA_MARKER", false},
			{prompts.DemoPlanner, prompts.DemoPlannerData{IssueID: "SAC-1", Title: "T", Repo: "o/r"}, "ARCH_DELTA_MARKER", false},
			{prompts.Implementer, prompts.ImplementerData{IssueID: "SAC-1", Title: "T"}, "BUILDER_DELTA_MARKER", false},
			{prompts.CodeReviewer, prompts.CodeReviewerData{IssueID: "SAC-1", Title: "T", Repo: "o/r"}, "REVIEWER_DELTA_MARKER", false},
			{prompts.DemoVerifier, prompts.DemoVerifierData{IssueID: "SAC-1", Title: "T", Repo: "o/r"}, "REVIEWER_DELTA_MARKER", false},
			{prompts.Archiver, prompts.ArchiverData{IssueID: "SAC-1", Title: "T", Repo: "o/r"}, "", true},
			{prompts.CIFixer, prompts.CIFixerData{IssueID: "SAC-1", Title: "T"}, "BUILDER_DELTA_MARKER", false},
			{prompts.PRFeedback, prompts.PRFeedbackData{IssueID: "SAC-1", Title: "T"}, "BUILDER_DELTA_MARKER", false},
			{prompts.BugReproducer, prompts.BugReproducerData{IssueID: "SAC-1", Title: "T", Repo: "o/r"}, "QA_DELTA_MARKER", false},
			{prompts.BugFixer, prompts.BugFixerData{IssueID: "SAC-1", Title: "T", Repo: "o/r"}, "BUILDER_DELTA_MARKER", false},
			{prompts.BugReviewer, prompts.BugReviewerData{IssueID: "SAC-1", Title: "T", Repo: "o/r"}, "REVIEWER_DELTA_MARKER", false},
			{prompts.BugVerifier, prompts.BugVerifierData{Repo: "o/r", BaseBranch: "main"}, "QA_DELTA_MARKER", false},
			{prompts.ExploratoryTester, prompts.ExploratoryTesterData{Repo: "o/r", BaseBranch: "main"}, "QA_DELTA_MARKER", false},
			{prompts.Compounder, prompts.CompounderData{Repo: "o/r", BaseBranch: "main"}, "", true},
			{prompts.FeedbackTriager, prompts.FeedbackTriagerData{Project: "polestr", Repo: "o/r"}, "QA_DELTA_MARKER", false},
			{prompts.EpicPlanner, prompts.EpicPlannerData{EpicID: "SAC-531", EpicTitle: "Packs", Repo: "o/r"}, "ARCH_DELTA_MARKER", false},
		}

		for _, tc := range samples {
			t.Run(string(tc.stage), func(t *testing.T) {
				out, err := rt.RenderStagePrompt(tc.stage, tc.data, "ios", delta)
				if err != nil {
					t.Fatalf("RenderStagePrompt(%s): %v", tc.stage, err)
				}
				if tc.hatNeutral {
					if strings.Contains(out, "## Platform Pack Guidance") || strings.Contains(out, "## Project Delta") {
						t.Fatalf("hat-neutral stage %s unexpectedly received pack/delta sections:\n%s", tc.stage, out)
					}
					return
				}
				if !strings.Contains(out, "## Platform Pack Guidance (platform: ios)") {
					t.Fatalf("stage %s missing iOS pack guidance header:\n%s", tc.stage, out)
				}
				if !strings.Contains(out, "<project_delta>\n"+tc.wantDelta+"\n</project_delta>") {
					t.Fatalf("stage %s missing fenced project delta %q:\n%s", tc.stage, tc.wantDelta, out)
				}
			})
		}
	})

	t.Run("promptPackContext always resolves from EffectivePlatform without transitional short-circuit", func(t *testing.T) {
		inferredIOS := DevFlowState{
			IssueID:    "SAC-554",
			Title:      "Inferred iOS state",
			Repo:       "sachin/polestr",
			CodeRunner: "macos",
		}
		implData := inferredIOS.ImplementerPromptData("")
		if implData.Platform != "ios" || !strings.Contains(implData.PackGuidance, "iOS Platform Pack — Builder Guide") {
			t.Fatalf("expected inferred-iOS ImplementerPromptData to carry iOS builder pack, got %+v", implData.PackContext)
		}
		defaultState := DevFlowState{
			IssueID: "SAC-554",
			Title:   "Default state",
			Repo:    "sachin/hatchery-test",
		}
		defData := defaultState.ImplementerPromptData("")
		if defData.Platform != "default" || strings.TrimSpace(defData.PackGuidance) == "" {
			t.Fatalf("expected default ImplementerPromptData to carry default builder pack, got %+v", defData.PackContext)
		}
	})

	t.Run("LoadAndApplyProjectDelta merges repo config beneath operator overrides and stays no-op when RepoFiles is nil", func(t *testing.T) {
		noReaderState := DevFlowState{
			IssueID: "SAC-554",
			Repo:    "sachin/hatchery-test",
		}
		if err := (Runtime{}).LoadAndApplyProjectDelta(context.Background(), &noReaderState); err != nil {
			t.Fatalf("LoadAndApplyProjectDelta with nil RepoFiles: %v", err)
		}
		if noReaderState.Platform != "default" || noReaderState.CIMode != "" || noReaderState.HasProjectDelta() {
			t.Fatalf("unexpected zero-reader state: platform=%q ci=%q delta=%+v", noReaderState.Platform, noReaderState.CIMode, noReaderState.ProjectDelta)
		}

		reader := mapOnlyRepoFileReader{
			".hatchery/config.yaml":       []byte("setup_command: make repo-setup\nfast_verify_command: make repo-fast\nverify_command: make repo-verify\nui_design:\n  design_system_path: docs/design/ds.md\n  mockup_viewport: 402x874\n"),
			".hatchery/agents/builder.md": []byte("Run make generate after adding files."),
		}
		rtWithReader := Runtime{
			RepoFiles: func(_, _ string) (RepoFileReader, error) { return reader, nil },
		}
		iosState := DevFlowState{
			IssueID:       "SAC-554",
			Repo:          "sachin/polestr",
			BaseBranch:    "main",
			Platform:      "ios",
			VerifyCommand: "make operator-verify",
			UIDesign:      linear.UIDesignConfig{Enabled: true},
		}
		if err := rtWithReader.LoadAndApplyProjectDelta(context.Background(), &iosState); err != nil {
			t.Fatalf("LoadAndApplyProjectDelta with reader: %v", err)
		}
		if iosState.SetupCommand != "make repo-setup" || iosState.FastVerifyCommand != "make repo-fast" || iosState.VerifyCommand != "make operator-verify" {
			t.Fatalf("unexpected merged commands: setup=%q fast=%q verify=%q", iosState.SetupCommand, iosState.FastVerifyCommand, iosState.VerifyCommand)
		}
		if iosState.UIDesign.DesignSystemPath != "docs/design/ds.md" || iosState.UIDesign.MockupViewport != "402x874" || !iosState.HasMobbinUIDesign() {
			t.Fatalf("unexpected merged UIDesign: %+v", iosState.UIDesign)
		}
		if iosState.ProjectDelta.AgentGuidance(packs.HatBuilder) != "Run make generate after adding files." {
			t.Fatalf("unexpected builder delta: %q", iosState.ProjectDelta.AgentGuidance(packs.HatBuilder))
		}
	})
}
