//go:build darwin

package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hatchery/internal/microvm"
)

func TestDecodeKeychainToken(t *testing.T) {
	const jwt = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ.sig"
	cases := []struct {
		name string
		raw  string
	}{
		{"plain", jwt + "\n"},
		{"hex", hex.EncodeToString([]byte(jwt)) + "\n"},
		{"base64-prefix", "go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(jwt))},
		{"hex-of-base64-prefix", hex.EncodeToString([]byte("go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(jwt))))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeKeychainToken(tc.raw)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != jwt {
				t.Fatalf("got %q, want %q", got, jwt)
			}
		})
	}
}

func TestApplyRunError(t *testing.T) {
	var okRes microvm.Result
	applyRunError(context.Background(), nil, &okRes)
	if okRes.ExitStatus == nil || *okRes.ExitStatus != 0 {
		t.Fatalf("ExitStatus = %v, want 0", okRes.ExitStatus)
	}

	timeoutCtx, cancelTimeout := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelTimeout()
	var timeoutRes microvm.Result
	applyRunError(timeoutCtx, errors.New("killed"), &timeoutRes)
	if !timeoutRes.TimedOut || timeoutRes.State != "failed" {
		t.Fatalf("timeoutRes = %+v, want TimedOut=true State=failed", timeoutRes)
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	var cancelRes microvm.Result
	applyRunError(cancelCtx, errors.New("killed"), &cancelRes)
	if cancelRes.State != "cancelled" {
		t.Fatalf("cancelRes.State = %q, want cancelled", cancelRes.State)
	}
}

func TestPrepareWorkspaceAndResumeFrom(t *testing.T) {
	base := t.TempDir()
	job1 := "11111111-2222-3333-4444-555555555555"
	job2 := "11111111-2222-3333-4444-555555555555-implement-1"

	ws1, err := prepareWorkspace(base, job1, "", "")
	if err != nil {
		t.Fatalf("prepareWorkspace(job1) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws1, "hello.txt"), []byte("v1"), 0600); err != nil {
		t.Fatal(err)
	}

	ws2, err := prepareWorkspace(base, job2, job1, "")
	if err != nil {
		t.Fatalf("prepareWorkspace(job2 resume) error = %v", err)
	}
	got, err := os.ReadFile(filepath.Join(ws2, "hello.txt"))
	if err != nil {
		t.Fatalf("read cloned file: %v", err)
	}
	if string(got) != "v1" {
		t.Fatalf("cloned content = %q, want v1", got)
	}
	if err := os.WriteFile(filepath.Join(ws2, "hello.txt"), []byte("v2"), 0600); err != nil {
		t.Fatal(err)
	}
	orig, err := os.ReadFile(filepath.Join(ws1, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(orig) != "v1" {
		t.Fatalf("modifying cloned workspace mutated original: %q", orig)
	}
}

func TestSanitizeCacheKeyAndPrepareCacheDir(t *testing.T) {
	t.Setenv("HATCHERY_IOS_DATA_DIR", t.TempDir())

	if got := sanitizeCacheKey("sachin/my-ios-app"); got != "sachin-my-ios-app" {
		t.Fatalf("sanitizeCacheKey = %q, want sachin-my-ios-app", got)
	}
	if got := sanitizeCacheKey("  ///  "); got != "default" {
		t.Fatalf("sanitizeCacheKey empty = %q, want default", got)
	}
	dir, err := prepareCacheDir("sachin/my-ios-app")
	if err != nil {
		t.Fatalf("prepareCacheDir error = %v", err)
	}
	if !strings.HasSuffix(dir, filepath.Join("caches", "sachin-my-ios-app")) {
		t.Fatalf("unexpected cache dir: %s", dir)
	}
}

func TestReadJobLog(t *testing.T) {
	base := t.TempDir()
	jobID := "11111111-2222-3333-4444-555555555555"
	jobDir := filepath.Join(base, jobID)
	if err := os.MkdirAll(jobDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobDir, "stdout.log"), []byte("full-output"), 0600); err != nil {
		t.Fatal(err)
	}

	res, err := readJobLog(base, microvm.LogReadInput{JobID: jobID, Name: "stdout.log"})
	if err != nil {
		t.Fatalf("readJobLog error = %v", err)
	}
	if res.Content != "full-output" || !res.EOF || res.NextOffset != int64(len("full-output")) {
		t.Fatalf("readJobLog = %+v, want Content=full-output EOF=true NextOffset=%d", res, len("full-output"))
	}

	// Verify multi-chunk streaming and limit clamping above DefaultLogReadChunkBytes.
	large := strings.Repeat("a", microvm.DefaultLogReadChunkBytes) + strings.Repeat("b", 1234)
	if err := os.WriteFile(filepath.Join(jobDir, "stderr.log"), []byte(large), 0600); err != nil {
		t.Fatal(err)
	}
	chunk1, err := readJobLog(base, microvm.LogReadInput{
		JobID: jobID,
		Name:  "stderr.log",
		Limit: microvm.DefaultLogReadChunkBytes * 2,
	})
	if err != nil {
		t.Fatalf("readJobLog chunk1 error = %v", err)
	}
	if len(chunk1.Content) != microvm.DefaultLogReadChunkBytes || chunk1.EOF || chunk1.NextOffset != microvm.DefaultLogReadChunkBytes {
		t.Fatalf("chunk1 = (len=%d, eof=%v, next=%d)", len(chunk1.Content), chunk1.EOF, chunk1.NextOffset)
	}
	chunk2, err := readJobLog(base, microvm.LogReadInput{
		JobID:  jobID,
		Name:   "stderr.log",
		Offset: chunk1.NextOffset,
		Limit:  microvm.DefaultLogReadChunkBytes,
	})
	if err != nil {
		t.Fatalf("readJobLog chunk2 error = %v", err)
	}
	if !chunk2.EOF || chunk1.Content+chunk2.Content != large {
		t.Fatalf("chunk2 = (len=%d, eof=%v, next=%d), reassembled match=%v", len(chunk2.Content), chunk2.EOF, chunk2.NextOffset, chunk1.Content+chunk2.Content == large)
	}

	if _, err := readJobLog(base, microvm.LogReadInput{JobID: jobID, Name: "stdout.log", Offset: -1}); err == nil {
		t.Fatal("expected error for negative offset")
	}
	if _, err := readJobLog(base, microvm.LogReadInput{JobID: "../escape", Name: "stdout.log"}); err == nil {
		t.Fatal("expected error for invalid job_id")
	}
	if _, err := readJobLog(base, microvm.LogReadInput{JobID: jobID, Name: "other.log"}); err == nil {
		t.Fatal("expected error for unsupported log stream")
	}
}

func TestPrepareJobEnvAndCredentials(t *testing.T) {
	origReader := readKeychainSecret
	t.Cleanup(func() { readKeychainSecret = origReader })
	t.Setenv("HATCHERY_FORGEJO_TOKEN", "")
	readKeychainSecret = func(service, account string) (string, error) {
		if service == forgejoBotKeychainService && account == forgejoBotKeychainAccount {
			return "secret-forgejo-pat-1234", nil
		}
		return "", errors.New("not found")
	}

	cacheDir := t.TempDir()
	runtimeDir := t.TempDir()
	env, redact, err := prepareJobEnv(microvm.StepInput{
		Command:     "echo hi",
		Model:       "gemini-4-neon-medium",
		Credentials: []string{microvm.CredentialAgy, microvm.CredentialForgejo},
	}, cacheDir, runtimeDir)
	if err != nil {
		t.Fatalf("prepareJobEnv error = %v", err)
	}
	if !slices.Contains(redact, "secret-forgejo-pat-1234") {
		t.Fatalf("redact = %v, missing forgejo token", redact)
	}
	hasModel := false
	hasAskPass := false
	hasCache := false
	for _, kv := range env {
		if kv == "HATCHERY_MODEL=gemini-4-neon-medium" {
			hasModel = true
		}
		if kv == "HATCHERY_CACHE_DIR="+cacheDir {
			hasCache = true
		}
		if val, ok := strings.CutPrefix(kv, "GIT_ASKPASS="); ok {
			hasAskPass = true
			if _, statErr := os.Stat(val); statErr != nil {
				t.Fatalf("GIT_ASKPASS script missing at %s: %v", val, statErr)
			}
		}
	}
	if !hasModel || !hasAskPass || !hasCache {
		t.Fatalf("missing expected env vars: model=%v askpass=%v cache=%v", hasModel, hasAskPass, hasCache)
	}
}

func TestValidateStepInput(t *testing.T) {
	if err := validateStepInput(microvm.StepInput{}); err == nil {
		t.Fatal("expected error for empty command")
	}
	if err := validateStepInput(microvm.StepInput{Command: "ok", Credentials: []string{"unknown"}}); err == nil {
		t.Fatal("expected error for unknown credential")
	}
	if err := validateStepInput(microvm.StepInput{Command: "ok", Credentials: []string{"agy", "agy"}}); err == nil {
		t.Fatal("expected error for duplicate credential")
	}
	if err := validateStepInput(microvm.StepInput{Command: "ok", Credentials: []string{"agy", "forgejo"}}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
