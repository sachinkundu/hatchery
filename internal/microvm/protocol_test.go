package microvm

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"testing"
)

func TestValidJobID(t *testing.T) {
	cases := []struct {
		id   string
		want bool
	}{
		{"550e8400-e29b-41d4-a716-446655440000", true},
		{"00000000-0000-0000-0000-000000000000", true},
		{"550E8400-E29B-41D4-A716-446655440000", false},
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
