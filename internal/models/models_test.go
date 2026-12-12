package models

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestDefaultAndFallbackConfigs(t *testing.T) {
	def := DefaultConfig()
	if err := Validate(def); err != nil {
		t.Fatalf("DefaultConfig() failed Validate: %v", err)
	}
	if def.Version != 1 {
		t.Fatalf("DefaultConfig().Version = %d, want 1", def.Version)
	}
	if len(def.Catalog) != 9 {
		t.Fatalf("len(DefaultConfig().Catalog) = %d, want 9", len(def.Catalog))
	}
	if def.Envs[EnvProd].ActiveProfile != ProfileMeliousReviews || def.Envs[EnvStaging].ActiveProfile != ProfileMeliousReviews {
		t.Fatalf("unexpected default env profiles: %+v", def.Envs)
	}

	fb := BuiltInFallbackConfig()
	if err := Validate(fb); err != nil {
		t.Fatalf("BuiltInFallbackConfig() failed Validate: %v", err)
	}
	if fb.Envs[EnvProd].ActiveProfile != ProfileAllUltra || fb.Envs[EnvStaging].ActiveProfile != ProfileAllUltra {
		t.Fatalf("unexpected fallback env profiles: %+v", fb.Envs)
	}

	// Verify backward-compatible all-ultra defaults for every workflow role.
	wantFallback := map[string]string{
		RolePlanner:           "ultra/gemini-4-carbon-high",
		RoleProposer:          "ultra/gemini-4-carbon-high",
		RoleDesigner:          "ultra/gemini-4-carbon-high",
		RoleSpecTasks:         "ultra/gemini-4-carbon-high",
		RolePlanReviewer:      "ultra/claude-opus-5-5-high",
		RoleProposalReviewer:  "ultra/claude-opus-5-5-high",
		RoleDesignReviewer:    "ultra/claude-opus-5-5-high",
		RoleSpecTasksReviewer: "ultra/claude-opus-5-5-high",
		RoleDemoPlanner:       "ultra/claude-opus-5-5-high",
		RoleDemoVerifier:      "ultra/claude-opus-5-5-high",
		RoleImplementer:       "ultra/gemini-4-neon-high",
		RoleCodeReviewer:      "ultra/claude-sonnet-5-5-high",
		RoleBugReviewer:       "ultra/claude-sonnet-5-5-high",
		RoleArchiver:          "ultra/gemini-4-neon-high",
		RoleCIFixer:           "ultra/gemini-4-neon-high",
		RoleBugReproducer:     "ultra/gemini-4-neon-high",
		RoleBugFixer:          "ultra/gemini-4-neon-high",
		RoleExploratoryTester: "ultra/gemini-4-neon-high",
		RoleBugVerifier:       "ultra/gemini-4-neon-high",
		RoleCompounder:        "ultra/gemini-4-neon-high",
		RoleFeedbackTriager:   "ultra/gemini-4-neon-high",
		RoleEpicPlanner:       "ultra/gemini-4-carbon-high",
	}
	for _, role := range AllRoles() {
		got, err := ResolveRole(fb, ResolveInput{Env: EnvProd, Role: role})
		if err != nil {
			t.Fatalf("ResolveRole(fallback, %q) error: %v", role, err)
		}
		if got.ID != wantFallback[role] {
			t.Errorf("fallback role %q = %q, want %q", role, got.ID, wantFallback[role])
		}
		if got.Runner != RunnerAgy || got.Credential != CredentialAgy {
			t.Errorf("fallback role %q runner/cred = (%q, %q), want (%q, %q)", role, got.Runner, got.Credential, RunnerAgy, CredentialAgy)
		}
	}
}

func TestExampleModelsJSONMatchesDefaultConfig(t *testing.T) {
	examplePath := filepath.Join("..", "..", "deploy", "models.example.json")
	cfg, fromFile, err := Load(examplePath)
	if err != nil {
		t.Fatalf("Load(%q) error: %v", examplePath, err)
	}
	if !fromFile {
		t.Fatalf("Load(%q) fromFile = false, want true", examplePath)
	}
	if err := Validate(cfg); err != nil {
		t.Fatalf("Validate(example) error: %v", err)
	}
	if !reflect.DeepEqual(cfg, DefaultConfig()) {
		t.Fatalf("deploy/models.example.json differs from DefaultConfig():\ngot:  %+v\nwant: %+v", cfg, DefaultConfig())
	}
}

func TestNormalizeModelID(t *testing.T) {
	tests := []struct {
		raw           string
		wantProv      string
		wantSlug      string
		wantCanonical string
	}{
		{"gemini-4-neon-high", "ultra", "gemini-4-neon-high", "ultra/gemini-4-neon-high"},
		{"  gemini-4-carbon-high  ", "ultra", "gemini-4-carbon-high", "ultra/gemini-4-carbon-high"},
		{"ultra/claude-opus-5-5-high", "ultra", "claude-opus-5-5-high", "ultra/claude-opus-5-5-high"},
		{"melious/glm-5.3-flash", "melious", "glm-5.3-flash", "melious/glm-5.3-flash"},
		{"", "", "", ""},
		{"   ", "", "", ""},
		{"/missing-provider", "", "missing-provider", ""},
		{"ultra/", "ultra", "", ""},
	}
	for _, tc := range tests {
		prov, slug, canonical := NormalizeModelID(tc.raw)
		if prov != tc.wantProv || slug != tc.wantSlug || canonical != tc.wantCanonical {
			t.Errorf("NormalizeModelID(%q) = (%q, %q, %q), want (%q, %q, %q)",
				tc.raw, prov, slug, canonical, tc.wantProv, tc.wantSlug, tc.wantCanonical)
		}
	}
}

func TestRequiresVision(t *testing.T) {
	for _, visionRole := range []string{RoleDemoVerifier, RoleFeedbackTriager, "  feedback_triager  "} {
		if !RequiresVision(visionRole) {
			t.Fatalf("RequiresVision(%q) = false, want true", visionRole)
		}
	}
	for _, role := range AllRoles() {
		if role == RoleDemoVerifier || role == RoleFeedbackTriager {
			continue
		}
		if RequiresVision(role) {
			t.Errorf("RequiresVision(%q) = true, want false", role)
		}
	}
}

func TestValidateRejectsInvalidConfigs(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{
			name:    "version zero",
			mutate:  func(c *Config) { c.Version = 0 },
			wantErr: "version must be >= 1",
		},
		{
			name:    "missing providers",
			mutate:  func(c *Config) { c.Providers = nil },
			wantErr: "at least one provider",
		},
		{
			name:    "missing catalog",
			mutate:  func(c *Config) { c.Catalog = nil },
			wantErr: "at least one catalog model",
		},
		{
			name:    "missing profiles",
			mutate:  func(c *Config) { c.Profiles = nil },
			wantErr: "at least one profile",
		},
		{
			name:    "missing envs",
			mutate:  func(c *Config) { c.Envs = nil },
			wantErr: "at least one environment",
		},
		{
			name: "unknown runner",
			mutate: func(c *Config) {
				p := c.Providers[ProviderMelious]
				p.Runner = "codex"
				c.Providers[ProviderMelious] = p
			},
			wantErr: "unsupported runner",
		},
		{
			name: "unsupported credential",
			mutate: func(c *Config) {
				p := c.Providers[ProviderMelious]
				p.Credential = "openai"
				c.Providers[ProviderMelious] = p
			},
			wantErr: "unsupported credential",
		},
		{
			name: "unqualified catalog ID",
			mutate: func(c *Config) {
				c.Catalog["gemini-4-neon-high"] = c.Catalog["ultra/gemini-4-neon-high"]
			},
			wantErr: "invalid catalog model ID",
		},
		{
			name: "catalog unknown provider",
			mutate: func(c *Config) {
				c.Catalog["openai/gpt-5"] = ModelSpec{
					Label:           "GPT-5",
					InputModalities: []string{ModalityText},
					ContextWindow:   128000,
				}
			},
			wantErr: "unknown provider",
		},
		{
			name: "negative context window",
			mutate: func(c *Config) {
				m := c.Catalog["melious/glm-5.3"]
				m.ContextWindow = -1
				c.Catalog["melious/glm-5.3"] = m
			},
			wantErr: "negative context_window",
		},
		{
			name: "negative pricing",
			mutate: func(c *Config) {
				m := c.Catalog["melious/glm-5.3"]
				m.Pricing.Output = -0.5
				c.Catalog["melious/glm-5.3"] = m
			},
			wantErr: "invalid pricing.output",
		},
		{
			name: "NaN pricing",
			mutate: func(c *Config) {
				m := c.Catalog["melious/glm-5.3"]
				m.Pricing.Input = math.NaN()
				c.Catalog["melious/glm-5.3"] = m
			},
			wantErr: "invalid pricing.input",
		},
		{
			name: "missing modalities",
			mutate: func(c *Config) {
				m := c.Catalog["melious/glm-5.3"]
				m.InputModalities = nil
				c.Catalog["melious/glm-5.3"] = m
			},
			wantErr: "at least one input modality",
		},
		{
			name: "unknown role in profile",
			mutate: func(c *Config) {
				c.Profiles[ProfileMeliousReviews]["not_a_role"] = "melious/glm-5.3"
			},
			wantErr: "unknown role",
		},
		{
			name: "unknown model in profile",
			mutate: func(c *Config) {
				c.Profiles[ProfileMeliousReviews][RoleCodeReviewer] = "melious/does-not-exist"
			},
			wantErr: "unknown model",
		},
		{
			name: "unknown active_profile",
			mutate: func(c *Config) {
				env := c.Envs[EnvProd]
				env.ActiveProfile = "missing-profile"
				c.Envs[EnvProd] = env
			},
			wantErr: "unknown active_profile",
		},
		{
			name: "vision guardrail in profile",
			mutate: func(c *Config) {
				c.Profiles[ProfileMeliousReviews][RoleDemoVerifier] = "melious/glm-5.3"
			},
			wantErr: `requires "image" modality`,
		},
		{
			name: "vision guardrail in role_overrides",
			mutate: func(c *Config) {
				env := c.Envs[EnvProd]
				env.RoleOverrides[RoleDemoVerifier] = "melious/glm-5.3"
				c.Envs[EnvProd] = env
			},
			wantErr: `requires "image" modality`,
		},
		{
			name: "vision guardrail in project_overrides",
			mutate: func(c *Config) {
				env := c.Envs[EnvStaging]
				env.ProjectOverrides["hatchery-test"] = map[string]string{
					RoleDemoVerifier: "melious/glm-5.3",
				}
				c.Envs[EnvStaging] = env
			},
			wantErr: `requires "image" modality`,
		},
		{
			name: "feedback_triager vision guardrail in profile",
			mutate: func(c *Config) {
				c.Profiles[ProfileMeliousReviews][RoleFeedbackTriager] = "melious/glm-5.3"
			},
			wantErr: `requires "image" modality`,
		},
		{
			name: "feedback_triager vision guardrail in role_overrides",
			mutate: func(c *Config) {
				env := c.Envs[EnvProd]
				env.RoleOverrides[RoleFeedbackTriager] = "melious/glm-5.3"
				c.Envs[EnvProd] = env
			},
			wantErr: `requires "image" modality`,
		},
		{
			name: "feedback_triager vision guardrail in project_overrides",
			mutate: func(c *Config) {
				env := c.Envs[EnvStaging]
				env.ProjectOverrides["polestr"] = map[string]string{
					RoleFeedbackTriager: "melious/glm-5.3",
				}
				c.Envs[EnvStaging] = env
			},
			wantErr: `requires "image" modality`,
		},
		{
			name: "duplicate case-insensitive project_overrides",
			mutate: func(c *Config) {
				env := c.Envs[EnvProd]
				env.ProjectOverrides["Hatchery"] = map[string]string{RoleImplementer: "ultra/gemini-4-neon-high"}
				env.ProjectOverrides["hatchery"] = map[string]string{RoleImplementer: "ultra/gemini-4-carbon-high"}
				c.Envs[EnvProd] = env
			},
			wantErr: "duplicate case-insensitive project_overrides",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.mutate(&cfg)
			err := Validate(cfg)
			if err == nil {
				t.Fatalf("Validate() succeeded, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate() error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestResolveRoleSixLayerPrecedence(t *testing.T) {
	cfg := DefaultConfig()
	prod := cfg.Envs[EnvProd]
	prod.ActiveProfile = ProfileMeliousReviews // Layer 5: code_reviewer = melious/glm-5.3
	prod.RoleOverrides[RoleCodeReviewer] = "melious/kimi-k2.6"
	prod.ProjectOverrides["Hatchery-Test"] = map[string]string{
		RoleCodeReviewer: "melious/kimi-k2.7-code",
	}
	cfg.Envs[EnvProd] = prod

	// Layer 1: PayloadOverrides wins over everything.
	got, err := ResolveRole(cfg, ResolveInput{
		Env:              EnvProd,
		Project:          "hatchery-test",
		Role:             RoleCodeReviewer,
		PayloadOverrides: map[string]string{RoleCodeReviewer: "ultra/claude-opus-5-5-high"},
		ProjectModels:    map[string]string{RoleCodeReviewer: "ultra/gemini-4-hydrogen-high"},
	})
	if err != nil {
		t.Fatalf("Layer 1 error: %v", err)
	}
	if got.ID != "ultra/claude-opus-5-5-high" || got.Runner != RunnerAgy || got.Credential != CredentialAgy {
		t.Fatalf("Layer 1 got %+v, want ultra/claude-opus-5-5-high", got)
	}

	// Layer 2: models.json envs[env].project_overrides[project] (case-insensitive) beats ProjectModels.
	got, err = ResolveRole(cfg, ResolveInput{
		Env:           EnvProd,
		Project:       "hatchery-test",
		Role:          RoleCodeReviewer,
		ProjectModels: map[string]string{RoleCodeReviewer: "ultra/gemini-4-hydrogen-high"},
	})
	if err != nil {
		t.Fatalf("Layer 2 error: %v", err)
	}
	if got.ID != "melious/kimi-k2.7-code" || got.Runner != RunnerOpenCode || got.Credential != CredentialMelious {
		t.Fatalf("Layer 2 got %+v, want melious/kimi-k2.7-code", got)
	}

	// Layer 3: projects.json ProjectModels beats RoleOverrides.
	got, err = ResolveRole(cfg, ResolveInput{
		Env:           EnvProd,
		Project:       "other-project",
		Role:          RoleCodeReviewer,
		ProjectModels: map[string]string{RoleCodeReviewer: "ultra/gemini-4-hydrogen-high"},
	})
	if err != nil {
		t.Fatalf("Layer 3 error: %v", err)
	}
	if got.ID != "ultra/gemini-4-hydrogen-high" {
		t.Fatalf("Layer 3 got %q, want ultra/gemini-4-hydrogen-high", got.ID)
	}

	// Layer 4: models.json envs[env].role_overrides beats ActiveProfile.
	got, err = ResolveRole(cfg, ResolveInput{
		Env:     EnvProd,
		Project: "other-project",
		Role:    RoleCodeReviewer,
	})
	if err != nil {
		t.Fatalf("Layer 4 error: %v", err)
	}
	if got.ID != "melious/kimi-k2.6" {
		t.Fatalf("Layer 4 got %q, want melious/kimi-k2.6", got.ID)
	}

	// Layer 5: ActiveProfile beats compiled all-ultra fallback.
	delete(cfg.Envs[EnvProd].RoleOverrides, RoleCodeReviewer)
	got, err = ResolveRole(cfg, ResolveInput{
		Env:     EnvProd,
		Project: "other-project",
		Role:    RoleCodeReviewer,
	})
	if err != nil {
		t.Fatalf("Layer 5 error: %v", err)
	}
	if got.ID != "melious/glm-5.3" {
		t.Fatalf("Layer 5 got %q, want melious/glm-5.3", got.ID)
	}

	// Layer 6: Compiled all-ultra fallback when profile omits the role.
	delete(cfg.Profiles[ProfileMeliousReviews], RoleCodeReviewer)
	got, err = ResolveRole(cfg, ResolveInput{
		Env:     EnvProd,
		Project: "other-project",
		Role:    RoleCodeReviewer,
	})
	if err != nil {
		t.Fatalf("Layer 6 error: %v", err)
	}
	if got.ID != "ultra/claude-sonnet-5-5-high" {
		t.Fatalf("Layer 6 got %q, want ultra/claude-sonnet-5-5-high", got.ID)
	}

	// Layer 6 also works on zero-value Config{}.
	got, err = ResolveRole(Config{}, ResolveInput{Role: RoleDemoVerifier})
	if err != nil {
		t.Fatalf("zero Config Layer 6 error: %v", err)
	}
	if got.ID != "ultra/claude-opus-5-5-high" || got.Runner != RunnerAgy {
		t.Fatalf("zero Config Layer 6 got %+v", got)
	}

	// Epic planner defaults to primary high-reasoning planner model across DefaultConfig, legacy profiles omitting epic_planner, and overrides.
	defCfg := DefaultConfig()
	epicDefault, err := ResolveRole(defCfg, ResolveInput{Env: EnvProd, Role: RoleEpicPlanner})
	if err != nil {
		t.Fatalf("ResolveRole(DefaultConfig, epic_planner) error: %v", err)
	}
	if epicDefault.ID != "ultra/gemini-4-carbon-high" || epicDefault.Runner != RunnerAgy || epicDefault.Credential != CredentialAgy {
		t.Fatalf("DefaultConfig epic_planner = %+v, want ultra/gemini-4-carbon-high", epicDefault)
	}
	delete(defCfg.Profiles[ProfileMeliousReviews], RoleEpicPlanner)
	epicFallback, err := ResolveRole(defCfg, ResolveInput{Env: EnvProd, Role: RoleEpicPlanner})
	if err != nil || epicFallback.ID != "ultra/gemini-4-carbon-high" {
		t.Fatalf("legacy profile omitting epic_planner = (%+v, %v), want ultra/gemini-4-carbon-high", epicFallback, err)
	}
	epicOverride, err := ResolveRole(DefaultConfig(), ResolveInput{
		Env:              EnvProd,
		Role:             RoleEpicPlanner,
		PayloadOverrides: map[string]string{RoleEpicPlanner: "melious/glm-5.3"},
	})
	if err != nil || epicOverride.ID != "melious/glm-5.3" || epicOverride.Runner != RunnerOpenCode {
		t.Fatalf("epic_planner text-only override = (%+v, %v), want melious/glm-5.3 via opencode", epicOverride, err)
	}
}

func TestResolveRoleLeafParentInheritance(t *testing.T) {
	cfg := DefaultConfig()
	prod := cfg.Envs[EnvProd]
	prod.RoleOverrides[RoleProposer] = "ultra/gemini-4-hydrogen-high"
	prod.RoleOverrides[RoleProposalReviewer] = "ultra/claude-sonnet-5-5-high"
	cfg.Envs[EnvProd] = prod

	// Parent in higher layer (PayloadOverrides) beats leaf in lower layer (RoleOverrides).
	for _, leaf := range []string{RoleProposer, RoleDesigner, RoleSpecTasks} {
		got, err := ResolveRole(cfg, ResolveInput{
			Env:              EnvProd,
			Role:             leaf,
			PayloadOverrides: map[string]string{RolePlanner: "ultra/gemini-4-neon-high"},
		})
		if err != nil {
			t.Fatalf("ResolveRole(%q) error: %v", leaf, err)
		}
		if got.ID != "ultra/gemini-4-neon-high" {
			t.Errorf("leaf %q inherited from PayloadOverrides.planner = %q, want ultra/gemini-4-neon-high", leaf, got.ID)
		}
	}

	// Explicit leaf in same layer beats parent in same layer.
	got, err := ResolveRole(cfg, ResolveInput{
		Env:  EnvProd,
		Role: RoleDesigner,
		PayloadOverrides: map[string]string{
			RolePlanner:  "ultra/gemini-4-neon-high",
			RoleDesigner: "ultra/claude-opus-5-5-high",
		},
	})
	if err != nil {
		t.Fatalf("ResolveRole(designer) error: %v", err)
	}
	if got.ID != "ultra/claude-opus-5-5-high" {
		t.Fatalf("explicit leaf designer = %q, want ultra/claude-opus-5-5-high", got.ID)
	}

	// Reviewer leaf roles inherit plan_reviewer within the same layer before falling down.
	for _, leaf := range []string{RoleProposalReviewer, RoleDesignReviewer, RoleSpecTasksReviewer} {
		got, err := ResolveRole(cfg, ResolveInput{
			Env:              EnvProd,
			Role:             leaf,
			PayloadOverrides: map[string]string{RolePlanReviewer: "melious/kimi-k2.7-code"},
		})
		if err != nil {
			t.Fatalf("ResolveRole(%q) error: %v", leaf, err)
		}
		if got.ID != "melious/kimi-k2.7-code" {
			t.Errorf("reviewer leaf %q = %q, want melious/kimi-k2.7-code", leaf, got.ID)
		}
	}

	// Without higher override, design_reviewer falls through to profile's plan_reviewer (melious/glm-5.3).
	got, err = ResolveRole(cfg, ResolveInput{Env: EnvProd, Role: RoleDesignReviewer})
	if err != nil {
		t.Fatalf("ResolveRole(design_reviewer) error: %v", err)
	}
	if got.ID != "melious/glm-5.3" {
		t.Fatalf("design_reviewer from profile = %q, want melious/glm-5.3", got.ID)
	}
}

func TestResolveRoleLegacyUnqualifiedAndVisionGuardrail(t *testing.T) {
	cfg := DefaultConfig()

	// Legacy unqualified catalog model resolves transparently to ultra/*.
	got, err := ResolveRole(cfg, ResolveInput{
		Env:              EnvProd,
		Role:             RoleImplementer,
		PayloadOverrides: map[string]string{RoleImplementer: "gemini-4-carbon-high"},
	})
	if err != nil {
		t.Fatalf("legacy qualified resolution error: %v", err)
	}
	if got.ID != "ultra/gemini-4-carbon-high" || got.Provider != ProviderUltra || got.Slug != "gemini-4-carbon-high" || got.Runner != RunnerAgy {
		t.Fatalf("unexpected legacy resolved model: %+v", got)
	}

	// Custom uncataloged legacy ultra slug succeeds and assumes ["text", "image"] (even for demo_verifier).
	got, err = ResolveRole(cfg, ResolveInput{
		Env:              EnvProd,
		Role:             RoleDemoVerifier,
		PayloadOverrides: map[string]string{RoleDemoVerifier: "gemini-pro-custom"},
	})
	if err != nil {
		t.Fatalf("custom ultra demo_verifier error: %v", err)
	}
	if got.ID != "ultra/gemini-pro-custom" || got.Runner != RunnerAgy || !hasModality(got.InputModalities, ModalityImage) {
		t.Fatalf("unexpected custom ultra resolution: %+v", got)
	}

	// Vision guardrail blocks text-only melious/glm-5.3 on demo_verifier and feedback_triager.
	for _, visionRole := range []string{RoleDemoVerifier, RoleFeedbackTriager} {
		_, err = ResolveRole(cfg, ResolveInput{
			Env:              EnvProd,
			Role:             visionRole,
			PayloadOverrides: map[string]string{visionRole: "melious/glm-5.3"},
		})
		if err == nil || !strings.Contains(err.Error(), `requires "image" modality`) {
			t.Fatalf("expected vision guardrail error for melious/glm-5.3 on %s, got: %v", visionRole, err)
		}
	}

	// Vision guardrail accepts vision-capable Melious and Ultra models on demo_verifier and feedback_triager.
	for _, visionRole := range []string{RoleDemoVerifier, RoleFeedbackTriager} {
		for _, modelID := range []string{"melious/glm-5.3-flash", "melious/kimi-k2.7-code", "ultra/gemini-4-neon-high", "ultra/gemini-4-carbon-high"} {
			res, err := ResolveRole(cfg, ResolveInput{
				Env:              EnvProd,
				Role:             visionRole,
				PayloadOverrides: map[string]string{visionRole: modelID},
			})
			if err != nil {
				t.Fatalf("expected %q to be accepted on %s, got error: %v", modelID, visionRole, err)
			}
			if res.ID != modelID {
				t.Errorf("resolved ID for %s = %q, want %q", visionRole, res.ID, modelID)
			}
		}
	}

	// Uncataloged non-ultra model fails closed.
	if _, err := ResolveRole(cfg, ResolveInput{
		Env:              EnvProd,
		Role:             RoleCodeReviewer,
		PayloadOverrides: map[string]string{RoleCodeReviewer: "melious/nonexistent"},
	}); err == nil {
		t.Fatalf("expected error for unknown melious catalog model")
	}

	// Unknown provider fails closed.
	if _, err := ResolveRole(cfg, ResolveInput{
		Env:              EnvProd,
		Role:             RoleCodeReviewer,
		PayloadOverrides: map[string]string{RoleCodeReviewer: "openai/gpt-5"},
	}); err == nil {
		t.Fatalf("expected error for unknown provider")
	}

	// Unknown role fails closed.
	if _, err := ResolveRole(cfg, ResolveInput{Env: EnvProd, Role: "mystery_role"}); err == nil {
		t.Fatalf("expected error for unknown role")
	}

	// Mutating returned InputModalities does not mutate cfg.Catalog.
	res, err := ResolveRole(cfg, ResolveInput{Env: EnvProd, Role: RoleDemoVerifier})
	if err != nil {
		t.Fatalf("ResolveRole(demo_verifier) error: %v", err)
	}
	res.InputModalities[0] = "corrupted"
	if cfg.Catalog["melious/glm-5.3-flash"].InputModalities[0] != ModalityText {
		t.Fatalf("mutating ResolvedModel.InputModalities corrupted cfg.Catalog")
	}
}

func TestPricingForModel(t *testing.T) {
	cfg := DefaultConfig()

	p, ok := PricingForModel(cfg, "ultra/gemini-4-carbon-high")
	if !ok || p.Input != 1.25 || p.Output != 10.00 || p.Thinking != 10.00 || p.CacheRead != 0.31 {
		t.Fatalf("PricingForModel(ultra/gemini-4-carbon-high) = (%+v, %v)", p, ok)
	}

	// Legacy unqualified Ultra ID.
	p, ok = PricingForModel(cfg, "gemini-4-neon-high")
	if !ok || p.Input != 0.50 || p.Output != 3.00 || p.CacheRead != 0.125 {
		t.Fatalf("PricingForModel(gemini-4-neon-high) = (%+v, %v)", p, ok)
	}

	// Canonical Melious ID and unique bare Melious slug.
	p, ok = PricingForModel(cfg, "melious/glm-5.3-flash")
	if !ok || p.Input != 0.11 || p.Output != 0.43 || p.CacheRead != 0.02 {
		t.Fatalf("PricingForModel(melious/glm-5.3-flash) = (%+v, %v)", p, ok)
	}
	p, ok = PricingForModel(cfg, "glm-5.3")
	if !ok || p.Input != 1.08 || p.Output != 3.24 || p.CacheRead != 0.22 {
		t.Fatalf("PricingForModel(glm-5.3) = (%+v, %v)", p, ok)
	}

	// Unknown model returns false.
	if _, ok := PricingForModel(cfg, "melious/unknown"); ok {
		t.Fatalf("expected ok=false for unknown model")
	}
	if _, ok := PricingForModel(cfg, ""); ok {
		t.Fatalf("expected ok=false for empty model")
	}
}

func TestLoadMissingInvalidAndValid(t *testing.T) {
	// Blank path returns built-in fallback with fromFile=false.
	cfg, fromFile, err := Load("  ")
	if err != nil || fromFile || cfg.Envs[EnvProd].ActiveProfile != ProfileAllUltra {
		t.Fatalf("Load(blank) = (%+v, %v, %v)", cfg, fromFile, err)
	}

	// Missing file returns built-in fallback with fromFile=false.
	missingPath := filepath.Join(t.TempDir(), "does-not-exist.json")
	cfg, fromFile, err = Load(missingPath)
	if err != nil || fromFile || cfg.Envs[EnvProd].ActiveProfile != ProfileAllUltra {
		t.Fatalf("Load(missing) = (%+v, %v, %v)", cfg, fromFile, err)
	}

	// Unknown JSON field rejected.
	unknownFieldPath := filepath.Join(t.TempDir(), "unknown.json")
	if err := os.WriteFile(unknownFieldPath, []byte(`{"version": 1, "extra_field": true}`), 0o600); err != nil {
		t.Fatalf("write unknown.json: %v", err)
	}
	if _, _, err := Load(unknownFieldPath); err == nil {
		t.Fatalf("Load(unknown field) succeeded, want error")
	}

	// Trailing garbage rejected.
	trailingPath := filepath.Join(t.TempDir(), "trailing.json")
	validExample, err := os.ReadFile(filepath.Join("..", "..", "deploy", "models.example.json"))
	if err != nil {
		t.Fatalf("read example: %v", err)
	}
	if err := os.WriteFile(trailingPath, append(validExample, []byte(" {}")...), 0o600); err != nil {
		t.Fatalf("write trailing.json: %v", err)
	}
	if _, _, err := Load(trailingPath); err == nil {
		t.Fatalf("Load(trailing data) succeeded, want error")
	}

	// Valid file returns parsed config with fromFile=true.
	validPath := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(validPath, validExample, 0o644); err != nil {
		t.Fatalf("write valid models.json: %v", err)
	}
	loaded, fromFile, err := Load(validPath)
	if err != nil || !fromFile {
		t.Fatalf("Load(valid) = (fromFile=%v, err=%v)", fromFile, err)
	}
	if !reflect.DeepEqual(loaded, DefaultConfig()) {
		t.Fatalf("Load(valid) mismatch with DefaultConfig")
	}
}

func TestSaveAtomicVersioningPermissionsAndConflict(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "models.json")

	// Creating a non-existent file with expectedVersion != 0 returns ErrVersionConflict.
	if _, err := SaveAtomic(path, DefaultConfig(), 1); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("SaveAtomic(missing, expected=1) error = %v, want ErrVersionConflict", err)
	}
	if _, err := SaveAtomic("   ", DefaultConfig(), 0); err == nil {
		t.Fatalf("SaveAtomic(blank path) succeeded, want error")
	}
	if _, err := SaveAtomic(path, DefaultConfig(), -1); err == nil {
		t.Fatalf("SaveAtomic(negative expectedVersion) succeeded, want error")
	}

	// Creating with expectedVersion == 0 succeeds and sets Version = 1 with mode 0644.
	saved1, err := SaveAtomic(path, DefaultConfig(), 0)
	if err != nil {
		t.Fatalf("SaveAtomic(create) error: %v", err)
	}
	if saved1.Version != 1 {
		t.Fatalf("saved1.Version = %d, want 1", saved1.Version)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%q): %v", path, err)
	}
	if perm := info.Mode().Perm(); perm != 0o644 {
		t.Fatalf("file mode = %04o, want 0644", perm)
	}

	// Ensure no leftover temp files remain in target directory.
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "models.json" {
		t.Fatalf("unexpected directory entries after SaveAtomic: %v", entries)
	}

	// Update with matching expectedVersion == 1 bumps Version to 2.
	updated := saved1
	prod := updated.Envs[EnvProd]
	prod.ActiveProfile = ProfileAllUltra
	updated.Envs[EnvProd] = prod

	saved2, err := SaveAtomic(path, updated, 1)
	if err != nil {
		t.Fatalf("SaveAtomic(update v1->v2) error: %v", err)
	}
	if saved2.Version != 2 {
		t.Fatalf("saved2.Version = %d, want 2", saved2.Version)
	}

	// Stale expectedVersion == 1 returns ErrVersionConflict without modifying disk.
	if _, err := SaveAtomic(path, saved1, 1); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("SaveAtomic(stale expected=1) error = %v, want ErrVersionConflict", err)
	}

	// Invalid config (vision guardrail violation) fails and leaves v2 intact on disk.
	bad := saved2
	badProd := bad.Envs[EnvProd]
	badProd.RoleOverrides[RoleDemoVerifier] = "melious/glm-5.3"
	bad.Envs[EnvProd] = badProd
	if _, err := SaveAtomic(path, bad, 2); err == nil || errors.Is(err, ErrVersionConflict) {
		t.Fatalf("SaveAtomic(invalid vision) error = %v, want validation error", err)
	}

	// Reload verifies v2 is intact.
	reloaded, fromFile, err := Load(path)
	if err != nil || !fromFile {
		t.Fatalf("Load(reloaded) = (fromFile=%v, err=%v)", fromFile, err)
	}
	if reloaded.Version != 2 || reloaded.Envs[EnvProd].ActiveProfile != ProfileAllUltra {
		t.Fatalf("reloaded config unexpected: version=%d prod=%+v", reloaded.Version, reloaded.Envs[EnvProd])
	}

	// Concurrent writes at expectedVersion=2: exactly one wins, the other gets ErrVersionConflict.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cfg := DefaultConfig()
			_, errs[idx] = SaveAtomic(path, cfg, 2)
		}(i)
	}
	wg.Wait()

	var okCount, conflictCount int
	for _, err := range errs {
		switch {
		case err == nil:
			okCount++
		case errors.Is(err, ErrVersionConflict):
			conflictCount++
		default:
			t.Fatalf("unexpected concurrent SaveAtomic error: %v", err)
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("concurrent SaveAtomic results: ok=%d conflict=%d, want 1 and 1", okCount, conflictCount)
	}
}
