package models

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
)

var (
	providerIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	modelSlugPattern  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)
	knownRoles        = func() map[string]struct{} {
		roles := AllRoles()
		set := make(map[string]struct{}, len(roles))
		for _, r := range roles {
			set[r] = struct{}{}
		}
		return set
	}()
)

// ResolvedModel is the fully resolved execution contract for a workflow role.
type ResolvedModel struct {
	ID              string          `json:"id"`
	Provider        string          `json:"provider"`
	Slug            string          `json:"slug"`
	Runner          string          `json:"runner"`
	Credential      string          `json:"credential"`
	InputModalities []string        `json:"input_modalities"`
	Pricing         PricingUSDPer1M `json:"pricing_usd_per_1m"`
}

// ResolveInput supplies the dynamic context for 6-layer model role resolution.
type ResolveInput struct {
	Env              string
	Project          string
	Role             string
	PayloadOverrides map[string]string
	ProjectModels    map[string]string
}

// ValidRole reports whether role is a recognized Hatchery workflow role.
func ValidRole(role string) bool {
	_, ok := knownRoles[role]
	return ok
}

// RequiresVision reports whether role requires image input modality (e.g. screenshot verification or feedback triage).
func RequiresVision(role string) bool {
	switch strings.TrimSpace(role) {
	case RoleDemoVerifier, RoleFeedbackTriager:
		return true
	default:
		return false
	}
}

// NormalizeModelID parses raw into (provider, slug, canonical "<provider>/<slug>").
// Legacy unqualified IDs (e.g. "gemini-4-neon-high") transparently map to the default "ultra" provider.
func NormalizeModelID(raw string) (provider, slug, canonical string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", ""
	}
	if !strings.Contains(trimmed, "/") {
		return ProviderUltra, trimmed, ProviderUltra + "/" + trimmed
	}
	prov, sl, _ := strings.Cut(trimmed, "/")
	prov = strings.TrimSpace(prov)
	sl = strings.TrimSpace(sl)
	if prov == "" || sl == "" {
		return prov, sl, ""
	}
	return prov, sl, prov + "/" + sl
}

// Validate performs fail-closed validation of a model routing Config.
func Validate(cfg Config) error {
	if cfg.Version < 1 {
		return fmt.Errorf("models: version must be >= 1, got %d", cfg.Version)
	}
	if len(cfg.Providers) == 0 {
		return errors.New("models: at least one provider is required")
	}
	if len(cfg.Catalog) == 0 {
		return errors.New("models: at least one catalog model is required")
	}
	if len(cfg.Profiles) == 0 {
		return errors.New("models: at least one profile is required")
	}
	if len(cfg.Envs) == 0 {
		return errors.New("models: at least one environment is required")
	}
	if err := validateProviders(cfg.Providers); err != nil {
		return err
	}
	if err := validateCatalog(cfg.Catalog, cfg.Providers); err != nil {
		return err
	}
	if err := validateProfiles(cfg.Profiles, cfg.Catalog); err != nil {
		return err
	}
	return validateEnvs(cfg.Envs, cfg.Profiles, cfg.Catalog)
}

func validateProviders(providers map[string]ProviderConfig) error {
	for _, name := range slices.Sorted(maps.Keys(providers)) {
		if !isValidProviderID(name) {
			return fmt.Errorf("models: invalid provider name %q", name)
		}
		p := providers[name]
		if !isValidRunner(p.Runner) {
			return fmt.Errorf("models: provider %q has unsupported runner %q", name, p.Runner)
		}
		if !isValidCredential(p.Credential) {
			return fmt.Errorf("models: provider %q has unsupported credential %q", name, p.Credential)
		}
	}
	return nil
}

func validateCatalog(catalog map[string]ModelSpec, providers map[string]ProviderConfig) error {
	for _, id := range slices.Sorted(maps.Keys(catalog)) {
		prov, slug, ok := parseCatalogModelID(id)
		if !ok {
			return fmt.Errorf("models: invalid catalog model ID %q (expected <provider>/<slug>)", id)
		}
		if _, exists := providers[prov]; !exists {
			return fmt.Errorf("models: catalog model %q references unknown provider %q", id, prov)
		}
		if !isValidSlug(slug) {
			return fmt.Errorf("models: invalid catalog model slug in %q", id)
		}
		spec := catalog[id]
		if spec.ContextWindow < 0 {
			return fmt.Errorf("models: catalog model %q has negative context_window %d", id, spec.ContextWindow)
		}
		if err := validatePricing(id, spec.Pricing); err != nil {
			return err
		}
		if err := validateModalities(id, spec.InputModalities); err != nil {
			return err
		}
	}
	return nil
}

func validatePricing(modelID string, p PricingUSDPer1M) error {
	fields := []struct {
		name  string
		value float64
	}{
		{"input", p.Input},
		{"output", p.Output},
		{"thinking", p.Thinking},
		{"cache_read", p.CacheRead},
	}
	for _, f := range fields {
		if math.IsNaN(f.value) || math.IsInf(f.value, 0) || f.value < 0 {
			return fmt.Errorf("models: catalog model %q has invalid pricing.%s %v", modelID, f.name, f.value)
		}
	}
	return nil
}

func validateModalities(modelID string, modalities []string) error {
	if len(modalities) == 0 {
		return fmt.Errorf("models: catalog model %q must declare at least one input modality", modelID)
	}
	for _, mod := range modalities {
		trimmed := strings.TrimSpace(mod)
		if trimmed == "" || trimmed != mod {
			return fmt.Errorf("models: catalog model %q has invalid input modality %q", modelID, mod)
		}
	}
	return nil
}

func validateProfiles(profiles map[string]map[string]string, catalog map[string]ModelSpec) error {
	for _, name := range slices.Sorted(maps.Keys(profiles)) {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" || trimmed != name {
			return fmt.Errorf("models: invalid profile name %q", name)
		}
		if err := validateRoleAssignments("profile "+name, profiles[name], catalog); err != nil {
			return err
		}
	}
	return nil
}

func validateEnvs(envs map[string]EnvRouting, profiles map[string]map[string]string, catalog map[string]ModelSpec) error {
	for _, envName := range slices.Sorted(maps.Keys(envs)) {
		trimmed := strings.TrimSpace(envName)
		if trimmed == "" || trimmed != envName {
			return fmt.Errorf("models: invalid environment name %q", envName)
		}
		envCfg := envs[envName]
		if _, ok := profiles[envCfg.ActiveProfile]; !ok {
			return fmt.Errorf("models: env %q references unknown active_profile %q", envName, envCfg.ActiveProfile)
		}
		if err := validateRoleAssignments("env "+envName+" role_overrides", envCfg.RoleOverrides, catalog); err != nil {
			return err
		}
		if err := validateProjectOverrides(envName, envCfg.ProjectOverrides, catalog); err != nil {
			return err
		}
	}
	return nil
}

func validateProjectOverrides(envName string, projects map[string]map[string]string, catalog map[string]ModelSpec) error {
	seenLower := make(map[string]string, len(projects))
	for _, project := range slices.Sorted(maps.Keys(projects)) {
		trimmed := strings.TrimSpace(project)
		if trimmed == "" || trimmed != project {
			return fmt.Errorf("models: env %q has invalid project_overrides key %q", envName, project)
		}
		lower := strings.ToLower(project)
		if prev, dup := seenLower[lower]; dup {
			return fmt.Errorf("models: env %q has duplicate case-insensitive project_overrides keys %q and %q", envName, prev, project)
		}
		seenLower[lower] = project
		scope := fmt.Sprintf("env %s project_overrides[%s]", envName, project)
		if err := validateRoleAssignments(scope, projects[project], catalog); err != nil {
			return err
		}
	}
	return nil
}

func validateRoleAssignments(scope string, assignments map[string]string, catalog map[string]ModelSpec) error {
	for _, role := range slices.Sorted(maps.Keys(assignments)) {
		if !ValidRole(role) {
			return fmt.Errorf("models: %s contains unknown role %q", scope, role)
		}
		rawModel := assignments[role]
		_, _, canonical := NormalizeModelID(rawModel)
		if canonical == "" {
			return fmt.Errorf("models: %s role %q has invalid model %q", scope, role, rawModel)
		}
		spec, ok := catalog[canonical]
		if !ok {
			return fmt.Errorf("models: %s role %q references unknown model %q", scope, role, rawModel)
		}
		if RequiresVision(role) && !hasModality(spec.InputModalities, ModalityImage) {
			return fmt.Errorf("models: %s role %q requires %q modality, but %q supports %v", scope, role, ModalityImage, canonical, spec.InputModalities)
		}
	}
	return nil
}

// ResolveRole resolves the concrete model, runner, credential, modalities, and pricing for a role
// using the 6-layer precedence order and leaf->parent planning role inheritance.
func ResolveRole(cfg Config, in ResolveInput) (ResolvedModel, error) {
	role := strings.TrimSpace(in.Role)
	if !ValidRole(role) {
		return ResolvedModel{}, fmt.Errorf("models: unknown role %q", in.Role)
	}

	env := strings.ToLower(strings.TrimSpace(in.Env))
	if env == "" {
		env = EnvProd
	}
	envCfg := cfg.Envs[env]

	rawModel := selectRawModel(cfg, envCfg, in, role)
	if rawModel == "" {
		return ResolvedModel{}, fmt.Errorf("models: no model configured for role %q", role)
	}

	return materializeResolvedModel(cfg, role, rawModel)
}

func selectRawModel(cfg Config, envCfg EnvRouting, in ResolveInput, role string) string {
	layers := []map[string]string{
		in.PayloadOverrides,
		lookupProjectOverrides(envCfg.ProjectOverrides, in.Project),
		in.ProjectModels,
		envCfg.RoleOverrides,
		cfg.Profiles[envCfg.ActiveProfile],
		defaultProfiles()[ProfileAllUltra],
	}
	for _, layer := range layers {
		if model, ok := lookupLayerRole(layer, role); ok {
			return model
		}
	}
	return ""
}

func materializeResolvedModel(cfg Config, role, rawModel string) (ResolvedModel, error) {
	prov, slug, canonical := NormalizeModelID(rawModel)
	if canonical == "" || !isValidProviderID(prov) || !isValidSlug(slug) {
		return ResolvedModel{}, fmt.Errorf("models: invalid model ID %q for role %q", rawModel, role)
	}

	provCfg, ok := lookupProvider(cfg.Providers, prov)
	if !ok {
		return ResolvedModel{}, fmt.Errorf("models: unknown provider %q for model %q", prov, rawModel)
	}
	if !isValidRunner(provCfg.Runner) {
		return ResolvedModel{}, fmt.Errorf("models: provider %q has unsupported runner %q", prov, provCfg.Runner)
	}
	if !isValidCredential(provCfg.Credential) {
		return ResolvedModel{}, fmt.Errorf("models: provider %q has unsupported credential %q", prov, provCfg.Credential)
	}

	spec, err := lookupModelSpec(cfg.Catalog, prov, canonical)
	if err != nil {
		return ResolvedModel{}, err
	}
	if RequiresVision(role) && !hasModality(spec.InputModalities, ModalityImage) {
		return ResolvedModel{}, fmt.Errorf("models: role %q requires %q modality, but %q supports %v", role, ModalityImage, canonical, spec.InputModalities)
	}

	return ResolvedModel{
		ID:              canonical,
		Provider:        prov,
		Slug:            slug,
		Runner:          provCfg.Runner,
		Credential:      provCfg.Credential,
		InputModalities: slices.Clone(spec.InputModalities),
		Pricing:         spec.Pricing,
	}, nil
}

func lookupProvider(providers map[string]ProviderConfig, prov string) (ProviderConfig, bool) {
	if p, ok := providers[prov]; ok {
		return p, true
	}
	if prov == ProviderUltra && len(providers) == 0 {
		return defaultProviders()[ProviderUltra], true
	}
	return ProviderConfig{}, false
}

func lookupModelSpec(catalog map[string]ModelSpec, prov, canonical string) (ModelSpec, error) {
	if spec, ok := catalog[canonical]; ok {
		return spec, nil
	}
	if len(catalog) == 0 {
		if spec, ok := defaultCatalog()[canonical]; ok {
			return spec, nil
		}
	}
	// Preserve backward compatibility for uncataloged legacy/custom Ultra models.
	if prov == ProviderUltra {
		return ModelSpec{
			InputModalities: []string{ModalityText, ModalityImage},
		}, nil
	}
	return ModelSpec{}, fmt.Errorf("models: unknown catalog model %q", canonical)
}

// PricingForModel returns USD per-1M token pricing for modelID from cfg.Catalog.
// It accepts canonical "<provider>/<slug>" IDs, legacy unqualified Ultra IDs, and unique bare catalog slugs.
func PricingForModel(cfg Config, modelID string) (PricingUSDPer1M, bool) {
	trimmed := strings.TrimSpace(modelID)
	if trimmed == "" || len(cfg.Catalog) == 0 {
		return PricingUSDPer1M{}, false
	}
	if spec, ok := cfg.Catalog[trimmed]; ok {
		return spec.Pricing, true
	}
	_, _, canonical := NormalizeModelID(trimmed)
	if canonical != "" {
		if spec, ok := cfg.Catalog[canonical]; ok {
			return spec.Pricing, true
		}
	}
	if strings.Contains(trimmed, "/") {
		return PricingUSDPer1M{}, false
	}
	return lookupPricingByUniqueSlug(cfg.Catalog, trimmed)
}

func lookupPricingByUniqueSlug(catalog map[string]ModelSpec, slug string) (PricingUSDPer1M, bool) {
	var matched PricingUSDPer1M
	matches := 0
	for _, key := range slices.Sorted(maps.Keys(catalog)) {
		_, s, _ := NormalizeModelID(key)
		if s == slug {
			matched = catalog[key].Pricing
			matches++
		}
	}
	if matches == 1 {
		return matched, true
	}
	return PricingUSDPer1M{}, false
}

func lookupLayerRole(layer map[string]string, role string) (string, bool) {
	if len(layer) == 0 {
		return "", false
	}
	if v := strings.TrimSpace(layer[role]); v != "" {
		return v, true
	}
	if parent := parentRole(role); parent != "" {
		if v := strings.TrimSpace(layer[parent]); v != "" {
			return v, true
		}
	}
	return "", false
}

func lookupProjectOverrides(overrides map[string]map[string]string, project string) map[string]string {
	target := strings.TrimSpace(project)
	if target == "" || len(overrides) == 0 {
		return nil
	}
	if m, ok := overrides[target]; ok {
		return m
	}
	for _, key := range slices.Sorted(maps.Keys(overrides)) {
		if strings.EqualFold(strings.TrimSpace(key), target) {
			return overrides[key]
		}
	}
	return nil
}

func parentRole(role string) string {
	switch role {
	case RoleProposer, RoleDesigner, RoleSpecTasks:
		return RolePlanner
	case RoleProposalReviewer, RoleDesignReviewer, RoleSpecTasksReviewer:
		return RolePlanReviewer
	default:
		return ""
	}
}

func parseCatalogModelID(id string) (provider, slug string, ok bool) {
	if id == "" || strings.TrimSpace(id) != id || strings.Count(id, "/") != 1 {
		return "", "", false
	}
	prov, sl, _ := strings.Cut(id, "/")
	if !isValidProviderID(prov) || sl == "" {
		return "", "", false
	}
	return prov, sl, true
}

func isValidProviderID(name string) bool {
	return providerIDPattern.MatchString(name)
}

func isValidSlug(slug string) bool {
	return modelSlugPattern.MatchString(slug) && !strings.Contains(slug, "..")
}

func isValidRunner(runner string) bool {
	return runner == RunnerAgy || runner == RunnerOpenCode
}

func isValidCredential(cred string) bool {
	return cred == CredentialAgy || cred == CredentialMelious
}

func hasModality(modalities []string, target string) bool {
	return slices.Contains(modalities, target)
}
