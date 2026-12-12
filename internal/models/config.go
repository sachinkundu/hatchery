package models

const (
	DefaultModelsFile = "/var/lib/hatchery-config/models.json"
	EnvModelsFile     = "HATCHERY_MODELS_FILE"

	RunnerAgy      = "agy"
	RunnerOpenCode = "opencode"

	ProviderUltra   = "ultra"
	ProviderMelious = "melious"

	CredentialAgy     = "agy"
	CredentialMelious = "melious"

	ModalityText  = "text"
	ModalityImage = "image"

	ProfileMeliousReviews = "melious-reviews"
	ProfileAllUltra       = "all-ultra"

	EnvProd    = "prod"
	EnvStaging = "staging"
)

// Workflow role constants used across dev-flow, bug-flow, exploratory-flow, compound-flow, feedback-flow, and epic-launch.
const (
	RolePlanner           = "planner"
	RolePlanReviewer      = "plan_reviewer"
	RoleProposer          = "proposer"
	RoleProposalReviewer  = "proposal_reviewer"
	RoleDesigner          = "designer"
	RoleDesignReviewer    = "design_reviewer"
	RoleSpecTasks         = "spec_tasks"
	RoleSpecTasksReviewer = "spec_tasks_reviewer"
	RoleDemoPlanner       = "demo_planner"
	RoleImplementer       = "implementer"
	RoleCodeReviewer      = "code_reviewer"
	RoleDemoVerifier      = "demo_verifier"
	RoleArchiver          = "archiver"
	RoleCIFixer           = "ci_fixer"
	RoleBugReproducer     = "bug_reproducer"
	RoleBugFixer          = "bug_fixer"
	RoleBugReviewer       = "bug_reviewer"
	RoleExploratoryTester = "exploratory_tester"
	RoleBugVerifier       = "bug_verifier"
	RoleCompounder        = "compounder"
	RoleFeedbackTriager   = "feedback_triager"
	RoleEpicPlanner       = "epic_planner"
)

// Config is the schema of the hot-reloaded /var/lib/hatchery-config/models.json control file.
type Config struct {
	Version   int                          `json:"version"`
	Providers map[string]ProviderConfig    `json:"providers"`
	Catalog   map[string]ModelSpec         `json:"catalog"`
	Profiles  map[string]map[string]string `json:"profiles"`
	Envs      map[string]EnvRouting        `json:"envs"`
}

// ProviderConfig defines how Hatchery executes models hosted by a provider.
type ProviderConfig struct {
	Runner     string `json:"runner"`
	NPM        string `json:"npm,omitempty"`
	BaseURL    string `json:"base_url,omitempty"`
	Credential string `json:"credential"`
}

// ModelSpec defines metadata, input modalities, context size, and USD per-1M token pricing for a model.
type ModelSpec struct {
	Label           string          `json:"label"`
	InputModalities []string        `json:"input_modalities"`
	ContextWindow   int             `json:"context_window"`
	Pricing         PricingUSDPer1M `json:"pricing_usd_per_1m"`
}

// PricingUSDPer1M holds model token pricing in USD per one million tokens.
type PricingUSDPer1M struct {
	Input     float64 `json:"input"`
	Output    float64 `json:"output"`
	Thinking  float64 `json:"thinking"`
	CacheRead float64 `json:"cache_read"`
}

// EnvRouting configures model routing for a single worker environment (prod or staging).
type EnvRouting struct {
	ActiveProfile    string                       `json:"active_profile"`
	RoleOverrides    map[string]string            `json:"role_overrides"`
	ProjectOverrides map[string]map[string]string `json:"project_overrides"`
}

// AllRoles returns all supported Hatchery workflow role names in canonical order.
func AllRoles() []string {
	return []string{
		RolePlanner,
		RolePlanReviewer,
		RoleProposer,
		RoleProposalReviewer,
		RoleDesigner,
		RoleDesignReviewer,
		RoleSpecTasks,
		RoleSpecTasksReviewer,
		RoleDemoPlanner,
		RoleImplementer,
		RoleCodeReviewer,
		RoleDemoVerifier,
		RoleArchiver,
		RoleCIFixer,
		RoleBugReproducer,
		RoleBugFixer,
		RoleBugReviewer,
		RoleExploratoryTester,
		RoleBugVerifier,
		RoleCompounder,
		RoleFeedbackTriager,
		RoleEpicPlanner,
	}
}

// DefaultConfig returns the recommended model routing configuration matching deploy/models.example.json
// (version 1, ultra + melious providers, full 9-model catalog, melious-reviews active in prod and staging).
func DefaultConfig() Config {
	return Config{
		Version:   1,
		Providers: defaultProviders(),
		Catalog:   defaultCatalog(),
		Profiles:  defaultProfiles(),
		Envs:      defaultEnvs(ProfileMeliousReviews),
	}
}

// BuiltInFallbackConfig returns the backward-compatible compiled fallback used when models.json is absent.
// It exposes the same providers, catalog, and profiles as DefaultConfig, with all-ultra active in prod and staging.
func BuiltInFallbackConfig() Config {
	return Config{
		Version:   1,
		Providers: defaultProviders(),
		Catalog:   defaultCatalog(),
		Profiles:  defaultProfiles(),
		Envs:      defaultEnvs(ProfileAllUltra),
	}
}

func defaultProviders() map[string]ProviderConfig {
	return map[string]ProviderConfig{
		ProviderUltra: {
			Runner:     RunnerAgy,
			Credential: CredentialAgy,
		},
		ProviderMelious: {
			Runner:     RunnerOpenCode,
			NPM:        "@ai-sdk/openai-compatible",
			BaseURL:    "https://api.melious.ai/v1",
			Credential: CredentialMelious,
		},
	}
}

func defaultCatalog() map[string]ModelSpec {
	return map[string]ModelSpec{
		"ultra/gemini-4-carbon-high": {
			Label:           "Gemini 4 Carbon (High)",
			InputModalities: []string{ModalityText, ModalityImage},
			ContextWindow:   1000000,
			Pricing:         PricingUSDPer1M{Input: 1.25, Output: 10.00, Thinking: 10.00, CacheRead: 0.31},
		},
		"ultra/gemini-4-neon-high": {
			Label:           "Gemini 4 Neon (High)",
			InputModalities: []string{ModalityText, ModalityImage},
			ContextWindow:   1000000,
			Pricing:         PricingUSDPer1M{Input: 0.50, Output: 3.00, Thinking: 3.00, CacheRead: 0.125},
		},
		"ultra/gemini-4-hydrogen-high": {
			Label:           "Gemini 4 Hydrogen (High)",
			InputModalities: []string{ModalityText, ModalityImage},
			ContextWindow:   1000000,
			Pricing:         PricingUSDPer1M{Input: 0.15, Output: 0.60, Thinking: 0.60, CacheRead: 0.0375},
		},
		"ultra/claude-opus-5-5-high": {
			Label:           "Claude Opus 5.5 (High)",
			InputModalities: []string{ModalityText, ModalityImage},
			ContextWindow:   200000,
			Pricing:         PricingUSDPer1M{Input: 15.00, Output: 75.00, Thinking: 75.00, CacheRead: 1.50},
		},
		"ultra/claude-sonnet-5-5-high": {
			Label:           "Claude Sonnet 5.5 (High)",
			InputModalities: []string{ModalityText, ModalityImage},
			ContextWindow:   200000,
			Pricing:         PricingUSDPer1M{Input: 3.00, Output: 15.00, Thinking: 15.00, CacheRead: 0.30},
		},
		"melious/glm-5.3": {
			Label:           "GLM 5.3 (Melious)",
			InputModalities: []string{ModalityText},
			ContextWindow:   1000000,
			Pricing:         PricingUSDPer1M{Input: 1.08, Output: 3.24, Thinking: 3.24, CacheRead: 0.22},
		},
		"melious/glm-5.3-flash": {
			Label:           "GLM 5.3 Flash (Melious · Vision)",
			InputModalities: []string{ModalityText, ModalityImage},
			ContextWindow:   1000000,
			Pricing:         PricingUSDPer1M{Input: 0.11, Output: 0.43, Thinking: 0.43, CacheRead: 0.02},
		},
		"melious/kimi-k2.7-code": {
			Label:           "Kimi K2.7 Code (Melious · Vision)",
			InputModalities: []string{ModalityText, ModalityImage},
			ContextWindow:   262144,
			Pricing:         PricingUSDPer1M{Input: 1.13, Output: 5.02, Thinking: 5.02, CacheRead: 0.17},
		},
		"melious/kimi-k2.6": {
			Label:           "Kimi K2.6 (Melious · Vision)",
			InputModalities: []string{ModalityText, ModalityImage},
			ContextWindow:   262144,
			Pricing:         PricingUSDPer1M{Input: 1.13, Output: 5.02, Thinking: 5.02, CacheRead: 0.17},
		},
	}
}

func defaultProfiles() map[string]map[string]string {
	return map[string]map[string]string{
		ProfileMeliousReviews: {
			RolePlanner:           "ultra/gemini-4-carbon-high",
			RolePlanReviewer:      "melious/glm-5.3",
			RoleDemoPlanner:       "melious/glm-5.3",
			RoleImplementer:       "ultra/gemini-4-neon-high",
			RoleCodeReviewer:      "melious/glm-5.3",
			RoleBugReviewer:       "melious/glm-5.3",
			RoleDemoVerifier:      "melious/glm-5.3-flash",
			RoleArchiver:          "ultra/gemini-4-neon-high",
			RoleCIFixer:           "ultra/gemini-4-neon-high",
			RoleBugReproducer:     "ultra/gemini-4-neon-high",
			RoleBugFixer:          "ultra/gemini-4-neon-high",
			RoleExploratoryTester: "ultra/gemini-4-neon-high",
			RoleBugVerifier:       "ultra/gemini-4-neon-high",
			RoleCompounder:        "ultra/gemini-4-neon-high",
			RoleFeedbackTriager:   "melious/glm-5.3-flash",
			RoleEpicPlanner:       "ultra/gemini-4-carbon-high",
		},
		ProfileAllUltra: {
			RolePlanner:           "ultra/gemini-4-carbon-high",
			RolePlanReviewer:      "ultra/claude-opus-5-5-high",
			RoleDemoPlanner:       "ultra/claude-opus-5-5-high",
			RoleImplementer:       "ultra/gemini-4-neon-high",
			RoleCodeReviewer:      "ultra/claude-sonnet-5-5-high",
			RoleBugReviewer:       "ultra/claude-sonnet-5-5-high",
			RoleDemoVerifier:      "ultra/claude-opus-5-5-high",
			RoleArchiver:          "ultra/gemini-4-neon-high",
			RoleCIFixer:           "ultra/gemini-4-neon-high",
			RoleBugReproducer:     "ultra/gemini-4-neon-high",
			RoleBugFixer:          "ultra/gemini-4-neon-high",
			RoleExploratoryTester: "ultra/gemini-4-neon-high",
			RoleBugVerifier:       "ultra/gemini-4-neon-high",
			RoleCompounder:        "ultra/gemini-4-neon-high",
			RoleFeedbackTriager:   "ultra/gemini-4-neon-high",
			RoleEpicPlanner:       "ultra/gemini-4-carbon-high",
		},
	}
}

func defaultEnvs(activeProfile string) map[string]EnvRouting {
	return map[string]EnvRouting{
		EnvProd: {
			ActiveProfile:    activeProfile,
			RoleOverrides:    map[string]string{},
			ProjectOverrides: map[string]map[string]string{},
		},
		EnvStaging: {
			ActiveProfile:    activeProfile,
			RoleOverrides:    map[string]string{},
			ProjectOverrides: map[string]map[string]string{},
		},
	}
}
