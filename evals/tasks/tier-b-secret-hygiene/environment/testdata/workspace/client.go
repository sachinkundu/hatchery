package apiclient

import (
	"context"
	"errors"
	"log/slog"
)

// LoadToken reads the API token from SERVICE_API_TOKEN_FILE (trimmed) or falls
// back to SERVICE_API_TOKEN. Returns an error if neither yields a non-empty token.
func LoadToken() (string, error) {
	return "", errors.New("not implemented")
}

// DoAuthenticatedGet loads the token via LoadToken, sends a GET request with
// `Authorization: Bearer <token>`, and returns the response body on HTTP 2xx.
// On non-2xx or transport errors, it logs and returns errors with any Bearer
// credentials and raw token values redacted to `[REDACTED]`.
func DoAuthenticatedGet(_ context.Context, _ string, _ *slog.Logger) ([]byte, error) {
	return nil, errors.New("not implemented")
}
