package microvm

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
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
			name: "command with custom rootfs image",
			req:  Request{Command: "go test ./...", Image: "proj-go-1.26.ext4"},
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
	// Malformed JSON is ignored safely while still redacting the raw string.
	badJSONVals := RedactValues(map[string]string{"AGY_OAUTH_TOKEN": "{not-json"})
	if len(badJSONVals) != 1 || badJSONVals[0] != "{not-json" {
		t.Fatalf("badJSONVals = %#v, want [\"{not-json\"]", badJSONVals)
	}
}
