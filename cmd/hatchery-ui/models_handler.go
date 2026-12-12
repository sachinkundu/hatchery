package main

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"

	"hatchery/internal/models"
)

const (
	profileAllMelious  = "all-melious"
	maxModelsBodyBytes = 1 << 20
)

type modelCatalogItem struct {
	ID              string                 `json:"id"`
	Label           string                 `json:"label"`
	Provider        string                 `json:"provider"`
	Runner          string                 `json:"runner"`
	InputModalities []string               `json:"input_modalities"`
	SupportsVision  bool                   `json:"supports_vision"`
	ContextWindow   int                    `json:"context_window"`
	Pricing         models.PricingUSDPer1M `json:"pricing_usd_per_1m"`
}

type modelRoleView struct {
	Role           string                 `json:"role"`
	Label          string                 `json:"label"`
	RequiresVision bool                   `json:"requires_vision"`
	EffectiveModel string                 `json:"effective_model"`
	Runner         string                 `json:"runner"`
	Provider       string                 `json:"provider"`
	Pricing        models.PricingUSDPer1M `json:"pricing_usd_per_1m"`
}

type modelsResponse struct {
	Env              string                       `json:"env"`
	Version          int                          `json:"version"`
	FileExists       bool                         `json:"file_exists"`
	ModelsFile       string                       `json:"models_file"`
	IsAdmin          bool                         `json:"is_admin"`
	UserLogin        string                       `json:"user_login"`
	ActiveProfile    string                       `json:"active_profile"`
	RoleOverrides    map[string]string            `json:"role_overrides"`
	ProjectOverrides map[string]map[string]string `json:"project_overrides"`
	Projects         []string                     `json:"projects"`
	Profiles         map[string]map[string]string `json:"profiles"`
	Catalog          map[string]modelCatalogItem  `json:"catalog"`
	Roles            []modelRoleView              `json:"roles"`
}

type updateModelsRequest struct {
	ExpectedVersion  int                          `json:"expected_version"`
	ActiveProfile    string                       `json:"active_profile"`
	RoleOverrides    map[string]string            `json:"role_overrides"`
	ProjectOverrides map[string]map[string]string `json:"project_overrides"`
}

type roleDescriptor struct {
	Role  string
	Label string
}

var orderedRoleDescriptors = []roleDescriptor{
	{Role: models.RolePlanner, Label: "Planner"},
	{Role: models.RolePlanReviewer, Label: "Plan Reviewer"},
	{Role: models.RoleDemoPlanner, Label: "Demo Planner"},
	{Role: models.RoleImplementer, Label: "Implementer"},
	{Role: models.RoleCodeReviewer, Label: "Code Reviewer"},
	{Role: models.RoleBugReviewer, Label: "Bug Reviewer"},
	{Role: models.RoleDemoVerifier, Label: "Demo Verifier"},
	{Role: models.RoleArchiver, Label: "Archiver"},
	{Role: models.RoleCIFixer, Label: "CI Fixer"},
	{Role: models.RoleBugReproducer, Label: "Bug Reproducer"},
	{Role: models.RoleBugFixer, Label: "Bug Fixer"},
	{Role: models.RoleExploratoryTester, Label: "Exploratory QA"},
	{Role: models.RoleBugVerifier, Label: "Bug Verifier"},
	{Role: models.RoleCompounder, Label: "Compounder"},
	{Role: models.RoleFeedbackTriager, Label: "Feedback Triager"},
}

func (s *cockpitServer) handleGetModels(w http.ResponseWriter, r *http.Request) {
	env, err := parseQueryEnv(r.URL.Query().Get("env"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	cfg, exists, err := models.Load(s.modelsFile)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to load models config")
		return
	}
	ensureAllMeliousProfile(&cfg)

	id, _ := identityFromContext(r.Context())
	resp := s.buildModelsResponse(cfg, exists, env, id)
	writeJSONOK(w, resp)
}

func (s *cockpitServer) handlePutAdminModels(w http.ResponseWriter, r *http.Request) {
	env, err := parseQueryEnv(r.URL.Query().Get("env"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	req, err := decodeUpdateModelsRequest(r.Body)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	cfg, _, err := models.Load(s.modelsFile)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to load models config")
		return
	}
	ensureAllMeliousProfile(&cfg)

	if err := applyModelsUpdate(&cfg, env, req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	saved, err := models.SaveAtomic(s.modelsFile, cfg, req.ExpectedVersion)
	if err != nil {
		if errors.Is(err, models.ErrVersionConflict) {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "failed to save models config")
		return
	}
	ensureAllMeliousProfile(&saved)

	id, _ := identityFromContext(r.Context())
	resp := s.buildModelsResponse(saved, true, env, id)
	writeJSONOK(w, resp)
}

func decodeUpdateModelsRequest(body io.Reader) (updateModelsRequest, error) {
	var req updateModelsRequest
	dec := json.NewDecoder(io.LimitReader(body, maxModelsBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return updateModelsRequest{}, errors.New("invalid JSON request body")
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return updateModelsRequest{}, errors.New("unexpected trailing data in request body")
	}
	if req.ExpectedVersion < 0 {
		return updateModelsRequest{}, errors.New("expected_version must be >= 0")
	}
	return req, nil
}

func applyModelsUpdate(cfg *models.Config, env string, req updateModelsRequest) error {
	if cfg.Envs == nil {
		cfg.Envs = map[string]models.EnvRouting{}
	}
	existing := cfg.Envs[env]

	activeProfile := strings.TrimSpace(req.ActiveProfile)
	if activeProfile == "" {
		activeProfile = existing.ActiveProfile
	}

	roleOverrides := sanitizeRoleOverrides(req.RoleOverrides)
	projectOverrides := sanitizeProjectOverrides(req.ProjectOverrides)

	cfg.Envs[env] = models.EnvRouting{
		ActiveProfile:    activeProfile,
		RoleOverrides:    roleOverrides,
		ProjectOverrides: projectOverrides,
	}

	candidate := *cfg
	candidate.Version = max(req.ExpectedVersion+1, 1)
	return models.Validate(candidate)
}

func sanitizeRoleOverrides(in map[string]string) map[string]string {
	out := map[string]string{}
	for role, modelID := range in {
		r := strings.TrimSpace(role)
		m := strings.TrimSpace(modelID)
		if r == "" || m == "" {
			continue
		}
		out[r] = m
	}
	return out
}

func sanitizeProjectOverrides(in map[string]map[string]string) map[string]map[string]string {
	out := map[string]map[string]string{}
	for proj, roles := range in {
		p := strings.TrimSpace(proj)
		if p == "" {
			continue
		}
		cleaned := sanitizeRoleOverrides(roles)
		if len(cleaned) == 0 {
			continue
		}
		out[p] = cleaned
	}
	return out
}

func ensureAllMeliousProfile(cfg *models.Config) {
	if cfg == nil {
		return
	}
	if cfg.Profiles == nil {
		cfg.Profiles = map[string]map[string]string{}
	}
	if _, exists := cfg.Profiles[profileAllMelious]; exists {
		return
	}
	const (
		meliousText   = "melious/glm-5.3"
		meliousVision = "melious/glm-5.3-flash"
	)
	if _, ok := cfg.Catalog[meliousText]; !ok {
		return
	}
	if _, ok := cfg.Catalog[meliousVision]; !ok {
		return
	}

	prof := make(map[string]string, len(orderedRoleDescriptors))
	for _, desc := range orderedRoleDescriptors {
		if models.RequiresVision(desc.Role) {
			prof[desc.Role] = meliousVision
		} else {
			prof[desc.Role] = meliousText
		}
	}
	cfg.Profiles[profileAllMelious] = prof
}

func (s *cockpitServer) buildModelsResponse(
	cfg models.Config,
	exists bool,
	env string,
	id authIdentity,
) modelsResponse {
	version := cfg.Version
	if !exists {
		version = 0
	}

	envCfg := cfg.Envs[env]
	roleOverrides := map[string]string{}
	if len(envCfg.RoleOverrides) > 0 {
		roleOverrides = maps.Clone(envCfg.RoleOverrides)
	}
	projectOverrides := make(map[string]map[string]string, len(envCfg.ProjectOverrides))
	for proj, overrides := range envCfg.ProjectOverrides {
		projectOverrides[proj] = maps.Clone(overrides)
	}

	profiles := make(map[string]map[string]string, len(cfg.Profiles))
	for name, roleMap := range cfg.Profiles {
		profiles[name] = maps.Clone(roleMap)
	}

	return modelsResponse{
		Env:              env,
		Version:          version,
		FileExists:       exists,
		ModelsFile:       s.modelsFile,
		IsAdmin:          id.IsAdmin,
		UserLogin:        id.Login,
		ActiveProfile:    envCfg.ActiveProfile,
		RoleOverrides:    roleOverrides,
		ProjectOverrides: projectOverrides,
		Projects:         s.sortedProjectsForModels(env, projectOverrides),
		Profiles:         profiles,
		Catalog:          buildCatalogView(cfg),
		Roles:            buildRolesView(cfg, env),
	}
}

func (s *cockpitServer) sortedProjectsForModels(env string, overrides map[string]map[string]string) []string {
	seen := make(map[string]struct{})
	if s.store != nil {
		for _, item := range s.store.ProjectsForEnv(env) {
			key := strings.TrimSpace(item.Repo)
			if key == "" {
				key = strings.TrimSpace(item.Name)
			}
			if key != "" {
				seen[key] = struct{}{}
			}
		}
	}
	for proj := range overrides {
		if p := strings.TrimSpace(proj); p != "" {
			seen[p] = struct{}{}
		}
	}
	out := slices.Sorted(maps.Keys(seen))
	if out == nil {
		return []string{}
	}
	return out
}

func buildCatalogView(cfg models.Config) map[string]modelCatalogItem {
	out := make(map[string]modelCatalogItem, len(cfg.Catalog))
	for id, spec := range cfg.Catalog {
		prov, _, _ := models.NormalizeModelID(id)
		runner := cfg.Providers[prov].Runner
		out[id] = modelCatalogItem{
			ID:              id,
			Label:           spec.Label,
			Provider:        prov,
			Runner:          runner,
			InputModalities: slices.Clone(spec.InputModalities),
			SupportsVision:  slices.Contains(spec.InputModalities, models.ModalityImage),
			ContextWindow:   spec.ContextWindow,
			Pricing:         spec.Pricing,
		}
	}
	return out
}

func buildRolesView(cfg models.Config, env string) []modelRoleView {
	out := make([]modelRoleView, 0, len(orderedRoleDescriptors))
	for _, desc := range orderedRoleDescriptors {
		resolved, err := models.ResolveRole(cfg, models.ResolveInput{
			Env:  env,
			Role: desc.Role,
		})
		view := modelRoleView{
			Role:           desc.Role,
			Label:          desc.Label,
			RequiresVision: models.RequiresVision(desc.Role),
		}
		if err == nil {
			view.EffectiveModel = resolved.ID
			view.Runner = resolved.Runner
			view.Provider = resolved.Provider
			view.Pricing = resolved.Pricing
		}
		out = append(out, view)
	}
	return out
}
