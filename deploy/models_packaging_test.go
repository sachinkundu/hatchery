package deploy_test

import (
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"hatchery/internal/models"
)

func TestSystemdUnitsMountModelsConfigReadOnlyAndIsolateSecrets(t *testing.T) {
	workerUnits := []string{
		"hatchery.service",
		"hatchery-staging.service",
	}
	for _, unit := range workerUnits {
		t.Run(unit, func(t *testing.T) {
			raw, err := os.ReadFile(unit)
			if err != nil {
				t.Fatalf("read %s: %v", unit, err)
			}
			lines := strings.Split(string(raw), "\n")
			hasBindRO := false
			hasModelsEnv := false
			for _, line := range lines {
				trimmed := strings.TrimSpace(line)
				if trimmed == "BindReadOnlyPaths=-/var/lib/hatchery-config" {
					hasBindRO = true
				}
				if trimmed == "Environment=HATCHERY_MODELS_FILE=/var/lib/hatchery-config/models.json" {
					hasModelsEnv = true
				}
				if strings.HasPrefix(trimmed, "StateDirectory=") && strings.Contains(trimmed, "hatchery-config") {
					t.Errorf("%s must not claim StateDirectory for hatchery-config (read-only mount required): %s", unit, trimmed)
				}
				if (strings.HasPrefix(trimmed, "ReadWritePaths=") || strings.HasPrefix(trimmed, "BindPaths=")) &&
					strings.Contains(trimmed, "hatchery-config") {
					t.Errorf("%s must not mount hatchery-config read-write: %s", unit, trimmed)
				}
				if strings.Contains(trimmed, "melious-api-key") || strings.Contains(trimmed, "exa-api-key") {
					t.Errorf("%s must not load melious-api-key or exa-api-key (only hatchery-runner.service should): %s", unit, trimmed)
				}
				if strings.HasPrefix(trimmed, "LoadCredential=") && strings.Contains(trimmed, "/var/lib/hatchery-config") {
					t.Errorf("%s must load secrets strictly from /etc/hatchery/, not /var/lib/hatchery-config: %s", unit, trimmed)
				}
			}
			if !hasBindRO {
				t.Errorf("%s missing BindReadOnlyPaths=-/var/lib/hatchery-config", unit)
			}
			if !hasModelsEnv {
				t.Errorf("%s missing Environment=HATCHERY_MODELS_FILE=/var/lib/hatchery-config/models.json", unit)
			}
		})
	}

	t.Run("hatchery-runner.service loads melious-api-key and exa-api-key from /etc/hatchery", func(t *testing.T) {
		raw, err := os.ReadFile("hatchery-runner.service")
		if err != nil {
			t.Fatalf("read hatchery-runner.service: %v", err)
		}
		if !strings.Contains(string(raw), "LoadCredential=melious-api-key:/etc/hatchery/melious-api-key") {
			t.Errorf("hatchery-runner.service missing LoadCredential=melious-api-key:/etc/hatchery/melious-api-key")
		}
		if !strings.Contains(string(raw), "LoadCredential=exa-api-key:/etc/hatchery/exa-api-key") {
			t.Errorf("hatchery-runner.service missing LoadCredential=exa-api-key:/etc/hatchery/exa-api-key")
		}
	})
}

func TestModelsExampleJSONParsesCleanly(t *testing.T) {
	cfg, loaded, err := models.Load("models.example.json")
	if err != nil {
		t.Fatalf("models.Load(models.example.json): %v", err)
	}
	if !loaded {
		t.Fatal("expected models.example.json to be loaded from disk")
	}
	if !reflect.DeepEqual(cfg, models.DefaultConfig()) {
		t.Fatalf("models.example.json differs from models.DefaultConfig()")
	}

	profile, ok := cfg.Profiles[models.ProfileMeliousReviews]
	if !ok {
		t.Fatalf("models.example.json missing %q profile", models.ProfileMeliousReviews)
	}
	for _, role := range []string{
		models.RolePlanReviewer,
		models.RoleDemoPlanner,
		models.RoleCodeReviewer,
		models.RoleBugReviewer,
	} {
		if got := profile[role]; got != "melious/glm-5.3" {
			t.Errorf("profile %q role %q = %q, want melious/glm-5.3", models.ProfileMeliousReviews, role, got)
		}
	}
	for _, visionRole := range []string{models.RoleDemoVerifier, models.RoleFeedbackTriager} {
		if !models.RequiresVision(visionRole) {
			t.Errorf("RequiresVision(%q) = false, want true", visionRole)
		}
		if got := profile[visionRole]; got != "melious/glm-5.3-flash" {
			t.Errorf("profile %q role %q = %q, want melious/glm-5.3-flash", models.ProfileMeliousReviews, visionRole, got)
		}
	}
	if got := cfg.Profiles[models.ProfileAllUltra][models.RoleFeedbackTriager]; got != "ultra/gemini-4-neon-high" {
		t.Errorf("profile %q role %q = %q, want ultra/gemini-4-neon-high", models.ProfileAllUltra, models.RoleFeedbackTriager, got)
	}
	if _, err := models.ResolveRole(cfg, models.ResolveInput{
		Env:              models.EnvProd,
		Role:             models.RoleFeedbackTriager,
		PayloadOverrides: map[string]string{models.RoleFeedbackTriager: "melious/glm-5.3"},
	}); err == nil || !strings.Contains(err.Error(), `requires "image" modality`) {
		t.Errorf("ResolveRole(feedback_triager, melious/glm-5.3) = %v, want image modality error", err)
	}
	for _, visionModel := range []string{"melious/glm-5.3-flash", "ultra/gemini-4-neon-high"} {
		res, err := models.ResolveRole(cfg, models.ResolveInput{
			Env:              models.EnvProd,
			Role:             models.RoleFeedbackTriager,
			PayloadOverrides: map[string]string{models.RoleFeedbackTriager: visionModel},
		})
		if err != nil || res.ID != visionModel {
			t.Errorf("ResolveRole(feedback_triager, %q) = (%+v, %v), want (%s, nil)", visionModel, res, err, visionModel)
		}
	}
}

func parsePlistXMLDict(t *testing.T, path string) (map[string]string, map[string]string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	dec := xml.NewDecoder(strings.NewReader(string(raw)))
	top := make(map[string]string)
	env := make(map[string]string)

	var (
		depth    int
		inEnv    bool
		lastKey  string
		inKeyTag bool
		inStrTag bool
	)
	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("parse XML %s: %v", path, err)
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "dict":
				depth++
				if depth == 2 && lastKey == "EnvironmentVariables" {
					inEnv = true
				}
			case "key":
				inKeyTag = true
			case "string":
				inStrTag = true
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "dict":
				if depth == 2 && inEnv {
					inEnv = false
				}
				depth--
			case "key":
				inKeyTag = false
			case "string":
				inStrTag = false
			}
		case xml.CharData:
			text := strings.TrimSpace(string(el))
			if text == "" {
				continue
			}
			if inKeyTag {
				lastKey = text
			} else if inStrTag && lastKey != "" {
				if inEnv {
					env[lastKey] = text
				} else if depth == 1 {
					top[lastKey] = text
				}
				lastKey = ""
			}
		}
	}
	return top, env
}

func TestMacOSLaunchAgentPlists(t *testing.T) {
	cases := []struct {
		file         string
		wantLabel    string
		wantProfile  string
		wantLogPath  string
		wantOpenCode string
		wantLocalBin string
	}{
		{
			file:         "com.hatchery.ios-worker.plist",
			wantLabel:    "com.hatchery.ios-worker",
			wantProfile:  "default",
			wantLogPath:  "/Users/sachin/Library/Logs/hatchery-macos.log",
			wantOpenCode: "/Users/sachin/.opencode/bin",
			wantLocalBin: "/Users/sachin/.local/bin",
		},
		{
			file:         "com.hatchery.ios-worker-staging.plist",
			wantLabel:    "com.hatchery.ios-worker-staging",
			wantProfile:  "staging",
			wantLogPath:  "/Users/sachin/Library/Logs/hatchery-macos-staging.log",
			wantOpenCode: "/Users/sachin/.opencode/bin",
			wantLocalBin: "/Users/sachin/.local/bin",
		},
	}

	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			top, env := parsePlistXMLDict(t, tc.file)
			if got := top["Label"]; got != tc.wantLabel {
				t.Errorf("Label = %q, want %q", got, tc.wantLabel)
			}
			if got := top["StandardOutPath"]; got != tc.wantLogPath {
				t.Errorf("StandardOutPath = %q, want %q", got, tc.wantLogPath)
			}
			if got := top["StandardErrorPath"]; got != tc.wantLogPath {
				t.Errorf("StandardErrorPath = %q, want %q", got, tc.wantLogPath)
			}
			if got := env["HATCHET_PROFILE"]; got != tc.wantProfile {
				t.Errorf("HATCHET_PROFILE = %q, want %q", got, tc.wantProfile)
			}
			pathEntries := strings.Split(env["PATH"], ":")
			if !slices.Contains(pathEntries, tc.wantOpenCode) {
				t.Errorf("PATH %q missing %q", env["PATH"], tc.wantOpenCode)
			}
			if !slices.Contains(pathEntries, tc.wantLocalBin) {
				t.Errorf("PATH %q missing %q", env["PATH"], tc.wantLocalBin)
			}
		})
	}
}

func TestDeployStagingPreservesModelsConfig(t *testing.T) {
	scriptBytes, err := os.ReadFile(deployScriptPath(t))
	if err != nil {
		t.Fatalf("read deploy-staging.sh: %v", err)
	}
	scriptText := string(scriptBytes)
	if strings.Contains(scriptText, "hatchery-config") || strings.Contains(scriptText, "models.json") {
		t.Fatalf("deploy-staging.sh must never touch /var/lib/hatchery-config or models.json")
	}

	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	stagingDir := filepath.Join(tmp, "opt-hatchery-staging")
	stagingPrevDir := filepath.Join(tmp, "opt-hatchery-staging-prev")
	configDir := filepath.Join(tmp, "var-lib-hatchery-config")
	lockFile := filepath.Join(tmp, "deploy.lock")
	systemctlLog := filepath.Join(tmp, "systemctl.log")

	sha1 := initFixtureRepo(t, srcDir, true)
	sha2 := commitFixturePromptChange(t, srcDir, "updated prompt v2\n", "commit v2")

	// Seed a custom sibling /var/lib/hatchery-config/models.json and a canary file inside stagingDir.
	customModelsPath := filepath.Join(configDir, "models.json")
	customModelsJSON := `{"version":7,"custom_marker":"operator-tuned-routing"}` + "\n"
	writeBinaryFile(t, customModelsPath, []byte(customModelsJSON), 0o644)

	stagingCanaryModels := filepath.Join(stagingDir, "models.json")
	writeBinaryFile(t, stagingCanaryModels, []byte(customModelsJSON), 0o644)

	before := snapshotFiles(t, []string{customModelsPath, stagingCanaryModels})

	env := map[string]string{
		"HATCHERY_SRC_DIR":          srcDir,
		"HATCHERY_STAGING_DIR":      stagingDir,
		"HATCHERY_STAGING_PREV_DIR": stagingPrevDir,
		"HATCHERY_MODELS_FILE":      customModelsPath,
		"HATCHERY_GO":               writeGoBuildStub(t, tmp, ""),
		"HATCHERY_SYSTEMCTL":        writeSystemctlStub(t, tmp, systemctlLog, 0),
		"HATCHERY_LOCK_FILE":        lockFile,
		"HATCHERY_NO_FETCH":         "1",
		"HATCHERY_SETTLE_SECONDS":   "0",
	}

	for _, ref := range []string{sha1, sha2} {
		stdout, stderr, runErr := runDeploy(t, env, "--ref", ref)
		if runErr != nil {
			t.Fatalf("deploy-staging.sh --ref %s failed: %v\nstdout:\n%s\nstderr:\n%s", ref, runErr, stdout, stderr)
		}
		assertFilesUnchanged(t, before)
	}
}

func TestPromoteProdPreservesModelsConfig(t *testing.T) {
	scriptBytes, err := os.ReadFile(promoteScriptPath(t))
	if err != nil {
		t.Fatalf("read promote-prod.sh: %v", err)
	}
	scriptText := string(scriptBytes)
	if strings.Contains(scriptText, "hatchery-config") || strings.Contains(scriptText, "models.json") {
		t.Fatalf("promote-prod.sh must never touch /var/lib/hatchery-config or models.json")
	}

	f := newPromoteFixture(t, nil, nil, nil, 0)
	customModelsPath := filepath.Join(f.tmp, "var-lib-hatchery-config", "models.json")
	customModelsJSON := `{"version":9,"custom_marker":"live-prod-routing"}` + "\n"
	writeBinaryFile(t, customModelsPath, []byte(customModelsJSON), 0o644)

	prodCanaryModels := filepath.Join(f.prodDir, "models.json")
	writeBinaryFile(t, prodCanaryModels, []byte(customModelsJSON), 0o644)

	before := snapshotFiles(t, []string{customModelsPath, prodCanaryModels})

	env := f.env()
	env["HATCHERY_MODELS_FILE"] = customModelsPath

	stdout, stderr, err := runScript(t, promoteScriptPath(t), env)
	if err != nil {
		t.Fatalf("promote-prod.sh failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	assertFilesUnchanged(t, before)

	rbOut, rbErr, err := runScript(t, rollbackScriptPath(t), env)
	if err != nil {
		t.Fatalf("rollback-prod.sh failed: %v\nstdout:\n%s\nstderr:\n%s", err, rbOut, rbErr)
	}
	assertFilesUnchanged(t, before)
}
