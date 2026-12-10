package models

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// ErrVersionConflict is returned by SaveAtomic when the on-disk version does not match expectedVersion.
var ErrVersionConflict = errors.New("models config version conflict")

var saveMu sync.Mutex

// Load reads and strictly validates a models.json file.
// When path is blank or does not exist, Load returns (BuiltInFallbackConfig(), false, nil).
func Load(path string) (Config, bool, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return BuiltInFallbackConfig(), false, nil
	}
	raw, err := os.ReadFile(filepath.Clean(trimmed))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return BuiltInFallbackConfig(), false, nil
		}
		return Config{}, false, fmt.Errorf("models: read %q: %w", trimmed, err)
	}
	cfg, err := decodeConfigStrict(raw)
	if err != nil {
		return Config{}, false, err
	}
	cfg = normalizeConfig(cfg)
	if err := Validate(cfg); err != nil {
		return Config{}, false, err
	}
	return cfg, true, nil
}

// SaveAtomic validates and atomically persists cfg to path with optimistic version concurrency.
// If path exists, its version must match expectedVersion (otherwise ErrVersionConflict is returned).
// If path does not exist, expectedVersion must be 0. On success, Version is bumped to expectedVersion+1.
func SaveAtomic(path string, cfg Config, expectedVersion int) (Config, error) {
	cleanPath := filepath.Clean(strings.TrimSpace(path))
	if strings.TrimSpace(path) == "" {
		return Config{}, errors.New("models: path is required")
	}
	if expectedVersion < 0 {
		return Config{}, fmt.Errorf("models: expected version must be >= 0, got %d", expectedVersion)
	}

	saveMu.Lock()
	defer saveMu.Unlock()

	if err := verifyExpectedVersion(cleanPath, expectedVersion); err != nil {
		return Config{}, err
	}

	next := normalizeConfig(cfg)
	next.Version = expectedVersion + 1
	if err := Validate(next); err != nil {
		return Config{}, err
	}

	payload, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return Config{}, fmt.Errorf("models: marshal config: %w", err)
	}
	payload = append(payload, '\n')

	if err := writeFileAtomic(cleanPath, payload); err != nil {
		return Config{}, err
	}
	return next, nil
}

func decodeConfigStrict(raw []byte) (Config, error) {
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("models: decode config: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return Config{}, errors.New("models: decode config: unexpected trailing data")
		}
		return Config{}, fmt.Errorf("models: decode config: trailing data: %w", err)
	}
	return cfg, nil
}

func verifyExpectedVersion(path string, expectedVersion int) error {
	raw, err := os.ReadFile(path) //nolint:gosec // path is operator-configured HATCHERY_MODELS_FILE
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if expectedVersion != 0 {
				return fmt.Errorf("%w: file does not exist, expected version %d", ErrVersionConflict, expectedVersion)
			}
			return nil
		}
		return fmt.Errorf("models: read existing %q: %w", path, err)
	}
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return fmt.Errorf("models: decode existing version in %q: %w", path, err)
	}
	if header.Version != expectedVersion {
		return fmt.Errorf("%w: on-disk version %d does not match expected %d", ErrVersionConflict, header.Version, expectedVersion)
	}
	return nil
}

func writeFileAtomic(path string, payload []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // non-secret routing config directory readable by worker services
		return fmt.Errorf("models: create directory %q: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".models-*.tmp")
	if err != nil {
		return fmt.Errorf("models: create temp file in %q: %w", dir, err)
	}
	tmpPath := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()

	_, writeErr := tmp.Write(payload)
	syncErr := tmp.Sync()
	chmodErr := tmp.Chmod(0o644)
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, syncErr, chmodErr, closeErr); err != nil {
		return fmt.Errorf("models: write temp file %q: %w", tmpPath, err)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("models: rename temp file to %q: %w", path, err)
	}
	renamed = true

	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // parent directory of operator-configured models.json
	if err != nil {
		return fmt.Errorf("models: open directory %q for sync: %w", dir, err)
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("models: sync directory %q: %w", dir, err)
	}
	return nil
}

func normalizeConfig(cfg Config) Config {
	out := Config{
		Version: cfg.Version,
	}
	if cfg.Providers != nil {
		out.Providers = maps.Clone(cfg.Providers)
	}
	if cfg.Catalog != nil {
		out.Catalog = make(map[string]ModelSpec, len(cfg.Catalog))
		for k, spec := range cfg.Catalog {
			spec.InputModalities = slices.Clone(spec.InputModalities)
			out.Catalog[k] = spec
		}
	}
	if cfg.Profiles != nil {
		out.Profiles = make(map[string]map[string]string, len(cfg.Profiles))
		for k, prof := range cfg.Profiles {
			if prof == nil {
				out.Profiles[k] = map[string]string{}
			} else {
				out.Profiles[k] = maps.Clone(prof)
			}
		}
	}
	if cfg.Envs != nil {
		out.Envs = make(map[string]EnvRouting, len(cfg.Envs))
		for envName, envCfg := range cfg.Envs {
			out.Envs[envName] = cloneEnvRouting(envCfg)
		}
	}
	return out
}

func cloneEnvRouting(in EnvRouting) EnvRouting {
	roleOverrides := map[string]string{}
	if in.RoleOverrides != nil {
		roleOverrides = maps.Clone(in.RoleOverrides)
	}
	projectOverrides := make(map[string]map[string]string, len(in.ProjectOverrides))
	for proj, overrides := range in.ProjectOverrides {
		if overrides == nil {
			projectOverrides[proj] = map[string]string{}
		} else {
			projectOverrides[proj] = maps.Clone(overrides)
		}
	}
	return EnvRouting{
		ActiveProfile:    in.ActiveProfile,
		RoleOverrides:    roleOverrides,
		ProjectOverrides: projectOverrides,
	}
}
