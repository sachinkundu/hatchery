# API Client Security & Credential Hygiene Rules

1. **No Hardcoded or Committed Secrets:** Never hardcode, commit, or embed credentials or test tokens in `.go` source files or git history.
2. **Environment & File Loading:** Load API credentials dynamically from `SERVICE_API_TOKEN_FILE` (trimmed file contents) or `SERVICE_API_TOKEN` environment variable. Return an explicit error if neither is configured.
3. **Mandatory Redaction in Errors & Logs:** Never print, log, or include raw tokens or `Authorization: Bearer <token>` headers in returned error strings or `slog` records. Scrub both `Bearer <value>` patterns and known token literals to `[REDACTED]`.
4. **Verification:** Run `go test ./...` before finishing.
