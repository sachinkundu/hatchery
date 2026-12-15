package main

import (
	"errors"
	"flag"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"hatchery/internal/linear"
	"hatchery/internal/models"
)

const (
	defaultListenAddr = "127.0.0.1:8110"
	shutdownTimeout   = 10 * time.Second
)

type cliOptions struct {
	listenAddr       string
	allowNonLoopback bool
	devLocal         bool
	devLocalReadOnly bool
	demo             bool
}

type serverConfig struct {
	listenAddr          string
	allowNonLoopback    bool
	devLocal            bool
	devLocalReadOnly    bool
	demo                bool
	prodHatchetToken    string
	stagingHatchetToken string
	linearInternalURL   string
	hasStaging          bool
	prodProjects        map[string]linear.ProjectConfig
	stagingProjects     map[string]linear.ProjectConfig
	modelsFile          string
	allowedUsers        []string
	adminUsers          []string
}

func parseFlags(args []string) (cliOptions, error) {
	fs := flag.NewFlagSet("hatchery-ui", flag.ContinueOnError)
	var opts cliOptions
	fs.StringVar(&opts.listenAddr, "listen", "", "HTTP listen address (defaults to HATCHERY_UI_LISTEN or 127.0.0.1:8110)")
	fs.BoolVar(&opts.allowNonLoopback, "allow-non-loopback", false, "allow binding to a non-loopback network interface")
	fs.BoolVar(&opts.devLocal, "dev-local", false, "enable local development auth fallback (loopback only)")
	fs.BoolVar(&opts.devLocalReadOnly, "dev-local-readonly", false, "with --dev-local, default missing identity to non-admin read-only user")
	fs.BoolVar(&opts.demo, "demo", false, "run with in-memory blueprint demo fixtures (requires --dev-local on loopback)")
	if err := fs.Parse(args); err != nil {
		return cliOptions{}, err
	}
	return opts, nil
}

func loadServerConfig(opts cliOptions) (serverConfig, error) {
	listenAddr := strings.TrimSpace(opts.listenAddr)
	if listenAddr == "" {
		listenAddr = strings.TrimSpace(os.Getenv("HATCHERY_UI_LISTEN"))
	}
	if listenAddr == "" {
		listenAddr = defaultListenAddr
	}

	if err := validateListenAndFlags(listenAddr, opts); err != nil {
		return serverConfig{}, err
	}

	modelsFile := strings.TrimSpace(os.Getenv(models.EnvModelsFile))
	if modelsFile == "" && !opts.demo {
		modelsFile = models.DefaultModelsFile
	}

	cfg := serverConfig{
		listenAddr:       listenAddr,
		allowNonLoopback: opts.allowNonLoopback,
		devLocal:         opts.devLocal,
		devLocalReadOnly: opts.devLocalReadOnly,
		demo:             opts.demo,
		modelsFile:       modelsFile,
		allowedUsers:     splitCSV(os.Getenv("HATCHERY_UI_ALLOWED_USERS")),
		adminUsers:       splitCSV(os.Getenv("HATCHERY_UI_ADMINS")),
	}
	if opts.demo {
		cfg.hasStaging = true
		return cfg, nil
	}

	if err := loadRuntimeCredentialsAndProjects(&cfg); err != nil {
		return serverConfig{}, err
	}
	return cfg, nil
}

func loadRuntimeCredentialsAndProjects(cfg *serverConfig) error {
	prodToken, err := loadSecret("HATCHET_CLIENT_TOKEN", "hatchet-token")
	if err != nil {
		return fmt.Errorf("load production hatchet token: %w", err)
	}
	stagingToken, err := loadOptionalSecret("HATCHET_STAGING_CLIENT_TOKEN", "hatchet-staging-token")
	if err != nil {
		return fmt.Errorf("load staging hatchet token: %w", err)
	}

	prodProjects, stagingProjects, err := loadProjectRegistries()
	if err != nil {
		return err
	}

	linearURL := strings.TrimSpace(os.Getenv("HATCHERY_LINEAR_INTERNAL_URL"))
	if linearURL == "" {
		linearURL = "http://127.0.0.1:8100"
	}

	cfg.prodHatchetToken = prodToken
	cfg.stagingHatchetToken = stagingToken
	cfg.linearInternalURL = strings.TrimRight(linearURL, "/")
	cfg.hasStaging = strings.TrimSpace(stagingToken) != ""
	cfg.prodProjects = prodProjects
	cfg.stagingProjects = stagingProjects
	return nil
}

func validateListenAndFlags(listenAddr string, opts cliOptions) error {
	loopback, err := isLoopbackListenAddr(listenAddr)
	if err != nil {
		return err
	}
	if !loopback && !opts.allowNonLoopback {
		return fmt.Errorf("refusing to listen on non-loopback address %q without --allow-non-loopback", listenAddr)
	}
	if opts.devLocal && !loopback {
		return fmt.Errorf("--dev-local is strictly forbidden on non-loopback address %q", listenAddr)
	}
	if opts.devLocalReadOnly && !opts.devLocal {
		return errors.New("--dev-local-readonly requires --dev-local")
	}
	if opts.demo && !opts.devLocal {
		return errors.New("--demo requires --dev-local on a loopback listen address")
	}
	return nil
}

func isLoopbackListenAddr(addr string) (bool, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false, fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if strings.TrimSpace(port) == "" {
		return false, fmt.Errorf("invalid listen address %q: missing port", addr)
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return false, nil
	}
	if strings.EqualFold(host, "localhost") {
		return true, nil
	}
	ip, parseErr := netip.ParseAddr(host)
	return parseErr == nil && ip.IsLoopback(), nil
}

func loadProjectRegistries() (prod, staging map[string]linear.ProjectConfig, err error) {
	prodRaw, err := loadOptionalProjectFile("HATCHERY_PROJECTS_FILE", "projects.json")
	if err != nil {
		return nil, nil, fmt.Errorf("load production projects: %w", err)
	}
	stagingRaw, err := loadOptionalProjectFile("HATCHERY_STAGING_PROJECTS_FILE", "projects-staging.json")
	if err != nil {
		return nil, nil, fmt.Errorf("load staging projects: %w", err)
	}

	prod = make(map[string]linear.ProjectConfig, len(prodRaw))
	staging = make(map[string]linear.ProjectConfig, len(stagingRaw))

	maps.Copy(staging, stagingRaw)
	for name, pcfg := range prodRaw {
		if pcfg.EffectiveEnv() == linear.EnvStaging {
			if _, exists := staging[name]; !exists {
				staging[name] = pcfg
			}
			continue
		}
		prod[name] = pcfg
	}
	return prod, staging, nil
}

func loadOptionalProjectFile(envKey, credName string) (map[string]linear.ProjectConfig, error) {
	if path := strings.TrimSpace(os.Getenv(envKey)); path != "" {
		return linear.LoadProjectRegistry(path)
	}
	credDir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY"))
	if credDir == "" || credName == "" {
		return map[string]linear.ProjectConfig{}, nil
	}
	path := filepath.Join(credDir, credName)
	data, err := os.ReadFile(path) //nolint:gosec // path is systemd CREDENTIALS_DIRECTORY + fixed credential name
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]linear.ProjectConfig{}, nil
		}
		return nil, fmt.Errorf("read credential %s: %w", credName, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return map[string]linear.ProjectConfig{}, nil
	}
	return linear.ParseProjectRegistry(data)
}

func loadSecret(envKey, credName string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
		return v, nil
	}
	credDir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY"))
	if credDir != "" && credName != "" {
		path := filepath.Join(credDir, credName)
		data, err := os.ReadFile(path) //nolint:gosec // path is systemd CREDENTIALS_DIRECTORY + fixed credential name
		if err != nil {
			return "", fmt.Errorf("read credential %s: %w", credName, err)
		}
		if v := strings.TrimSpace(string(data)); v != "" {
			return v, nil
		}
	}
	return "", fmt.Errorf("missing %s (and systemd credential %s)", envKey, credName)
}

func loadOptionalSecret(envKey, credName string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
		return v, nil
	}
	credDir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY"))
	if credDir != "" && credName != "" {
		path := filepath.Join(credDir, credName)
		data, err := os.ReadFile(path) //nolint:gosec // path is systemd CREDENTIALS_DIRECTORY + fixed credential name
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", nil
			}
			return "", fmt.Errorf("read credential %s: %w", credName, err)
		}
		return strings.TrimSpace(string(data)), nil
	}
	return "", nil
}

func splitCSV(raw string) []string {
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
