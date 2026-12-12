package feedback

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDedupeMarkerSanitizesHTMLComments(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		source       string
		submissionID string
		want         string
	}{
		{
			name:         "standard uuid",
			source:       "  TestFlight ",
			submissionID: " 550e8400-e29b-41d4-a716-446655440000 ",
			want:         "<!-- hatchery:feedback:testflight:550e8400-e29b-41d4-a716-446655440000 -->",
		},
		{
			name:         "html comment injection attempt",
			source:       "WebHook--Test",
			submissionID: "abc--> <script>alert(1)</script> ---def\nnewline",
			want:         "<!-- hatchery:feedback:webhook_test:abc____script_alert(1)_/script___-def_newline -->",
		},
		{
			name:         "empty values",
			source:       "",
			submissionID: "",
			want:         "<!-- hatchery:feedback:: -->",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := DedupeMarker(tc.source, tc.submissionID)
			if got != tc.want {
				t.Fatalf("DedupeMarker(%q, %q) = %q, want %q", tc.source, tc.submissionID, got, tc.want)
			}
			inner := strings.TrimSuffix(strings.TrimPrefix(got, "<!-- "), " -->")
			if strings.Contains(inner, "--") || strings.ContainsAny(inner, "<>\r\n\t") {
				t.Fatalf("unsanitized HTML comment content in %q", got)
			}
		})
	}
}

func TestSeenLedgerRoundTripAndAtomicPermissions(t *testing.T) {
	t.Parallel()

	// Empty trajectoryDir must be a safe no-op for both CheckSeen and RecordSeen.
	if entry, seen, err := CheckSeen("", "polestr", SourceTestFlight, "sub-1"); err != nil || seen || entry != nil {
		t.Fatalf("CheckSeen empty dir = (%v, %v, %v), want (nil, false, nil)", entry, seen, err)
	}
	if err := RecordSeen("   ", SeenEntry{}); err != nil {
		t.Fatalf("RecordSeen empty dir unexpected error: %v", err)
	}

	dir := t.TempDir()

	// Missing entry returns (nil, false, nil).
	if entry, seen, err := CheckSeen(dir, "Polestr", "TestFlight", "sub-123"); err != nil || seen || entry != nil {
		t.Fatalf("CheckSeen missing = (%v, %v, %v), want (nil, false, nil)", entry, seen, err)
	}

	// Missing required key fields returns validation error.
	if _, _, err := CheckSeen(dir, "", SourceTestFlight, "sub-123"); err == nil {
		t.Fatal("expected error for empty project in CheckSeen")
	}
	if err := RecordSeen(dir, SeenEntry{Project: "polestr", Source: SourceTestFlight}); err == nil {
		t.Fatal("expected error for empty submission_id in RecordSeen")
	}

	want := SeenEntry{
		Project:      " Polestr ",
		Source:       " TestFlight ",
		SubmissionID: " sub-123 ",
		Disposition:  "new_bug",
		IssueID:      "SAC-999",
		IssueURL:     "https://linear.app/voxdez/issue/SAC-999",
	}
	if err := RecordSeen(dir, want); err != nil {
		t.Fatalf("RecordSeen failed: %v", err)
	}

	// Verify exact SHA-256 filename contract: sha256(lower(project)+":"+lower(source)+":"+trimmed(submissionID)).json
	sum := sha256.Sum256([]byte("polestr:testflight:sub-123"))
	expectedFile := filepath.Join(dir, "feedback-seen", hex.EncodeToString(sum[:])+".json")
	info, err := os.Stat(expectedFile)
	if err != nil {
		t.Fatalf("expected ledger file %q: %v", expectedFile, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("ledger file permissions = %04o, want 0600", perm)
	}

	// Case-insensitive lookup on project and source must hit the recorded entry.
	got, seen, err := CheckSeen(dir, "polestr", "testflight", "sub-123")
	if err != nil {
		t.Fatalf("CheckSeen failed: %v", err)
	}
	if !seen || got == nil {
		t.Fatal("expected seen = true")
	}
	if got.Project != "Polestr" || got.IssueID != "SAC-999" || got.Disposition != "new_bug" {
		t.Fatalf("unexpected SeenEntry: %+v", *got)
	}
	if got.ProcessedAt == "" {
		t.Fatal("expected ProcessedAt to be populated automatically")
	}

	// Corrupt ledger file surfaces a decode error.
	if err := os.WriteFile(expectedFile, []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("overwrite corrupt file: %v", err)
	}
	if _, _, err := CheckSeen(dir, "polestr", "testflight", "sub-123"); err == nil {
		t.Fatal("expected error on corrupt seen-ledger JSON")
	}
}
