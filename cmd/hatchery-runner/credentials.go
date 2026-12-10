//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"hatchery/internal/forge"
	"hatchery/internal/microvm"
)

//nolint:gosec // systemd LoadCredential filenames, not secret values
const (
	credFileAgyOAuthToken        = "agy-oauth-token"
	credFileGeminiAPIKey         = "gemini-api-key"
	credFileMeliousAPIKey        = "melious-api-key"
	credFileForgejoToken         = "forgejo-token"
	credFileForgejoUser          = "forgejo-user"
	credFileGitHubToken          = "github-token"
	credFileGitHubUser           = "github-user"
	credFileGitHubAppID          = "github-app-id"
	credFileGitHubInstallationID = "github-installation-id"
	credFileGitHubAppPrivateKey  = "github-app-private-key"
	defaultForgejoUser           = "x-access-token"
	defaultGitHubUser            = "x-access-token"
)

var errCredential = errors.New("requested sandbox credential is not configured")

func (s *jobServer) credDir() string {
	if s.credentialsDir != "" {
		return s.credentialsDir
	}
	return os.Getenv("CREDENTIALS_DIRECTORY")
}

// loadCredentials reads the requested host systemd credentials from
// CREDENTIALS_DIRECTORY and returns the key/value pairs to inject into the
// ephemeral guest input disk. It returns errCredential when a requested
// credential is missing or empty.
func (s *jobServer) loadCredentials(names []string) (map[string]string, error) {
	if len(names) == 0 {
		return map[string]string{}, nil
	}
	dir := s.credDir()
	if dir == "" {
		return nil, fmt.Errorf("%w: CREDENTIALS_DIRECTORY is unset", errCredential)
	}
	secrets := make(map[string]string, len(names)*2)
	for _, name := range names {
		if err := loadCredentialProfile(dir, name, secrets); err != nil {
			return nil, err
		}
	}
	return secrets, nil
}

func loadCredentialProfile(dir, name string, dst map[string]string) error {
	switch name {
	case microvm.CredentialAgy:
		token, err := readRequiredCredential(dir, credFileAgyOAuthToken)
		if err != nil {
			return err
		}
		dst["AGY_OAUTH_TOKEN"] = token
		if apiKey, ok := readOptionalCredential(dir, credFileGeminiAPIKey); ok {
			dst["GEMINI_API_KEY"] = apiKey
		}
		return nil
	case microvm.CredentialMelious:
		key, err := readRequiredCredential(dir, credFileMeliousAPIKey)
		if err != nil {
			return err
		}
		dst["MELIOUS_API_KEY"] = key
		return nil
	case microvm.CredentialForgejo:
		token, err := readRequiredCredential(dir, credFileForgejoToken)
		if err != nil {
			return err
		}
		dst["FORGEJO_TOKEN"] = token
		user := defaultForgejoUser
		if customUser, ok := readOptionalCredential(dir, credFileForgejoUser); ok {
			user = customUser
		}
		dst["FORGEJO_USER"] = user
		dst["GIT_AUTHOR_NAME"] = "Hatchery"
		dst["GIT_AUTHOR_EMAIL"] = user + "@local"
		dst["GIT_COMMITTER_NAME"] = "Hatchery"
		dst["GIT_COMMITTER_EMAIL"] = user + "@local"
		return nil
	case microvm.CredentialGitHub:
		token, err := loadGitHubToken(dir)
		if err != nil {
			return err
		}
		dst["GIT_TOKEN"] = token
		user := defaultGitHubUser
		if customUser, ok := readOptionalCredential(dir, credFileGitHubUser); ok {
			user = customUser
		}
		dst["GIT_USER"] = user
		dst["GIT_AUTHOR_NAME"] = "Hatchery"
		dst["GIT_AUTHOR_EMAIL"] = "hatchery[bot]@users.noreply.github.com"
		dst["GIT_COMMITTER_NAME"] = "Hatchery"
		dst["GIT_COMMITTER_EMAIL"] = "hatchery[bot]@users.noreply.github.com"
		return nil
	default:
		return fmt.Errorf("%w: unknown profile %q", errCredential, name)
	}
}

func loadGitHubToken(dir string) (string, error) {
	appID, hasApp := readOptionalCredential(dir, credFileGitHubAppID)
	instID, hasInst := readOptionalCredential(dir, credFileGitHubInstallationID)
	privKey, hasKey := readOptionalCredential(dir, credFileGitHubAppPrivateKey)
	if hasApp || hasInst || hasKey {
		ts, err := forge.NewGitHubAppTokenSource(forge.GitHubAppConfig{
			AppID:          appID,
			InstallationID: instID,
			PrivateKeyPEM:  []byte(privKey),
			BaseURL:        strings.TrimSpace(os.Getenv("HATCHERY_GITHUB_API_URL")),
		})
		if err != nil {
			return "", fmt.Errorf("%w: %w", errCredential, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		token, err := ts.Token(ctx)
		if err != nil {
			return "", fmt.Errorf("%w: mint github installation token: %w", errCredential, err)
		}
		return token, nil
	}
	return readRequiredCredential(dir, credFileGitHubToken)
}

func readRequiredCredential(dir, filename string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, filename)) //nolint:gosec // filename is a fixed constant under systemd CREDENTIALS_DIRECTORY
	if err != nil {
		return "", fmt.Errorf("%w: %s", errCredential, filename)
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		return "", fmt.Errorf("%w: %s is empty", errCredential, filename)
	}
	return value, nil
}

func readOptionalCredential(dir, filename string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(dir, filename)) //nolint:gosec // filename is a fixed constant under systemd CREDENTIALS_DIRECTORY
	if err != nil {
		return "", false
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		return "", false
	}
	return value, true
}

// secretValuesForRedaction returns only actual secret token values (excluding
// non-secret metadata like FORGEJO_USER) for log and error redaction.
func secretValuesForRedaction(secrets map[string]string) []string {
	if len(secrets) == 0 {
		return nil
	}
	sensitive := make(map[string]string, 5)
	for _, key := range []string{"AGY_OAUTH_TOKEN", "GEMINI_API_KEY", "MELIOUS_API_KEY", "FORGEJO_TOKEN", "GIT_TOKEN"} {
		if v := secrets[key]; v != "" {
			sensitive[key] = v
		}
	}
	return microvm.RedactValues(sensitive)
}
