package microvm

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestValidJobID(t *testing.T) {
	cases := []struct {
		id   string
		want bool
	}{
		{"550e8400-e29b-41d4-a716-446655440000", true},
		{"00000000-0000-0000-0000-000000000000", true},
		{"550e8400-e29b-41d4-a716-446655440000-intake-1", true},
		{"550e8400-e29b-41d4-a716-446655440000-plan-review-2", true},
		{"550e8400-e29b-41d4-a716-446655440000-ci-fix-12", true},
		{"550E8400-E29B-41D4-A716-446655440000", false},
		{"550e8400-e29b-41d4-a716-446655440000-UPPER-1", false},
		{"550e8400-e29b-41d4-a716-446655440000-intake", false},
		{"550e8400-e29b-41d4-a716-446655440000-intake-01234", false},
		{"not-a-uuid", false},
		{"../550e8400-e29b-41d4-a716-446655440000", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := ValidJobID(tc.id); got != tc.want {
			t.Errorf("ValidJobID(%q) = %v, want %v", tc.id, got, tc.want)
		}
	}
}

func TestValidWorkspaceSize(t *testing.T) {
	if WorkspaceBytes != 8<<30 {
		t.Fatalf("WorkspaceBytes = %d, want %d", WorkspaceBytes, int64(8<<30))
	}
	if LegacyWorkspaceBytes != 2<<30 {
		t.Fatalf("LegacyWorkspaceBytes = %d, want %d", LegacyWorkspaceBytes, int64(2<<30))
	}
	cases := []struct {
		size int64
		want bool
	}{
		{8 << 30, true},
		{2 << 30, true},
		{-1, false},
		{0, false},
		{1 << 30, false},
		{4 << 30, false},
		{16 << 30, false},
	}
	for _, tc := range cases {
		if got := ValidWorkspaceSize(tc.size); got != tc.want {
			t.Errorf("ValidWorkspaceSize(%d) = %v, want %v", tc.size, got, tc.want)
		}
	}
}

func TestValidImageName(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"a.ext4", true},
		{"base.ext4", true},
		{"proj-go-1.26.ext4", true},
		{"my_image-2.0.ext4", true},
		{"0abc.ext4", true},
		{strings.Repeat("a", 128) + ".ext4", true},
		{"", false},
		{".ext4", false},
		{"../a.ext4", false},
		{"a/b.ext4", false},
		{"a..b.ext4", false},
		{"a..ext4", false},
		{"Upper.ext4", false},
		{"-leading.ext4", false},
		{"_leading.ext4", false},
		{".hidden.ext4", false},
		{"image.img", false},
		{"image.ext4.gz", false},
		{"image.tar.gz", false},
		{strings.Repeat("a", 129) + ".ext4", false},
		{"a\\b.ext4", false},
		{"a b.ext4", false},
	}
	for _, tc := range cases {
		if got := ValidImageName(tc.name); got != tc.want {
			t.Errorf("ValidImageName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestStepJobID(t *testing.T) {
	const runID = "550e8400-e29b-41d4-a716-446655440000"
	got, err := StepJobID(runID, "plan-review", 2)
	if err != nil {
		t.Fatalf("StepJobID valid: %v", err)
	}
	want := runID + "-plan-review-2"
	if got != want {
		t.Fatalf("StepJobID = %q, want %q", got, want)
	}

	invalid := []struct {
		name  string
		runID string
		stage string
		cycle int
	}{
		{"bad uuid", "not-a-uuid", "intake", 1},
		{"step id as run id", runID + "-intake-1", "plan", 1},
		{"empty stage", runID, "", 1},
		{"uppercase stage", runID, "Plan", 1},
		{"path traversal stage", runID, "../evil", 1},
		{"zero cycle", runID, "intake", 0},
		{"negative cycle", runID, "intake", -1},
		{"cycle too large", runID, "intake", 10000},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := StepJobID(tc.runID, tc.stage, tc.cycle); err == nil {
				t.Fatalf("StepJobID(%q, %q, %d) succeeded, want error", tc.runID, tc.stage, tc.cycle)
			}
		})
	}
}

func TestRequestValidate(t *testing.T) {
	const validUUID = "550e8400-e29b-41d4-a716-446655440000"
	cases := []struct {
		name    string
		req     Request
		wantErr bool
	}{
		{
			name: "source only",
			req:  Request{Source: "package main\nfunc main() {}\n"},
		},
		{
			name: "command only",
			req:  Request{Command: "echo hi"},
		},
		{
			name: "command with tar.gz bundle",
			req:  Request{Command: "ls", Bundle: "repo-v1.0.tar.gz"},
		},
		{
			name: "command with tar bundle",
			req:  Request{Command: "ls", Bundle: "repo.tar"},
		},
		{
			name: "command with resume_from",
			req:  Request{Command: "ls", ResumeFrom: validUUID},
		},
		{
			name: "command with step job resume_from, model, and credentials",
			req: Request{
				Command:     "agy -p hi",
				ResumeFrom:  validUUID + "-intake-1",
				Model:       "gemini-4-neon-medium",
				Credentials: []string{CredentialAgy, CredentialForgejo},
			},
		},
		{
			name: "command with melious credential",
			req: Request{
				Command:     "opencode run --standalone --format json --auto --archived hi",
				Model:       "melious/glm-5.3",
				Credentials: []string{CredentialMelious, CredentialGitHub},
			},
		},
		{
			name: "command with mobbin credential",
			req: Request{
				Command:     "agy -p design",
				Model:       "gemini-4-neon-medium",
				Credentials: []string{CredentialAgy, CredentialMobbin, CredentialForgejo},
			},
		},
		{
			name: "command with custom rootfs image",
			req:  Request{Command: "go test ./...", Image: "proj-go-1.26.ext4"},
		},
		{
			name: "command with prod tenant_env",
			req:  Request{Command: "echo hi", TenantEnv: TenantEnvProd},
		},
		{
			name: "command with staging tenant_env",
			req:  Request{Command: "echo hi", TenantEnv: TenantEnvStaging},
		},
		{
			name: "source with staging tenant_env",
			req:  Request{Source: "package main\nfunc main() {}\n", TenantEnv: TenantEnvStaging},
		},
		{
			name:    "command with invalid tenant_env",
			req:     Request{Command: "echo hi", TenantEnv: "dev"},
			wantErr: true,
		},
		{
			name:    "command with uppercase tenant_env",
			req:     Request{Command: "echo hi", TenantEnv: "PROD"},
			wantErr: true,
		},
		{
			name: "timeout fixture with built-in source",
			req:  Request{Source: FixtureSource, Fixture: true},
		},
		{
			name:    "neither source nor command",
			req:     Request{},
			wantErr: true,
		},
		{
			name:    "both source and command",
			req:     Request{Source: "package main", Command: "ls"},
			wantErr: true,
		},
		{
			name:    "source with bundle",
			req:     Request{Source: "package main", Bundle: "a.tar.gz"},
			wantErr: true,
		},
		{
			name:    "source with resume_from",
			req:     Request{Source: "package main", ResumeFrom: validUUID},
			wantErr: true,
		},
		{
			name:    "source with image",
			req:     Request{Source: "package main", Image: "proj-go-1.26.ext4"},
			wantErr: true,
		},
		{
			name:    "command with traversal image",
			req:     Request{Command: "ls", Image: "../a.ext4"},
			wantErr: true,
		},
		{
			name:    "command with slash image",
			req:     Request{Command: "ls", Image: "a/b.ext4"},
			wantErr: true,
		},
		{
			name:    "command with double-dot image",
			req:     Request{Command: "ls", Image: "a..b.ext4"},
			wantErr: true,
		},
		{
			name:    "command with uppercase image",
			req:     Request{Command: "ls", Image: "MyImage.ext4"},
			wantErr: true,
		},
		{
			name:    "command with wrong image suffix",
			req:     Request{Command: "ls", Image: "image.img"},
			wantErr: true,
		},
		{
			name:    "command with too-long image",
			req:     Request{Command: "ls", Image: strings.Repeat("a", 129) + ".ext4"},
			wantErr: true,
		},
		{
			name:    "source with model",
			req:     Request{Source: "package main", Model: "gemini-pro"},
			wantErr: true,
		},
		{
			name:    "source with credentials",
			req:     Request{Source: "package main", Credentials: []string{CredentialAgy}},
			wantErr: true,
		},
		{
			name:    "invalid model characters",
			req:     Request{Command: "echo hi", Model: "gemini; rm -rf /"},
			wantErr: true,
		},
		{
			name:    "unknown credential",
			req:     Request{Command: "echo hi", Credentials: []string{"aws"}},
			wantErr: true,
		},
		{
			name:    "duplicate credential",
			req:     Request{Command: "echo hi", Credentials: []string{CredentialAgy, CredentialAgy}},
			wantErr: true,
		},
		{
			name:    "fixture with custom source",
			req:     Request{Source: "package main", Fixture: true},
			wantErr: true,
		},
		{
			name:    "fixture with command",
			req:     Request{Command: "sleep 10", Fixture: true},
			wantErr: true,
		},
		{
			name:    "bundle with path traversal",
			req:     Request{Command: "ls", Bundle: "../evil.tar.gz"},
			wantErr: true,
		},
		{
			name:    "bundle with wrong extension",
			req:     Request{Command: "ls", Bundle: "repo.zip"},
			wantErr: true,
		},
		{
			name:    "resume_from invalid id",
			req:     Request{Command: "ls", ResumeFrom: "not-a-uuid"},
			wantErr: true,
		},
		{
			name:    "resume_from combined with bundle",
			req:     Request{Command: "ls", Bundle: "repo.tar.gz", ResumeFrom: validUUID},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.req.Validate()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Validate() error = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestReadWriteProgress(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "progress-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(ProgressOffset + 512); err != nil {
		t.Fatal(err)
	}

	want := Progress{
		Sequence:  42,
		Stdout:    1024,
		Stderr:    2048,
		Truncated: true,
	}
	if err := WriteProgress(f, want); err != nil {
		t.Fatalf("WriteProgress: %v", err)
	}
	got, err := ReadProgress(f)
	if err != nil {
		t.Fatalf("ReadProgress: %v", err)
	}
	if got != want {
		t.Fatalf("ReadProgress = %+v, want %+v", got, want)
	}

	// Out-of-bounds counter must be rejected.
	invalid := Progress{Sequence: 43, Stdout: MaxLogBytes + 1}
	if err := WriteProgress(f, invalid); err != nil {
		t.Fatalf("WriteProgress invalid: %v", err)
	}
	if _, err := ReadProgress(f); err == nil {
		t.Fatal("ReadProgress accepted counter exceeding MaxLogBytes")
	}
}

func TestReadWriteFrame(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "frame-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(4096); err != nil {
		t.Fatal(err)
	}

	if _, err := ReadFrame(f, 1024); !errors.Is(err, ErrNoFrame) {
		t.Fatalf("empty disk ReadFrame error = %v, want ErrNoFrame", err)
	}

	payload := []byte(`{"stage":"run","exit_status":0}`)
	if err := WriteFrame(f, payload); err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	got, err := ReadFrame(f, 1024)
	if err != nil {
		t.Fatalf("ReadFrame: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("ReadFrame = %q, want %q", got, payload)
	}

	if _, err := ReadFrame(f, len(payload)-1); err == nil {
		t.Fatal("ReadFrame accepted frame exceeding limit")
	}

	// Corrupt header with oversized length.
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], 99999)
	if _, err := f.WriteAt(hdr[:], 0); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFrame(f, 1024); err == nil {
		t.Fatal("ReadFrame accepted oversized header")
	}
}

func TestRedaction(t *testing.T) {
	values := RedactValues(map[string]string{
		"SHORT":  "abc",
		"TOKEN":  "secret-token",
		"LONGER": "secret-token-extended",
		"DUP":    "secret-token",
	})
	if len(values) != 2 || values[0] != "secret-token-extended" || values[1] != "secret-token" {
		t.Fatalf("RedactValues = %#v, want longest-first deduplicated secrets", values)
	}

	in := "using secret-token-extended and secret-token and abc"
	want := "using [REDACTED] and [REDACTED] and abc"
	withShort := append([]string{"ab"}, values...)
	if got := RedactString(in, withShort); got != want {
		t.Fatalf("RedactString = %q, want %q", got, want)
	}
	if got := string(RedactBytes([]byte(in), withShort)); got != want {
		t.Fatalf("RedactBytes = %q, want %q", got, want)
	}
	if got := RedactBytes(nil, values); got != nil {
		t.Fatalf("RedactBytes(nil) = %v, want nil", got)
	}
	if got := RedactValues(nil); got != nil {
		t.Fatalf("RedactValues(nil) = %v, want nil", got)
	}

	oauthJSON := `{"auth_method":"oauth","token":{"access_token":"ya29.inner-access","refresh_token":"1//inner-refresh"}}`
	jsonVals := RedactValues(map[string]string{"AGY_OAUTH_TOKEN": oauthJSON})
	redacted := RedactString("a=ya29.inner-access r=1//inner-refresh", jsonVals)
	if redacted != "a=[REDACTED] r=[REDACTED]" {
		t.Fatalf("nested JSON redaction = %q, want %q", redacted, "a=[REDACTED] r=[REDACTED]")
	}
	mobbinJSON := `{"client_id":"cid","token":{"access_token":"mob-inner-access","refresh_token":"mob-inner-refresh"}}`
	mobbinVals := RedactValues(map[string]string{"MOBBIN_OAUTH_TOKEN": mobbinJSON})
	if got := RedactString("acc=mob-inner-access ref=mob-inner-refresh", mobbinVals); got != "acc=[REDACTED] ref=[REDACTED]" {
		t.Fatalf("mobbin JSON redaction = %q", got)
	}
	// Malformed JSON is ignored safely while still redacting the raw string.
	badJSONVals := RedactValues(map[string]string{"AGY_OAUTH_TOKEN": "{not-json"})
	if len(badJSONVals) != 1 || badJSONVals[0] != "{not-json" {
		t.Fatalf("badJSONVals = %#v, want [\"{not-json\"]", badJSONVals)
	}
}

func TestValidCredentialAndOpenCodeMeliousConfig(t *testing.T) {
	for _, cred := range []string{CredentialAgy, CredentialForgejo, CredentialGitHub, CredentialMelious, CredentialMobbin} {
		if !ValidCredential(cred) {
			t.Errorf("ValidCredential(%q) = false, want true", cred)
		}
	}
	if ValidCredential("openai") {
		t.Error("ValidCredential(\"openai\") = true, want false")
	}

	raw, err := OpenCodeMeliousConfigJSON()
	if err != nil {
		t.Fatalf("OpenCodeMeliousConfigJSON: %v", err)
	}

	var parsed struct {
		Update      bool   `json:"update"`
		Share       string `json:"share"`
		Automations bool   `json:"automations"`
		WebSearch   struct {
			Provider string `json:"provider"`
		} `json:"websearch"`
		Providers map[string]struct {
			Package  string   `json:"package"`
			Name     string   `json:"name"`
			Env      []string `json:"env"`
			Settings struct {
				BaseURL string `json:"baseURL"`
				APIKey  string `json:"apiKey"`
			} `json:"settings"`
			Models map[string]struct {
				Name         string `json:"name"`
				Capabilities struct {
					Tools  bool     `json:"tools"`
					Input  []string `json:"input"`
					Output []string `json:"output"`
				} `json:"capabilities"`
			} `json:"models"`
		} `json:"providers"`
		Agents map[string]struct {
			Mode        string `json:"mode"`
			Description string `json:"description"`
			Permissions []struct {
				Action   string `json:"action"`
				Resource string `json:"resource"`
				Effect   string `json:"effect"`
			} `json:"permissions"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal OpenCodeMeliousConfigJSON: %v", err)
	}
	if parsed.Update || parsed.Automations || parsed.Share != "disabled" {
		t.Fatalf("unexpected top-level flags: update=%v automations=%v share=%q", parsed.Update, parsed.Automations, parsed.Share)
	}
	if parsed.WebSearch.Provider != "exa" {
		t.Fatalf("websearch.provider = %q, want %q", parsed.WebSearch.Provider, "exa")
	}
	mel, ok := parsed.Providers["melious"]
	if !ok {
		t.Fatal("missing providers.melious")
	}
	if mel.Package != "@ai-sdk/openai-compatible" || mel.Name != "Melious" ||
		!slices.Equal(mel.Env, []string{"MELIOUS_API_KEY"}) ||
		mel.Settings.BaseURL != "https://api.melious.ai/v1" ||
		mel.Settings.APIKey != "{env:MELIOUS_API_KEY}" {
		t.Fatalf("unexpected melious provider config: %+v", mel)
	}
	wantModels := map[string]struct {
		name  string
		input []string
	}{
		"glm-5.3":        {name: "GLM 5.3", input: []string{"text"}},
		"glm-5.3-flash":  {name: "GLM 5.3 Flash", input: []string{"text", "image"}},
		"kimi-k2.7-code": {name: "Kimi K2.7 Code", input: []string{"text", "image"}},
		"kimi-k2.6":      {name: "Kimi K2.6", input: []string{"text", "image"}},
	}
	if len(mel.Models) != len(wantModels) {
		t.Fatalf("melious models len = %d, want %d", len(mel.Models), len(wantModels))
	}
	for id, want := range wantModels {
		got, exists := mel.Models[id]
		if !exists {
			t.Errorf("missing model %q", id)
			continue
		}
		if got.Name != want.name || !got.Capabilities.Tools ||
			!slices.Equal(got.Capabilities.Input, want.input) ||
			!slices.Equal(got.Capabilities.Output, []string{"text"}) {
			t.Errorf("model %q = %+v, want name=%q input=%v", id, got, want.name, want.input)
		}
	}

	rev, ok := parsed.Agents["reviewer"]
	if !ok {
		t.Fatal("missing agents.reviewer")
	}
	if rev.Mode != "primary" || rev.Description != "Read-only Hatchery reviewer" {
		t.Fatalf("unexpected reviewer agent metadata: %+v", rev)
	}
	if len(rev.Permissions) != 20 {
		t.Fatalf("reviewer permissions len = %d, want 20", len(rev.Permissions))
	}
	if rev.Permissions[0].Action != "*" || rev.Permissions[0].Resource != "*" || rev.Permissions[0].Effect != "allow" {
		t.Fatalf("first reviewer permission = %+v, want allow * on *", rev.Permissions[0])
	}
	for _, p := range rev.Permissions[1:] {
		if p.Effect != "deny" {
			t.Errorf("expected deny rule after initial allow, got %+v", p)
		}
	}
}

func TestValidGitFallbackRef(t *testing.T) {
	cases := []struct {
		ref  string
		want bool
	}{
		{"main", true},
		{"feat/sac-451-cloud-macos-failover", true},
		{"hatchery/sac-123-proposal", true},
		{"release/v1.2.3_rc1", true},
		{"", false},
		{"-leading-dash", false},
		{"--upload-pack=sh", false},
		{"/leading-slash", false},
		{"trailing-slash/", false},
		{"double//slash", false},
		{"branch with space", false},
		{"branch\twith\ttab", false},
		{"branch\nnewline", false},
		{"branch\x00nul", false},
		{"branch\x7fdel", false},
		{"a..b", false},
		{"main@{1}", false},
		{"heads/main.lock", false},
		{`feat\backslash`, false},
		{"feat~1", false},
		{"feat^2", false},
		{"feat:colon", false},
		{"feat?glob", false},
		{"feat*star", false},
		{"feat[0]", false},
		{".", false},
	}
	for _, tc := range cases {
		if got := ValidGitFallbackRef(tc.ref); got != tc.want {
			t.Errorf("ValidGitFallbackRef(%q) = %v, want %v", tc.ref, got, tc.want)
		}
	}
}

func TestValidGitRemoteURL(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"https://homedesktop.tailde98db.ts.net/sachin/polestr.git", true},
		{"http://100.117.123.66:3000/sachin/hatchery-ios-test.git", true},
		{"https://github.com/sachinkundu/hatchery.git", true},
		{"", false},
		{"ssh://git@github.com/sachinkundu/hatchery.git", false},
		{"file:///tmp/repo.git", false},
		{"git@github.com:sachinkundu/hatchery.git", false},
		{"https://user:pass@github.com/sachinkundu/hatchery.git", false},
		{"https://token@github.com/sachinkundu/hatchery.git", false},
		{"https://", false},
		{"https:///only-path", false},
		{"https://example.com/repo.git ", false},
		{" https://example.com/repo.git", false},
		{"https://example.com/repo with space.git", false},
		{"https://example.com/repo\n.git", false},
	}
	for _, tc := range cases {
		if got := ValidGitRemoteURL(tc.raw); got != tc.want {
			t.Errorf("ValidGitRemoteURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestStepInputAndResultCloudFieldsJSON(t *testing.T) {
	in := StepInput{
		Command:       "echo ok",
		ResumeFrom:    "550e8400-e29b-41d4-a716-446655440000",
		GitRemote:     "https://homedesktop.tailde98db.ts.net/sachin/polestr.git",
		GitBranch:     "hatchery/sac-451",
		GitBaseBranch: "main",
		GitCredential: CredentialForgejo,
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal StepInput: %v", err)
	}
	var gotIn StepInput
	if err := json.Unmarshal(raw, &gotIn); err != nil {
		t.Fatalf("unmarshal StepInput: %v", err)
	}
	if gotIn.GitRemote != in.GitRemote || gotIn.GitBranch != in.GitBranch ||
		gotIn.GitBaseBranch != in.GitBaseBranch || gotIn.GitCredential != in.GitCredential {
		t.Fatalf("round-trip StepInput = %+v, want %+v", gotIn, in)
	}

	res := Result{
		ID:         "550e8400-e29b-41d4-a716-446655440000",
		State:      "completed",
		WorkerID:   "cloud-nomac-abc123",
		WorkerTier: "cloud",
	}
	rawRes, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal Result: %v", err)
	}
	var gotRes Result
	if err := json.Unmarshal(rawRes, &gotRes); err != nil {
		t.Fatalf("unmarshal Result: %v", err)
	}
	if gotRes.WorkerID != res.WorkerID || gotRes.WorkerTier != res.WorkerTier {
		t.Fatalf("round-trip Result = %+v, want %+v", gotRes, res)
	}
}

func TestTenantEnvHelpers(t *testing.T) {
	validCases := []struct {
		env           string
		wantValid     bool
		wantEffective string
	}{
		{"", true, TenantEnvProd},
		{TenantEnvProd, true, TenantEnvProd},
		{TenantEnvStaging, true, TenantEnvStaging},
		{"PROD", false, TenantEnvProd},
		{"STAGING", false, TenantEnvProd},
		{"dev", false, TenantEnvProd},
		{" prod ", false, TenantEnvProd},
	}
	for _, tc := range validCases {
		if got := ValidTenantEnv(tc.env); got != tc.wantValid {
			t.Errorf("ValidTenantEnv(%q) = %v, want %v", tc.env, got, tc.wantValid)
		}
		if got := EffectiveTenantEnv(tc.env); got != tc.wantEffective {
			t.Errorf("EffectiveTenantEnv(%q) = %q, want %q", tc.env, got, tc.wantEffective)
		}
	}
}

func TestGuestNetConfigAndGuestInputValidate(t *testing.T) {
	cases := []struct {
		name    string
		cfg     GuestNetConfig
		wantErr bool
	}{
		{
			name: "slot 0 /30",
			cfg:  GuestNetConfig{CIDR: "10.200.0.2/30", Gateway: "10.200.0.1"},
		},
		{
			name: "slot 1 /30",
			cfg:  GuestNetConfig{CIDR: "10.200.0.6/30", Gateway: "10.200.0.5"},
		},
		{
			name: "slot 2 /30",
			cfg:  GuestNetConfig{CIDR: "10.200.0.10/30", Gateway: "10.200.0.9"},
		},
		{
			name: "wider /24 subnet",
			cfg:  GuestNetConfig{CIDR: "192.168.10.2/24", Gateway: "192.168.10.1"},
		},
		{
			name:    "empty cidr",
			cfg:     GuestNetConfig{CIDR: "", Gateway: "10.200.0.1"},
			wantErr: true,
		},
		{
			name:    "invalid cidr format",
			cfg:     GuestNetConfig{CIDR: "10.200.0.2", Gateway: "10.200.0.1"},
			wantErr: true,
		},
		{
			name:    "ipv6 cidr rejected",
			cfg:     GuestNetConfig{CIDR: "2001:db8::2/64", Gateway: "2001:db8::1"},
			wantErr: true,
		},
		{
			name:    "/31 cidr rejected",
			cfg:     GuestNetConfig{CIDR: "10.200.0.2/31", Gateway: "10.200.0.3"},
			wantErr: true,
		},
		{
			name:    "/32 cidr rejected",
			cfg:     GuestNetConfig{CIDR: "10.200.0.2/32", Gateway: "10.200.0.1"},
			wantErr: true,
		},
		{
			name:    "too-wide /4 cidr rejected",
			cfg:     GuestNetConfig{CIDR: "10.0.0.2/4", Gateway: "10.0.0.1"},
			wantErr: true,
		},
		{
			name:    "invalid gateway ip",
			cfg:     GuestNetConfig{CIDR: "10.200.0.2/30", Gateway: "not-an-ip"},
			wantErr: true,
		},
		{
			name:    "ipv6 gateway rejected",
			cfg:     GuestNetConfig{CIDR: "10.200.0.2/30", Gateway: "::1"},
			wantErr: true,
		},
		{
			name:    "gateway outside subnet",
			cfg:     GuestNetConfig{CIDR: "10.200.0.6/30", Gateway: "10.200.0.1"},
			wantErr: true,
		},
		{
			name:    "gateway equals guest ip",
			cfg:     GuestNetConfig{CIDR: "10.200.0.6/30", Gateway: "10.200.0.6"},
			wantErr: true,
		},
		{
			name:    "guest ip is network address",
			cfg:     GuestNetConfig{CIDR: "10.200.0.4/30", Gateway: "10.200.0.5"},
			wantErr: true,
		},
		{
			name:    "guest ip is broadcast address",
			cfg:     GuestNetConfig{CIDR: "10.200.0.7/30", Gateway: "10.200.0.5"},
			wantErr: true,
		},
		{
			name:    "gateway is network address",
			cfg:     GuestNetConfig{CIDR: "10.200.0.6/30", Gateway: "10.200.0.4"},
			wantErr: true,
		},
		{
			name:    "gateway is broadcast address",
			cfg:     GuestNetConfig{CIDR: "10.200.0.6/30", Gateway: "10.200.0.7"},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if (err != nil) != tc.wantErr {
				t.Fatalf("GuestNetConfig.Validate() err = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}

	// GuestInput validation with nil and non-nil GuestNet + JSON round-trip.
	validInput := GuestInput{
		Request: Request{Command: "echo ok", TenantEnv: TenantEnvStaging},
		GuestNet: &GuestNetConfig{
			CIDR:    "10.200.0.6/30",
			Gateway: "10.200.0.5",
		},
	}
	if err := validInput.Validate(); err != nil {
		t.Fatalf("valid GuestInput.Validate(): %v", err)
	}
	encoded, err := json.Marshal(validInput)
	if err != nil {
		t.Fatalf("marshal GuestInput: %v", err)
	}
	var decoded GuestInput
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal GuestInput: %v", err)
	}
	if decoded.TenantEnv != TenantEnvStaging || decoded.GuestNet == nil ||
		decoded.GuestNet.CIDR != "10.200.0.6/30" || decoded.GuestNet.Gateway != "10.200.0.5" {
		t.Fatalf("round-trip GuestInput = %+v (guest_net=%+v)", decoded, decoded.GuestNet)
	}

	nilNetInput := GuestInput{Request: Request{Command: "echo ok"}}
	if err := nilNetInput.Validate(); err != nil {
		t.Fatalf("nil GuestNet GuestInput.Validate(): %v", err)
	}

	badReqInput := GuestInput{Request: Request{Command: "echo ok", TenantEnv: "invalid"}}
	if err := badReqInput.Validate(); err == nil {
		t.Fatal("expected invalid Request.TenantEnv to fail GuestInput.Validate()")
	}

	badNetInput := GuestInput{
		Request:  Request{Command: "echo ok"},
		GuestNet: &GuestNetConfig{CIDR: "10.200.0.6/30", Gateway: "10.200.0.1"},
	}
	if err := badNetInput.Validate(); err == nil {
		t.Fatal("expected invalid GuestNet to fail GuestInput.Validate()")
	}
}

func TestOpenCodeMeliousConfigJSONWithOptions_CodeGraph(t *testing.T) {
	offRaw, err := OpenCodeMeliousConfigJSONWithOptions(OpenCodeConfigOptions{EnableCodeGraph: false})
	if err != nil {
		t.Fatalf("off config: %v", err)
	}
	if strings.Contains(string(offRaw), `"mcp"`) {
		t.Fatalf("expected no mcp block when EnableCodeGraph=false: %s", offRaw)
	}

	onRaw, err := OpenCodeMeliousConfigJSONWithOptions(OpenCodeConfigOptions{
		EnableCodeGraph:  true,
		CodeGraphCommand: "/usr/bin/codegraph",
	})
	if err != nil {
		t.Fatalf("on config: %v", err)
	}
	var doc struct {
		MCP struct {
			Servers map[string]struct {
				Type     string   `json:"type"`
				Command  []string `json:"command"`
				Disabled bool     `json:"disabled"`
				CodeMode bool     `json:"codemode"`
			} `json:"servers"`
		} `json:"mcp"`
	}
	if err := json.Unmarshal(onRaw, &doc); err != nil {
		t.Fatalf("unmarshal on config: %v", err)
	}
	cg, ok := doc.MCP.Servers["codegraph"]
	if !ok {
		t.Fatalf("missing mcp.servers.codegraph: %s", onRaw)
	}
	if cg.Type != "local" || cg.Disabled || cg.CodeMode {
		t.Fatalf("unexpected codegraph server config: %+v", cg)
	}
	wantCmd := []string{"/usr/bin/codegraph", "serve", "--mcp", "--no-telemetry"}
	if !slices.Equal(cg.Command, wantCmd) {
		t.Fatalf("command = %v, want %v", cg.Command, wantCmd)
	}
}
