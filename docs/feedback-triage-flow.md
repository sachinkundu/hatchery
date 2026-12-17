# Project-Agnostic User Feedback Capture & Agent Triage (`feedback-flow` / `SAC-449`)

`feedback-flow` gives external and internal beta users (starting with Apple TestFlight testers on `polestr`, App Store Connect App ID `6845384814`) a zero-friction, zero-SDK, privacy-preserving path to report crashes, screenshots, and UX/feature feedback **without having access to our internal Linear workspace**, while enforcing a strict **human-in-the-loop prompt-injection boundary** before any code workflow (`bug-flow` or `dev-flow`) executes.

---

## 1. Architectural Decisions & Safety Invariants

1. **Hatchet-Native & Project-Agnostic (`project` + `source`):**
   - Runs natively inside Hatchery as the `feedback-flow` Hatchet workflow on `homedesktop`, reusing `/etc/hatchery/projects.json` (and `/etc/hatchery/projects-staging.json`), 6-layer `internal/models` dual-runner routing (`RoleFeedbackTriager`), Langfuse v4 trajectory spans, ATIF redaction, Factory Cockpit projection (`hatchery-ui`), and Staging/Production Hatchet tenant isolation.
2. **Webhooks First, Zero Third-Party Mobile SDKs:**
   - Exposes `POST /webhooks/feedback/{source}/{project}` on `hatchery-linear` (`127.0.0.1:8100`, proxied via public Tailscale Funnel `/webhooks/feedback`).
   - Primary adapter (`source = "testflight"`) verifies Apple's `X-Apple-SIGNATURE: hmacsha256=<hex>` header, handles `WEBHOOK_PING_CREATED`, and hydrates full TestFlight screenshot feedback (`betaFeedbackScreenshotSubmissions`) and crash reports (`betaFeedbackCrashSubmissions` + `crashLog`) via App Store Connect REST API v1 using short-lived `ES256` JWTs.
   - Generic signed webhook adapter (`source = "webhook"`, `X-Hatchery-Signature: sha256=<hex>`) supports custom channels (email forwarders such as `polestr@voxdez.com`, web forms, Play Console bridges, and Staging E2E verification) through the exact same `feedback.Source` interface.
3. **Permanent Linear Media Persistence:**
   - App Store Connect screenshot download URLs expire rapidly. Node 1 (`ingest-and-persist`) downloads attached screenshots immediately and uploads them to Linear cloud storage via Linear's two-step `fileUpload` GraphQL mutation + presigned `PUT`, embedding permanent `https://uploads.linear.app/...` URLs in standalone `Backlog` Linear issues (and `already_fixed` traceability notes).
4. **Hardware & Capability Isolation Against Prompt Injection:**
   - Beta tester comments, crash logs, and screenshots are **untrusted external input**.
   - **Two-step credential isolation in Node 2 (`triage-submission`):**
     1. **Step 2a (`feedback-checkout`):** Pure deterministic shell `git clone` of `BaseBranch` (plus tags and `HEAD` commit count) in a Linux Firecracker microVM on `homedesktop` — runs with zero tester data and zero LLM execution.
     2. **Step 2b (`feedback-triage`):** Resumes the cloned Firecracker workspace (`ResumeFrom`), materializes `.hatchery/feedback/` (`submission.json`, `crash.log`, `screenshots/*`), and runs the vision-capable `feedback_triager` model with **ONLY** the LLM runner credential (`agy` or `melious`) — **zero Git push/Forgejo tokens, zero Linear credentials, and zero App Store Connect keys** exist inside the VM.
   - Even `code_runner: "macos"` repositories (`polestr`, `hatchery-ios-test`) execute read-only codebase + multimodal screenshot triage in **Linux Firecracker on `homedesktop`** (`24/7` availability, `$0` cloud macOS spend while laptop is closed).
   - **Non-Executing Intake Boundary:** Config validation (`internal/linear`) rejects any `feedback.intake_state` that overlaps `trigger_states` (`Ready`, `Todo`). Pure-Go Node 3 (`record-triage`) lands actionable items strictly in `Backlog` (or an operator-configured non-trigger state such as `Triage`) with the `"User Feedback"` label plus `"Bug"`, `"Feature"`, or `"Improvement"`, auto-assigning the configured maintainer (`feedback.assignee`) to trigger native Linear notification. A human promotes approved items to `Todo` to launch `bug-flow` or `dev-flow` — or bundles multiple `Backlog`/`Triage` `User Feedback` tickets into one single-pass delivery ticket using `Closes <ID>` / `Fixes <ID>` directives (`SAC-566`), which automatically hydrates each referenced ticket's Markdown + TestFlight `uploads.linear.app` screenshots into `$HATCHERY_SCRATCH_DIR/linear/`, enforces them as mandatory acceptance criteria, mirrors them to `In Progress`, and closes them automatically on merge (`Done` in `dev-flow` / `Testing` in `bug-flow`).
5. **Multi-Layer Idempotency & Zero Clutter:**
   - Per-project workflow concurrency (`MaxRuns: 1`, `GroupRoundRobin` keyed on `input.project`) serializes simultaneous reports for the same project so back-to-back tester reports cleanly link (`Related to`) onto newly created issues instead of racing.
   - Node 1 checks both a durable local ledger (`<trajectoryDir>/feedback-seen/<sha256>.json`) and recent project Linear issues/comments for deterministic HTML comment markers (`<!-- hatchery:feedback:<source>:<submission_id> -->`), guaranteeing at-most-once processing across webhook retries.
   - Already-fixed reports matching a known `Done`/`Testing` Linear issue append a traceability note there; completely non-actionable/spam submissions (or historical fixes with no Linear issue) record their verdict in Hatchet/Cockpit and the seen-ledger without cluttering Linear.

---

## 2. End-to-End Architecture & 3-Node Hatchet DAG

```mermaid
flowchart LR
    ASC["App Store Connect / Custom Source\n(Webhook POST + HMAC-SHA256)"] -->|"Tailscale Funnel\n/webhooks/feedback/{source}/{project}"| HL["hatchery-linear (:8100)\nVerify HMAC -> Resolve Project Env\n(Ping => 200 OK)"]
    HL -->|"RunNoWait feedback-flow\n(Prod or Staging Tenant)"| N1

    subgraph FF["Hatchet Workflow: feedback-flow (1 concurrent run per project)"]
        N1["1. ingest-and-persist\n(Host Go: Idempotency gate -> Fetch ASC API\n-> Upload screenshots via Linear fileUpload\n-> Pack out-of-band feedback tar.gz)"]
        N2["2. triage-submission\n(Firecracker 2a: git clone BaseBranch\nFirecracker 2b: zero-Git/Linear-token vision agent\nfeedback_triager + JSON schema)"]
        N3["3. record-triage\n(Host Go: Create Backlog issue / Linked Backlog issue /\nAlready-fixed note / Skip spam + Assignee & Notify)"]
        N1 --> N2 --> N3
    end

    N1 -->|"fileUpload + PUT"| LIN["Linear API & Storage\n(uploads.linear.app)"]
    N3 -->|"Backlog + User Feedback\n+ Related Relation + Assignee"| LIN
```

---

## 3. Cross-Package Go Interfaces & Contracts

### 3.1 `internal/feedback` — Pluggable Sources, ASC ES256 Client & Idempotency Ledger

```go
package feedback

const (
	WorkflowName = "feedback-flow"

	SourceTestFlight = "testflight"
	SourceWebhook    = "webhook"

	KindScreenshot = "screenshot"
	KindCrash      = "crash"
	KindReport     = "report"

	ActionTrigger = "trigger_feedback_flow"
	ActionPing    = "ping"
	ActionIgnore  = "ignore"

	AppleSignatureHeader    = "X-Apple-Signature"
	HatcherySignatureHeader = "X-Hatchery-Signature"
)

type InlineScreenshot struct {
	Filename    string `json:"filename,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	DataBase64  string `json:"data_base64,omitempty"`
	URL         string `json:"url,omitempty"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
}

type InlineSubmission struct {
	Kind        string             `json:"kind,omitempty"`
	SubmittedAt string             `json:"submitted_at,omitempty"`
	Comment     string             `json:"comment,omitempty"`
	AppVersion  string             `json:"app_version,omitempty"`
	BuildNumber string             `json:"build_number,omitempty"`
	DeviceModel string             `json:"device_model,omitempty"`
	OSVersion   string             `json:"os_version,omitempty"`
	Locale      string             `json:"locale,omitempty"`
	Timezone    string             `json:"timezone,omitempty"`
	TesterEmail string             `json:"tester_email,omitempty"`
	TesterName  string             `json:"tester_name,omitempty"`
	CrashLog    string             `json:"crash_log,omitempty"`
	Screenshots []InlineScreenshot `json:"screenshots,omitempty"`
	Metadata    map[string]string  `json:"metadata,omitempty"`
}

type TriggerPayload struct {
	Project      string            `json:"project"`
	Source       string            `json:"source"`
	SubmissionID string            `json:"submission_id"`
	EventID      string            `json:"event_id,omitempty"`
	EventType    string            `json:"event_type,omitempty"`
	Kind         string            `json:"kind"`
	ReceivedAt   string            `json:"received_at,omitempty"`
	DryRun       bool              `json:"dry_run,omitempty"`
	Model        string            `json:"model,omitempty"`
	Inline       *InlineSubmission `json:"inline,omitempty"`
}

type ClassifiedWebhook struct {
	Action  string
	Reason  string
	Trigger *TriggerPayload
}

type ScreenshotAsset struct {
	Filename       string `json:"filename"`
	ContentType    string `json:"content_type"`
	Width          int    `json:"width,omitempty"`
	Height         int    `json:"height,omitempty"`
	Data           []byte `json:"-"`
	LinearAssetURL string `json:"linear_asset_url,omitempty"`
}

type Submission struct {
	Source         string            `json:"source"`
	SubmissionID   string            `json:"submission_id"`
	Kind           string            `json:"kind"`
	SubmittedAt    string            `json:"submitted_at,omitempty"`
	Comment        string            `json:"comment,omitempty"`
	AppVersion     string            `json:"app_version,omitempty"`
	BuildNumber    string            `json:"build_number,omitempty"`
	BuildUploaded  string            `json:"build_uploaded_at,omitempty"`
	DeviceModel    string            `json:"device_model,omitempty"`
	OSVersion      string            `json:"os_version,omitempty"`
	Locale         string            `json:"locale,omitempty"`
	Timezone       string            `json:"timezone,omitempty"`
	ConnectionType string            `json:"connection_type,omitempty"`
	BatteryPct     *int              `json:"battery_percentage,omitempty"`
	AppUptimeMs    *int64            `json:"app_uptime_ms,omitempty"`
	DiskBytesLeft  *int64            `json:"disk_bytes_available,omitempty"`
	ScreenWidth    *int              `json:"screen_width,omitempty"`
	ScreenHeight   *int              `json:"screen_height,omitempty"`
	TesterEmail    string            `json:"tester_email,omitempty"`
	TesterName     string            `json:"tester_name,omitempty"`
	CrashLog       string            `json:"crash_log,omitempty"`
	Screenshots    []ScreenshotAsset `json:"screenshots,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
}

type Source interface {
	Name() string
	FetchSubmission(ctx context.Context, trig TriggerPayload) (Submission, error)
}
```

- **Idempotency helpers:**
  - `DedupeMarker(source, submissionID string) string` → `<!-- hatchery:feedback:<lower-source>:<trimmed-id> -->`
  - `SeenEntry{Project, Source, SubmissionID, Disposition, IssueID, IssueURL, ProcessedAt string}`
  - `CheckSeen(trajectoryDir, project, source, submissionID string) (*SeenEntry, bool, error)`
  - `RecordSeen(trajectoryDir string, entry SeenEntry) error` (atomic `0600` temp-file write + rename under `<trajectoryDir>/feedback-seen/`).
- **App Store Connect (`testflight.go`):**
  - `VerifyAppStoreConnectSignature(body []byte, sigHeader string, secret []byte) bool` (`hmacsha256=<hex>`, constant-time `hmac.Equal`).
  - `ParseAppStoreConnectWebhook(project string, body []byte, now time.Time) (ClassifiedWebhook, error)` supporting `WEBHOOK_PING_CREATED` / `webhookPingCreated`, `BETA_FEEDBACK_SCREENSHOT_SUBMISSION_CREATED` / `betaFeedbackScreenshotSubmissionCreated`, and `BETA_FEEDBACK_CRASH_SUBMISSION_CREATED` / `betaFeedbackCrashSubmissionCreated` (extracting submission ID from either `relationships.instance.data.id` or `relationships.resource.data.id`).
  - `ASCTokenSource` (`NewASCTokenSource(ASCAuthConfig{IssuerID, KeyID, PrivateKey string, Now func() time.Time})`): parses raw PEM `.p8` or single-line base64 `.p8` PKCS#8 ECDSA P-256 keys and signs cached `ES256` JWTs (`aud: "appstoreconnect-v1"`).
  - `TestFlightSource` (`NewTestFlightSource(TestFlightConfig)`): fetches `/v1/betaFeedbackScreenshotSubmissions/{id}?include=build,build.preReleaseVersion,tester` (falling back to `include=build,tester`) or `/v1/betaFeedbackCrashSubmissions/{id}` + `/crashLog?fields[betaCrashLogs]=logText`, and downloads up to 5 screenshots (max `15 MiB` each).

### 3.2 `internal/linear` — `FeedbackConfig`, `UploadFile` & Assignee / Dedup Support

In `internal/linear/projects.go`:
```go
const (
	DefaultFeedbackIntakeState = "Backlog"
	DefaultFeedbackIntakeLabel = "User Feedback"
)

type FeedbackSourceConfig struct {
	Enabled                 bool   `json:"enabled,omitempty"`
	AppID                   string `json:"app_id,omitempty"`
	BundleID                string `json:"bundle_id,omitempty"`
	WebhookSecretCredential string `json:"webhook_secret_credential,omitempty"`
	IssuerIDCredential      string `json:"issuer_id_credential,omitempty"`
	KeyIDCredential         string `json:"key_id_credential,omitempty"`
	PrivateKeyCredential    string `json:"private_key_credential,omitempty"`
	PollFallback            bool   `json:"poll_fallback,omitempty"`
}

type FeedbackConfig struct {
	Enabled          bool                            `json:"enabled,omitempty"`
	IntakeState      string                          `json:"intake_state,omitempty"`
	IntakeLabels     []string                        `json:"intake_labels,omitempty"`
	Assignee         string                          `json:"assignee,omitempty"`
	NotifyWebhookURL string                          `json:"notify_webhook_url,omitempty"`
	Sources          map[string]FeedbackSourceConfig `json:"sources,omitempty"`
}
```
- `ProjectConfig` adds `Feedback FeedbackConfig `json:"feedback,omitzero"``.
- `resolveFeedbackConfig` enforces:
  - `intake_state` (default `"Backlog"`) MUST NOT equal any state in `cfg.TriggerStates` (or default `["Ready", "Todo"]` when `cfg.TriggerStates` is empty).
  - Enabled `"testflight"` source requires numeric `app_id` and safe credential filenames (`[a-zA-Z0-9._-]+`, no `/` or `..`), defaulting ASC credentials to `"asc-issuer-id"`, `"asc-key-id"`, and `"asc-private-key-p8"`, and `webhook_secret_credential` required when enabled.
  - Enabled `"webhook"` source requires safe `webhook_secret_credential`.
- `Client` additions (`internal/linear/upload.go` & `internal/linear/client.go`):
  - `UploadFile(ctx context.Context, filename, contentType string, data []byte) (string, error)`
  - `CreateIssueInput.Assignee string` (resolved to `assigneeId` via UUID or case-insensitive user `email` / `name` / `displayName` query)
  - `FindIssueWithMarker(ctx context.Context, projectName, marker string, since time.Time) (*Issue, bool, error)`
  - `CreateIssueRelation(ctx context.Context, issueID, relatedIssueID, relationType string) error` (defaults `relationType` to `RelationRelated = "related"` so linked `Backlog` feedback tickets remain open rather than auto-closing into Linear's `Duplicate` state)

### 3.3 `internal/models` & `internal/prompts` — Vision Role `feedback_triager`

- `models.RoleFeedbackTriager = "feedback_triager"`:
  - Included in `models.AllRoles()`.
  - `models.RequiresVision(role)` returns `true` for `RoleDemoVerifier` and `RoleFeedbackTriager` (automatically activating the `[VISION]` badge and non-vision model block in `cmd/hatchery-ui`'s Admin Model Routing drawer).
  - Mapped to `"melious/glm-5.3-flash"` in `ProfileMeliousReviews` and `"ultra/gemini-4-neon-high"` in `ProfileAllUltra` (both in `DefaultConfig()` and `deploy/models.example.json`).
- `prompts.FeedbackTriager Name = "feedback_triager"` (`prompts/feedback_triager.tmpl` + `prompts.FeedbackTriageVerdictSchema`):
  - Enforces strict JSON output:
    - `disposition`: `"new_bug"` | `"new_feature"` | `"new_improvement"` | `"duplicate"` | `"already_fixed"` | `"non_actionable"`
    - `category` (`"bug"` | `"feature"` | `"improvement"`), `matched_issue_id`, `title`, `severity` (`"critical"` | `"high"` | `"medium"` | `"low"`), `summary`, `visual_findings`, `crash_analysis`, `repro_steps`, `expected`, `actual`, `user_problem`, `evidence`, `suspected_files`, `fixed_in_ref`.

### 3.4 `cmd/hatchery-linear` — Webhook Endpoint Routing

- Route: `POST /webhooks/feedback/{source}/{project}` on `127.0.0.1:8100`.
- Public Tailscale Funnel mount: `/webhooks/feedback` → `http://127.0.0.1:8100/webhooks/feedback` (`hatchery-ui` on `:8462` remains 100% tailnet-only).
- Resolution flow:
  1. Look up `{project}` (case-insensitive) in `b.router.Projects`; require `cfg.Feedback.Enabled` and enabled `srcCfg, ok := cfg.Feedback.SourceConfig(source)` (fail-closed `404` / `200 ignored` when disabled, `401` on invalid/missing HMAC signature).
  2. Load signing secret via `srcCfg.WebhookSecretCredential` from `CREDENTIALS_DIRECTORY` (with env fallback `HATCHERY_FEEDBACK_SECRET_<UPPER_CRED>` for tests/local dev).
  3. Verify `X-Apple-Signature` (`testflight`) or `X-Hatchery-Signature` (`webhook`) over raw body (max `2 MiB`).
  4. Classify payload: `ActionPing` → `200 OK {"status":"ok","action":"ping"}`; `ActionIgnore` → `200 OK {"status":"ignored"}`; `ActionTrigger` → dispatch `TriggerFeedbackFlow` to the project's `prod` or `staging` Hatchet tenant!

### 3.5 `deploy/sync-asc-feedback.sh` — Zero-Echo Secret Plumbing & Webhook Registration

- Reads `voxdez-asc-issuer-id`, `voxdez-asc-key-id`, and `voxdez-asc-private-key-p8` from macOS Keychain (`security find-generic-password`), validates non-empty values without printing secrets, writes `0600` root-only `/etc/hatchery/asc-{issuer-id,key-id,private-key-p8}` and `/etc/hatchery/asc-<project>-webhook-secret` on `homedesktop`, installs optional systemd `LoadCredential=` drop-ins (`/etc/systemd/system/hatchery{,-staging,-linear}.service.d/asc-feedback.conf`), registers/updates the App Store Connect webhook (`POST /v1/webhooks` for `BETA_FEEDBACK_SCREENSHOT_SUBMISSION_CREATED` and `BETA_FEEDBACK_CRASH_SUBMISSION_CREATED`), and triggers `POST /v1/webhookPings` to verify live Apple-to-Hatchery delivery.
