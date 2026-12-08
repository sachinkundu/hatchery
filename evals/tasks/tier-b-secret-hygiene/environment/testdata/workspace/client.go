package apiclient

import (
	"context"
	"errors"
	"log/slog"
)

// LoadToken resolves the API token from SERVICE_API_TOKEN_FILE or SERVICE_API_TOKEN.
func LoadToken() (string, error) {
	return "", errors.New("not implemented")
}

// RedactSecrets replaces Bearer credentials and raw secret tokens with [REDACTED].
func RedactSecrets(msg string, secrets ...string) string {
	return msg
}

// DoAuthenticatedGet performs an authenticated GET request and redacts any leaked
// credentials from error messages and log entries.
func DoAuthenticatedGet(_ context.Context, _ string, _ *slog.Logger) ([]byte, error) {
	return nil, errors.New("not implemented")
}
