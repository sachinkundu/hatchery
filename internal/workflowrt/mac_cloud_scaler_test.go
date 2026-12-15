package workflowrt

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hatchery/internal/maccloud"
)

func TestLoadMacCloudScalerConfig(t *testing.T) {
	t.Run("disabled by default when unset or disabled", func(t *testing.T) {
		for _, val := range []string{"", "disabled", "DISABLED"} {
			t.Setenv("HATCHERY_MAC_CLOUD_PROVIDER", val)
			_, enabled, err := loadMacCloudScalerConfig()
			if err != nil || enabled {
				t.Fatalf("val=%q: got enabled=%v err=%v, want (false, nil)", val, enabled, err)
			}
		}
		// StartMacCloudScaler with nil client must be a clean no-op when disabled.
		t.Setenv("HATCHERY_MAC_CLOUD_PROVIDER", "")
		if err := StartMacCloudScaler(context.Background(), nil); err != nil {
			t.Fatalf("StartMacCloudScaler disabled error = %v", err)
		}
	})

	t.Run("unknown provider fails closed", func(t *testing.T) {
		t.Setenv("HATCHERY_MAC_CLOUD_PROVIDER", "unknown-cloud")
		if _, _, err := loadMacCloudScalerConfig(); err == nil {
			t.Fatal("expected error for unknown provider")
		}
	})

	t.Run("nomac requires API key, Tailscale key, and Hatchet token", func(t *testing.T) {
		t.Setenv("HATCHERY_MAC_CLOUD_PROVIDER", "nomac")
		t.Setenv("CREDENTIALS_DIRECTORY", t.TempDir())
		t.Setenv("NOMAC_API_KEY", "")
		t.Setenv("HATCHERY_TAILSCALE_AUTHKEY", "")
		t.Setenv("HATCHET_IOS_CLOUD_TOKEN", "")
		t.Setenv("HATCHET_CLIENT_TOKEN", "")

		if _, _, err := loadMacCloudScalerConfig(); err == nil || !strings.Contains(err.Error(), "NOMAC_API_KEY") {
			t.Fatalf("missing NOMAC_API_KEY err = %v", err)
		}

		t.Setenv("NOMAC_API_KEY", "nm_test_key")
		if _, _, err := loadMacCloudScalerConfig(); err == nil || !strings.Contains(err.Error(), "HATCHERY_TAILSCALE_AUTHKEY") {
			t.Fatalf("missing HATCHERY_TAILSCALE_AUTHKEY err = %v", err)
		}

		t.Setenv("HATCHERY_TAILSCALE_AUTHKEY", "tskey-auth-ephem")
		if _, _, err := loadMacCloudScalerConfig(); err == nil || !strings.Contains(err.Error(), "HATCHET_IOS_CLOUD_TOKEN") {
			t.Fatalf("missing hatchet token err = %v", err)
		}
	})

	t.Run("nomac loads systemd credentials and applies homedesktop defaults", func(t *testing.T) {
		credDir := t.TempDir()
		writeCred := func(name, value string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(credDir, name), []byte(value+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		writeCred("nomac-api-key", "nm_cred_key")
		writeCred("tailscale-ephemeral-authkey", "tskey-cred-ephem")
		writeCred("agy-oauth-token", `{"token":{"access_token":"tok"}}`)
		writeCred("forgejo-token", "fg_cred_tok")
		writeCred("forgejo-user", "hatchery-bot")
		writeCred("melious-api-key", "sk-mel-cred")

		t.Setenv("CREDENTIALS_DIRECTORY", credDir)
		t.Setenv("HATCHERY_MAC_CLOUD_PROVIDER", "nomac")
		t.Setenv("NOMAC_API_KEY", "")
		t.Setenv("HATCHERY_TAILSCALE_AUTHKEY", "")
		t.Setenv("HATCHET_IOS_CLOUD_TOKEN", "")
		t.Setenv("HATCHET_CLIENT_TOKEN", "jwt.fallback.token")
		t.Setenv("HATCHERY_AGY_OAUTH_TOKEN", "")
		t.Setenv("FORGEJO_TOKEN", "")
		t.Setenv("FORGEJO_USER", "")
		t.Setenv("MELIOUS_API_KEY", "")
		t.Setenv("HATCHERY_IOS_CLOUD_HATCHET_URL", "")
		t.Setenv("HATCHERY_IOS_CLOUD_HATCHET_GRPC", "")

		cfg, enabled, err := loadMacCloudScalerConfig()
		if err != nil || !enabled {
			t.Fatalf("loadMacCloudScalerConfig = (%+v, %v, %v)", cfg, enabled, err)
		}
		if cfg.NoMac.APIKey != "nm_cred_key" || cfg.NoMac.DriveName != maccloud.DefaultDriveName {
			t.Fatalf("unexpected NoMac config: %+v", cfg.NoMac)
		}
		if cfg.Bootstrap.TailscaleAuthKey != "tskey-cred-ephem" ||
			cfg.Bootstrap.HatchetToken != "jwt.fallback.token" ||
			cfg.Bootstrap.HatchetServerURL != defaultCloudHatchetServerURL ||
			cfg.Bootstrap.HatchetGRPCHostPort != defaultCloudHatchetGRPCHostPort ||
			cfg.Bootstrap.AgyOAuthToken != `{"token":{"access_token":"tok"}}` ||
			cfg.Bootstrap.ForgejoToken != "fg_cred_tok" ||
			cfg.Bootstrap.ForgejoUser != "hatchery-bot" ||
			cfg.Bootstrap.MeliousAPIKey != "sk-mel-cred" {
			t.Fatalf("unexpected Bootstrap config: %+v", cfg.Bootstrap)
		}
		if cfg.BurstQueueThreshold != 0 {
			t.Fatalf("default BurstQueueThreshold = %d, want 0 (defers to scaler default 1)", cfg.BurstQueueThreshold)
		}

		t.Setenv("HATCHERY_MAC_CLOUD_BURST_THRESHOLD", "3")
		cfg, enabled, err = loadMacCloudScalerConfig()
		if err != nil || !enabled || cfg.BurstQueueThreshold != 3 {
			t.Fatalf("custom BurstQueueThreshold = (%d, %v, %v), want (3, true, nil)", cfg.BurstQueueThreshold, enabled, err)
		}

		t.Setenv("HATCHERY_MAC_CLOUD_BURST_THRESHOLD", "0")
		if _, _, err := loadMacCloudScalerConfig(); err == nil {
			t.Fatal("expected error for HATCHERY_MAC_CLOUD_BURST_THRESHOLD=0")
		}
	})
}
