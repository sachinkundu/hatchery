package linear

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// ProjectConfig maps a Linear project to a Git-host-agnostic repository target and workflow settings.
type ProjectConfig struct {
	GitProvider   string            `json:"git_provider,omitempty"`
	GitRemote     string            `json:"git_remote"`
	Repo          string            `json:"repo"`
	BaseBranch    string            `json:"base_branch,omitempty"`
	TriggerStates []string          `json:"trigger_states,omitempty"`
	Models        map[string]string `json:"models,omitempty"`
}

type projectRegistryFile struct {
	Projects map[string]ProjectConfig `json:"projects"`
}

// LoadProjectRegistry reads and validates a JSON project registry file.
func LoadProjectRegistry(path string) (map[string]ProjectConfig, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // path is operator-configured HATCHERY_PROJECTS_FILE
	if err != nil {
		return nil, fmt.Errorf("linear: read project registry %q: %w", path, err)
	}
	return ParseProjectRegistry(raw)
}

// ParseProjectRegistry parses and validates JSON project registry bytes.
func ParseProjectRegistry(raw []byte) (map[string]ProjectConfig, error) {
	var file projectRegistryFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("linear: decode project registry: %w", err)
	}
	if len(file.Projects) == 0 {
		return nil, errors.New("linear: project registry must define at least one project")
	}

	out := make(map[string]ProjectConfig, len(file.Projects))
	for name, cfg := range file.Projects {
		trimmedName := strings.TrimSpace(name)
		if trimmedName == "" {
			return nil, errors.New("linear: project registry contains empty project name")
		}
		cfg.GitProvider = strings.TrimSpace(cfg.GitProvider)
		cfg.GitRemote = strings.TrimSpace(cfg.GitRemote)
		cfg.Repo = strings.TrimSpace(cfg.Repo)
		cfg.BaseBranch = strings.TrimSpace(cfg.BaseBranch)
		if cfg.Repo == "" {
			return nil, fmt.Errorf("linear: project %q missing repo", trimmedName)
		}
		if cfg.GitRemote == "" {
			return nil, fmt.Errorf("linear: project %q missing git_remote", trimmedName)
		}
		if cfg.BaseBranch == "" {
			cfg.BaseBranch = "main"
		}
		out[trimmedName] = cfg
	}
	return out, nil
}

func lookupProjectConfig(projects map[string]ProjectConfig, name string) (ProjectConfig, bool) {
	if len(projects) == 0 || strings.TrimSpace(name) == "" {
		return ProjectConfig{}, false
	}
	for k, v := range projects {
		if strings.EqualFold(strings.TrimSpace(k), strings.TrimSpace(name)) {
			return v, true
		}
	}
	return ProjectConfig{}, false
}
