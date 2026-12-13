package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/cockpit"
)

func main() {
	opts, err := parseFlags(os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	runErr := run(ctx, opts)
	stop()
	if runErr != nil {
		log.Fatal(runErr)
	}
}

func run(ctx context.Context, opts cliOptions) error {
	cfg, err := loadServerConfig(opts)
	if err != nil {
		return err
	}

	cockpitSrv, cleanup, err := buildCockpitServer(cfg)
	if err != nil {
		return err
	}
	defer cleanup()

	srv := newHTTPServer(cfg.listenAddr, cockpitSrv.handler())
	return serveUntilCanceled(ctx, srv, cfg)
}

func buildCockpitServer(cfg serverConfig) (*cockpitServer, func(), error) {
	auth := newAuthenticator(cfg.allowedUsers, cfg.adminUsers, cfg.devLocal, cfg.devLocalReadOnly)
	if cfg.demo {
		demo, err := newDemoBackend(cfg.modelsFile, demoStreamTickInterval)
		if err != nil {
			return nil, nil, err
		}
		srv := newCockpitServer(cockpitServerOptions{
			Store:      demo.store,
			Streams:    demo.streams,
			Auth:       auth,
			ModelsFile: demo.modelsFile,
		})
		return srv, demo.cleanup, nil
	}

	prodClient, err := hatchet.NewClient(hatchet.WithToken(cfg.prodHatchetToken))
	if err != nil {
		return nil, nil, fmt.Errorf("create production hatchet client: %w", err)
	}

	var stagingClient *hatchet.Client
	if cfg.hasStaging {
		stagingClient, err = hatchet.NewClient(hatchet.WithToken(cfg.stagingHatchetToken))
		if err != nil {
			return nil, nil, fmt.Errorf("create staging hatchet client: %w", err)
		}
	}

	store := cockpit.NewStore(cockpit.StoreConfig{
		ProdClient:      cockpit.NewHatchetTenantClient(prodClient),
		StagingClient:   cockpit.NewHatchetTenantClient(stagingClient),
		ProdProjects:    cfg.prodProjects,
		StagingProjects: cfg.stagingProjects,
	})
	streams := newHatchetStreamSubscriber(prodClient, stagingClient)
	srv := newCockpitServer(cockpitServerOptions{
		Store:      store,
		Streams:    streams,
		CD:         newUnixCDPromotionClient(""),
		Auth:       auth,
		ModelsFile: cfg.modelsFile,
	})
	return srv, func() {}, nil
}

func serveUntilCanceled(ctx context.Context, srv *http.Server, cfg serverConfig) error {
	errCh := make(chan error, 1)
	go func() {
		mode := "live"
		if cfg.demo {
			mode = "demo"
		}
		log.Printf("hatchery-ui (%s) listening on %q (staging=%t, dev_local=%t)", mode, cfg.listenAddr, cfg.hasStaging, cfg.devLocal) //nolint:gosec // listenAddr is validated by net.SplitHostPort and quoted with %q
		if serveErr := srv.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case serveErr := <-errCh:
		return serveErr
	}
}
