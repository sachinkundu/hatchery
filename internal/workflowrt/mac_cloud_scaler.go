package workflowrt

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/maccloud"
)

const (
	defaultCloudHatchetServerURL    = "https://homedesktop.tailde98db.ts.net:8450"
	defaultCloudHatchetGRPCHostPort = "homedesktop.tailde98db.ts.net:8451"
)

type macCloudScalerEnv struct {
	ProviderName        string
	BurstQueueThreshold int
	NoMac               maccloud.NoMacConfig
	Start               maccloud.StartRequest
	Bootstrap           maccloud.BootstrapConfig
}

func loadMacCloudScalerConfig() (macCloudScalerEnv, bool, error) {
	provider := strings.ToLower(strings.TrimSpace(os.Getenv("HATCHERY_MAC_CLOUD_PROVIDER")))
	switch provider {
	case "", "disabled":
		return macCloudScalerEnv{}, false, nil
	case "nomac":
		return loadNoMacScalerConfig()
	default:
		return macCloudScalerEnv{}, false, fmt.Errorf("unsupported HATCHERY_MAC_CLOUD_PROVIDER %q (want \"disabled\" or \"nomac\")", provider)
	}
}

func loadNoMacScalerConfig() (macCloudScalerEnv, bool, error) {
	apiKey := LoadOptionalSecret("NOMAC_API_KEY", "nomac-api-key")
	if apiKey == "" {
		return macCloudScalerEnv{}, false, errors.New("HATCHERY_MAC_CLOUD_PROVIDER=nomac requires NOMAC_API_KEY or credential nomac-api-key")
	}
	tsAuthKey := LoadOptionalSecret("HATCHERY_TAILSCALE_AUTHKEY", "tailscale-ephemeral-authkey")
	if tsAuthKey == "" {
		return macCloudScalerEnv{}, false, errors.New("HATCHERY_MAC_CLOUD_PROVIDER=nomac requires HATCHERY_TAILSCALE_AUTHKEY or credential tailscale-ephemeral-authkey")
	}
	hatchetToken := cmp.Or(
		LoadOptionalSecret("HATCHET_IOS_CLOUD_TOKEN", "hatchet-ios-cloud-token"),
		LoadOptionalSecret("HATCHET_CLIENT_TOKEN", "hatchet-token"),
	)
	if hatchetToken == "" {
		return macCloudScalerEnv{}, false, errors.New("HATCHERY_MAC_CLOUD_PROVIDER=nomac requires HATCHET_IOS_CLOUD_TOKEN or HATCHET_CLIENT_TOKEN")
	}

	burstThreshold := 0
	if raw := strings.TrimSpace(os.Getenv("HATCHERY_MAC_CLOUD_BURST_THRESHOLD")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return macCloudScalerEnv{}, false, fmt.Errorf("invalid HATCHERY_MAC_CLOUD_BURST_THRESHOLD %q (want integer >= 1)", raw)
		}
		burstThreshold = n
	}

	drive := cmp.Or(strings.TrimSpace(os.Getenv("HATCHERY_NOMAC_DRIVE")), maccloud.DefaultDriveName)
	cfg := macCloudScalerEnv{
		ProviderName:        "nomac",
		BurstQueueThreshold: burstThreshold,
		NoMac: maccloud.NoMacConfig{
			BaseURL:   strings.TrimSpace(os.Getenv("HATCHERY_NOMAC_BASE_URL")),
			APIKey:    apiKey,
			DriveName: drive,
		},
		Start: maccloud.StartRequest{
			DriveName: drive,
		},
		Bootstrap: maccloud.BootstrapConfig{
			TailscaleAuthKey:       tsAuthKey,
			HatchetServerURL:       cmp.Or(strings.TrimSpace(os.Getenv("HATCHERY_IOS_CLOUD_HATCHET_URL")), defaultCloudHatchetServerURL),
			HatchetGRPCHostPort:    cmp.Or(strings.TrimSpace(os.Getenv("HATCHERY_IOS_CLOUD_HATCHET_GRPC")), defaultCloudHatchetGRPCHostPort),
			HatchetToken:           hatchetToken,
			HomedesktopTailscaleIP: strings.TrimSpace(os.Getenv("HATCHERY_HOMEDESKTOP_TAILSCALE_IP")),
			HomedesktopHost:        strings.TrimSpace(os.Getenv("HATCHERY_HOMEDESKTOP_HOST")),
			AgyOAuthToken:          LoadOptionalSecret("HATCHERY_AGY_OAUTH_TOKEN", "agy-oauth-token"),
			ForgejoToken:           LoadOptionalSecret("FORGEJO_TOKEN", "forgejo-token"),
			ForgejoUser:            LoadOptionalSecret("FORGEJO_USER", "forgejo-user"),
			MeliousAPIKey:          LoadOptionalSecret("MELIOUS_API_KEY", "melious-api-key"),
			ExaAPIKey:              LoadOptionalSecret("EXA_API_KEY", "exa-api-key"),
			GitHubAppID:            LoadOptionalSecret("GITHUB_APP_ID", "github-app-id"),
			GitHubInstallationID:   LoadOptionalSecret("GITHUB_INSTALLATION_ID", "github-installation-id"),
			GitHubPrivateKeyPEM:    LoadOptionalSecret("GITHUB_APP_PRIVATE_KEY", "github-app-private-key"),
		},
	}
	return cfg, true, nil
}

func StartMacCloudScaler(ctx context.Context, client *hatchet.Client) error {
	cfg, enabled, err := loadMacCloudScalerConfig()
	if err != nil {
		return err
	}
	if !enabled {
		return nil
	}
	provider, err := maccloud.NewNoMacProvider(cfg.NoMac)
	if err != nil {
		return fmt.Errorf("create nomac provider: %w", err)
	}
	inspector := maccloud.NewHatchetQueueInspector(client)
	scaler, err := maccloud.NewScaler(maccloud.ScalerConfig{
		Provider:            provider,
		Inspector:           inspector,
		Bootstrap:           cfg.Bootstrap,
		StartRequest:        cfg.Start,
		BurstQueueThreshold: cfg.BurstQueueThreshold,
	})
	if err != nil {
		return fmt.Errorf("create mac cloud failover scaler: %w", err)
	}
	go scaler.Run(ctx)
	return nil
}
