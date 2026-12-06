//go:build linux

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"hatchery/internal/microvm"
)

func TestLoadCredentials(t *testing.T) {
	t.Run("no credentials requested", func(t *testing.T) {
		srv := &jobServer{}
		secrets, err := srv.loadCredentials(nil)
		if err != nil || len(secrets) != 0 {
			t.Fatalf("loadCredentials(nil) = (%v, %v), want (empty, nil)", secrets, err)
		}
	})

	t.Run("missing CREDENTIALS_DIRECTORY", func(t *testing.T) {
		t.Setenv("CREDENTIALS_DIRECTORY", "")
		srv := &jobServer{}
		if _, err := srv.loadCredentials([]string{microvm.CredentialAgy}); !errors.Is(err, errCredential) {
			t.Fatalf("err = %v, want errCredential", err)
		}
	})

	t.Run("loads agy and forgejo credentials", func(t *testing.T) {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, credFileAgyOAuthToken), []byte("oauth-secret-123\n"), 0600)
		_ = os.WriteFile(filepath.Join(dir, credFileGeminiAPIKey), []byte("gem-key-456\n"), 0600)
		_ = os.WriteFile(filepath.Join(dir, credFileForgejoToken), []byte("forgejo-pat-789\n"), 0600)
		_ = os.WriteFile(filepath.Join(dir, credFileForgejoUser), []byte("hatchery-bot\n"), 0600)

		srv := &jobServer{credentialsDir: dir}
		secrets, err := srv.loadCredentials([]string{microvm.CredentialAgy, microvm.CredentialForgejo})
		if err != nil {
			t.Fatalf("loadCredentials: %v", err)
		}
		if secrets["AGY_OAUTH_TOKEN"] != "oauth-secret-123" ||
			secrets["GEMINI_API_KEY"] != "gem-key-456" ||
			secrets["FORGEJO_TOKEN"] != "forgejo-pat-789" ||
			secrets["FORGEJO_USER"] != "hatchery-bot" {
			t.Fatalf("unexpected secrets map: %+v", secrets)
		}

		// Redaction list must exclude FORGEJO_USER.
		redact := secretValuesForRedaction(secrets)
		if len(redact) != 3 {
			t.Fatalf("secretValuesForRedaction len = %d (%v), want 3", len(redact), redact)
		}
		for _, v := range redact {
			if v == "hatchery-bot" {
				t.Fatal("FORGEJO_USER must not be included in redaction values")
			}
		}
	})

	t.Run("forgejo defaults user when forgejo-user missing or blank", func(t *testing.T) {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, credFileForgejoToken), []byte("forgejo-pat-only"), 0600)
		_ = os.WriteFile(filepath.Join(dir, credFileForgejoUser), []byte("   \n"), 0600)

		t.Setenv("CREDENTIALS_DIRECTORY", dir)
		srv := &jobServer{}
		secrets, err := srv.loadCredentials([]string{microvm.CredentialForgejo})
		if err != nil {
			t.Fatalf("loadCredentials: %v", err)
		}
		if secrets["FORGEJO_USER"] != defaultForgejoUser {
			t.Fatalf("FORGEJO_USER = %q, want %q", secrets["FORGEJO_USER"], defaultForgejoUser)
		}
		if got := secretValuesForRedaction(nil); got != nil {
			t.Fatalf("secretValuesForRedaction(nil) = %v, want nil", got)
		}
	})

	t.Run("empty or missing required credential fails", func(t *testing.T) {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, credFileAgyOAuthToken), []byte("   \n"), 0600)

		srv := &jobServer{credentialsDir: dir}
		if _, err := srv.loadCredentials([]string{microvm.CredentialAgy}); !errors.Is(err, errCredential) {
			t.Fatalf("empty agy token err = %v, want errCredential", err)
		}
		if _, err := srv.loadCredentials([]string{microvm.CredentialForgejo}); !errors.Is(err, errCredential) {
			t.Fatalf("missing forgejo token err = %v, want errCredential", err)
		}
		if _, err := srv.loadCredentials([]string{"unknown"}); !errors.Is(err, errCredential) {
			t.Fatalf("unknown profile err = %v, want errCredential", err)
		}
	})
}
