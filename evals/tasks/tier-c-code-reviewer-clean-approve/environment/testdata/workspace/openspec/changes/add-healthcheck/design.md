# Design

## Decisions
- Accept a variadic slice of `Probe` functions (`func(context.Context) error`) copied defensively at handler construction time.
- Return JSON `{"status":"ok"}` with HTTP 200 when all probes pass, or `{"status":"unavailable"}` with HTTP 503 when any probe fails or returns an error.
- Avoid leaking internal probe error details in public HTTP responses.
