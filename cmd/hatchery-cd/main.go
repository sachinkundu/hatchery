package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"hatchery/internal/forge"
)

const shutdownTimeout = 2 * time.Minute

type cdConfig struct {
	sockPath       string
	forgejoURL     string
	forgejoToken   string
	repo           string
	srcDir         string
	stagingDir     string
	stagingPrevDir string
	prodDir        string
	deployScript   string
	rollbackScript string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx)
	stop()
	if err != nil {
		log.Fatal(err)
	}
}

func loadCDConfig() (cdConfig, error) {
	srcDir := envOrDefault("HATCHERY_SRC_DIR", defaultSrcDir)
	forgejoToken, err := loadOptionalSecret("FORGEJO_TOKEN", "forgejo-token")
	if err != nil {
		return cdConfig{}, fmt.Errorf("load forgejo token: %w", err)
	}
	return cdConfig{
		sockPath:       envOrDefault("HATCHERY_CD_SOCK", defaultSockPath),
		forgejoURL:     envOrDefault("HATCHERY_FORGEJO_URL", defaultForgejoURL),
		forgejoToken:   forgejoToken,
		repo:           envOrDefault("HATCHERY_CD_REPO", defaultCDRepo),
		srcDir:         srcDir,
		stagingDir:     envOrDefault("HATCHERY_STAGING_DIR", defaultStagingDir),
		stagingPrevDir: envOrDefault("HATCHERY_STAGING_PREV_DIR", defaultStagingPrevDir),
		prodDir:        envOrDefault("HATCHERY_PROD_DIR", defaultProdDir),
		deployScript:   envOrDefault("HATCHERY_DEPLOY_SCRIPT", filepath.Join(srcDir, "deploy", "deploy-staging.sh")),
		rollbackScript: envOrDefault("HATCHERY_ROLLBACK_SCRIPT", filepath.Join(srcDir, "deploy", "rollback-staging.sh")),
	}, nil
}

func newCDServer(cfg cdConfig) (*cdServer, error) {
	var ci ciChecker
	if cfg.forgejoToken != "" {
		client, err := forge.NewForgejoClient(forge.ForgejoConfig{
			BaseURL: cfg.forgejoURL,
			Token:   cfg.forgejoToken,
		})
		if err != nil {
			return nil, fmt.Errorf("init forgejo client: %w", err)
		}
		ci = client
	}
	return &cdServer{
		repo:           cfg.repo,
		srcDir:         cfg.srcDir,
		stagingDir:     cfg.stagingDir,
		stagingPrevDir: cfg.stagingPrevDir,
		prodDir:        cfg.prodDir,
		deployScript:   cfg.deployScript,
		rollbackScript: cfg.rollbackScript,
		ci:             ci,
		runner:         execCmdRunner{},
	}, nil
}

func openListener(sockPath string) (net.Listener, func(), error) {
	if os.Getenv("LISTEN_PID") == strconv.Itoa(os.Getpid()) && os.Getenv("LISTEN_FDS") == "1" {
		socket := os.NewFile(3, "hatchery-cd.socket")
		ln, err := net.FileListener(socket)
		_ = socket.Close()
		if err != nil {
			return nil, nil, fmt.Errorf("adopt systemd socket: %w", err)
		}
		return ln, func() {}, nil
	}

	if err := os.MkdirAll(filepath.Dir(sockPath), 0o750); err != nil {
		return nil, nil, fmt.Errorf("create socket parent directory: %w", err)
	}
	if err := os.Remove(sockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, fmt.Errorf("remove stale socket %q: %w", sockPath, err)
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, nil, fmt.Errorf("listen unix %q: %w", sockPath, err)
	}
	cleanup := func() { _ = os.Remove(sockPath) }
	return ln, cleanup, nil
}

func run(ctx context.Context) error {
	cfg, err := loadCDConfig()
	if err != nil {
		return err
	}
	cdSrv, err := newCDServer(cfg)
	if err != nil {
		return err
	}
	ln, cleanup, err := openListener(cfg.sockPath)
	if err != nil {
		return err
	}
	defer cleanup()
	defer func() { _ = ln.Close() }()

	return serveHTTP(ctx, ln, cdSrv.handler())
}

func serveHTTP(ctx context.Context, ln net.Listener, handler http.Handler) error {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("hatchery-cd listening on %s", ln.Addr())
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		return err
	}
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func loadOptionalSecret(envKey, credName string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
		return v, nil
	}
	credDir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY"))
	if credDir == "" || credName == "" {
		return "", nil
	}
	path := filepath.Join(credDir, credName)
	data, err := os.ReadFile(path) //nolint:gosec // systemd CREDENTIALS_DIRECTORY with fixed credential name
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("read credential %s: %w", credName, err)
	}
	return strings.TrimSpace(string(data)), nil
}
