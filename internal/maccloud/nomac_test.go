package maccloud

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNoMacProviderLifecycleAndRedaction(t *testing.T) {
	const apiKey = "nm_live_super_secret_key_987654"

	var (
		mu             sync.Mutex
		sessions       []map[string]any
		getSessionHits int
		stopPollHits   int
		jobPollHits    int
		lastCreateBody map[string]any
		lastFileBody   map[string]any
		lastExtendBody map[string]any
		seenIdempKeys  []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+apiKey {
			http.Error(w, "unauthorized for "+apiKey, http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost || r.Method == http.MethodDelete {
			seenIdempKeys = append(seenIdempKeys, r.Header.Get("Idempotency-Key"))
		}

		bodyBytes, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/mac/sessions":
			_ = json.NewEncoder(w).Encode(map[string]any{"sessions": sessions})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/mac/sessions":
			_ = json.Unmarshal(bodyBytes, &lastCreateBody)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "sess-new-1",
				"state":  "provisioning",
				"access": map[string]any{"drive": "hatchery-ios"},
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/mac/sessions/sess-new-1":
			getSessionHits++
			if stopPollHits > 0 {
				stopPollHits++
				state := "stopping"
				if stopPollHits >= 3 {
					state = "stopped"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "sess-new-1", "state": state})
				return
			}
			state := "provisioning"
			if getSessionHits >= 2 {
				state = "ready"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "sess-new-1",
				"state":       state,
				"drive":       "hatchery-ios",
				"stop_notice": map[string]any{"minutes_left": 12, "reason": "max_duration"},
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/mac/sessions/sess-new-1/files":
			_ = json.Unmarshal(bodyBytes, &lastFileBody)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/mac/sessions/sess-new-1/jobs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job_id": "job-42",
				"state":  "running",
			})

		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/mac/sessions/sess-new-1/jobs/job-42":
			jobPollHits++
			if jobPollHits < 2 {
				_ = json.NewEncoder(w).Encode(map[string]any{"job_id": "job-42", "state": "running"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job_id":    "job-42",
				"state":     "completed",
				"exit_code": 0,
				"stdout":    "ok\n",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/mac/sessions/sess-new-1/extend":
			_ = json.Unmarshal(bodyBytes, &lastExtendBody)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    "sess-new-1",
				"state": "ready",
				"drive": "hatchery-ios",
			})

		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/mac/sessions/sess-new-1":
			if r.URL.Query().Get("confirm") != "true" {
				http.Error(w, "missing confirm=true", http.StatusBadRequest)
				return
			}
			stopPollHits = 1
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "sess-new-1", "state": "stopping"})

		default:
			http.Error(w, "unexpected route "+r.Method+" "+r.URL.Path+" key="+apiKey, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	p, err := NewNoMacProvider(NoMacConfig{
		BaseURL:     srv.URL,
		APIKey:      apiKey,
		HTTPClient:  srv.Client(),
		PollTimeout: 5 * time.Second,
		PollFloor:   5 * time.Millisecond,
		WaitSeconds: 5,
	})
	if err != nil {
		t.Fatalf("NewNoMacProvider: %v", err)
	}

	ctx := context.Background()

	// 1. Create and wait until ready.
	sess, err := p.EnsureRunning(ctx, StartRequest{
		DriveName:          "hatchery-ios",
		MaxDurationSeconds: 7200,
		IdleTimeoutSeconds: 600,
	})
	if err != nil {
		t.Fatalf("EnsureRunning create: %v", err)
	}
	if sess.ID != "sess-new-1" || sess.State != StateReady || sess.StopNotice == nil || sess.StopNotice.MinutesLeft != 12 {
		t.Fatalf("unexpected session: %+v", sess)
	}
	if access, ok := lastCreateBody["access"].(map[string]any); !ok || access["drive"] != "hatchery-ios" || access["prompts"] != "auto" {
		t.Fatalf("unexpected create access payload: %+v", lastCreateBody)
	}
	if lastCreateBody["reuse"] != true {
		t.Fatalf("reuse = %v, want true", lastCreateBody["reuse"])
	}

	// 2. WriteFile (text and binary).
	if err := p.WriteFile(ctx, sess.ID, BootstrapFile{
		Path:       "/tmp/.hatchery-cloud-env",
		Content:    []byte("FOO=bar\n"),
		Executable: false,
	}); err != nil {
		t.Fatalf("WriteFile text: %v", err)
	}
	if lastFileBody["path"] != "/tmp/.hatchery-cloud-env" || lastFileBody["content"] != "FOO=bar\n" {
		t.Fatalf("unexpected text WriteFile payload: %+v", lastFileBody)
	}

	bin := []byte{0xff, 0x00, 0xfe}
	if err := p.WriteFile(ctx, sess.ID, BootstrapFile{
		Path:       "/tmp/bin.dat",
		Content:    bin,
		Executable: true,
	}); err != nil {
		t.Fatalf("WriteFile binary: %v", err)
	}
	if lastFileBody["content_base64"] != base64.StdEncoding.EncodeToString(bin) || lastFileBody["executable"] != true {
		t.Fatalf("unexpected binary WriteFile payload: %+v", lastFileBody)
	}

	// 3. Exec with async poll.
	execRes, err := p.Exec(ctx, sess.ID, ExecSpec{
		Argv:           []string{"/bin/bash", "-lc", "echo ok"},
		TimeoutSeconds: 30,
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if execRes.ExitCode != 0 || execRes.Stdout != "ok\n" || jobPollHits != 2 {
		t.Fatalf("Exec = %+v (jobPollHits=%d)", execRes, jobPollHits)
	}

	// 4. Extend.
	extSess, err := p.Extend(ctx, sess.ID, 60)
	if err != nil {
		t.Fatalf("Extend: %v", err)
	}
	if extSess.ID != sess.ID || lastExtendBody["minutes"] != float64(60) {
		t.Fatalf("Extend = (%+v, body=%+v)", extSess, lastExtendBody)
	}

	// 5. Stop polls until state leaves "stopping".
	if err := p.Stop(ctx, sess.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if stopPollHits < 3 {
		t.Fatalf("expected Stop to poll until stopped, stopPollHits=%d", stopPollHits)
	}

	// Verify all mutating requests sent non-empty Idempotency-Key.
	if len(seenIdempKeys) < 5 {
		t.Fatalf("expected >= 5 idempotent calls, got %d", len(seenIdempKeys))
	}
	for i, k := range seenIdempKeys {
		if strings.TrimSpace(k) == "" {
			t.Fatalf("mutating call %d missing Idempotency-Key", i)
		}
	}

	// 6. Reuse existing ready session on matching drive without POST create.
	mu.Lock()
	sessions = []map[string]any{
		{"id": "sess-other", "state": "ready", "drive": "other-drive"},
		{"id": "sess-reused", "state": "ready", "drive": "hatchery-ios"},
	}
	mu.Unlock()
	reused, err := p.EnsureRunning(ctx, StartRequest{DriveName: "hatchery-ios"})
	if err != nil {
		t.Fatalf("EnsureRunning reuse: %v", err)
	}
	if reused.ID != "sess-reused" {
		t.Fatalf("reused.ID = %q, want sess-reused", reused.ID)
	}

	// 7. Error messages redact API key.
	_, err = p.Status(ctx, "missing-session")
	if err == nil {
		t.Fatal("expected error for missing session")
	}
	if strings.Contains(err.Error(), apiKey) {
		t.Fatalf("error leaked apiKey: %v", err)
	}
	if p.Name() != "nomac" {
		t.Fatalf("Name = %q, want nomac", p.Name())
	}
}

func TestNoMacProviderValidationAndDecodingEdgeCases(t *testing.T) {
	if _, err := NewNoMacProvider(NoMacConfig{}); err == nil {
		t.Fatal("expected error for missing API key")
	}
	if _, err := NewNoMacProvider(NoMacConfig{APIKey: "k", BaseURL: "ftp://bad"}); err == nil {
		t.Fatal("expected error for invalid base URL")
	}
	p, err := NewNoMacProvider(NoMacConfig{APIKey: "secret-key-1234", WaitSeconds: 99})
	if err != nil {
		t.Fatalf("NewNoMacProvider defaults: %v", err)
	}
	if p.waitSeconds != maxWaitSeconds {
		t.Fatalf("waitSeconds = %d, want %d", p.waitSeconds, maxWaitSeconds)
	}
	ctx := context.Background()
	if err := p.WriteFile(ctx, "", BootstrapFile{Path: "/tmp/a"}); err == nil {
		t.Fatal("expected error for empty session ID on WriteFile")
	}
	if err := p.WriteFile(ctx, "s1", BootstrapFile{}); err == nil {
		t.Fatal("expected error for empty path on WriteFile")
	}
	if _, err := p.Exec(ctx, "", ExecSpec{Argv: []string{"true"}}); err == nil {
		t.Fatal("expected error for empty session ID on Exec")
	}
	if _, err := p.Exec(ctx, "s1", ExecSpec{}); err == nil {
		t.Fatal("expected error for empty argv on Exec")
	}
	if _, err := p.Extend(ctx, "", 10); err == nil {
		t.Fatal("expected error for empty session ID on Extend")
	}
	if _, err := p.Extend(ctx, "s1", 0); err == nil {
		t.Fatal("expected error for non-positive minutes on Extend")
	}
	if err := p.Stop(ctx, ""); err == nil {
		t.Fatal("expected error for empty session ID on Stop")
	}

	// Verify envelope & array decoders.
	arr, err := decodeNoMacSessionList([]byte(`[{"session_id":"s1","status":"provisioning","drive_name":"d1"}]`))
	if err != nil || len(arr) != 1 || arr[0].ID != "s1" || arr[0].State != StateProvisioning {
		t.Fatalf("decode array = (%+v, %v)", arr, err)
	}
	if sel, ok := selectReusableSession(arr, "d1"); !ok || sel.ID != "s1" {
		t.Fatalf("selectReusableSession fallback = (%+v, %v)", sel, ok)
	}
	dataEnv, err := decodeNoMacSessionList([]byte(`{"data":[{"id":"s2","state":"ready"}]}`))
	if err != nil || len(dataEnv) != 1 || dataEnv[0].ID != "s2" {
		t.Fatalf("decode data envelope = (%+v, %v)", dataEnv, err)
	}
	sessEnv, err := decodeNoMacSession([]byte(`{"session":{"id":"s3","state":"ready","drive":{"id":"drv_123","name":"hatchery-ios","state":"mounted"}},"stop_notice":{"minutes_left":9,"reason":"max_duration","message":"stopping soon"}}`))
	if err != nil || sessEnv.ID != "s3" || sessEnv.DriveName != "hatchery-ios" || sessEnv.StopNotice == nil || sessEnv.StopNotice.MinutesLeft != 9 {
		t.Fatalf("decode session envelope with object drive + top-level stop_notice = (%+v, %v)", sessEnv, err)
	}
	liveList, err := decodeNoMacSessionList([]byte(`{
		"sessions": [
			{"id":"ses_inline","state":"queued","in_line":true,"drive":{"id":"drv_1","name":"hatchery-ios"}},
			{"id":"ses_run","state":"ready","purpose":"run","drive":{"id":"drv_1","name":"hatchery-ios"}},
			{"id":"ses_none","state":"ready","access":{"drive":"none"},"drive":null},
			{"id":"ses_failed","state":"failed","failure_code":"vm_boot_timeout","drive":{"id":"drv_1","name":"hatchery-ios"}},
			{"id":"ses_ok","state":"ready","drive":{"id":"drv_1","name":"hatchery-ios","state":"mounted"}}
		]
	}`))
	if err != nil || len(liveList) != 5 {
		t.Fatalf("decode live session list = (%+v, %v)", liveList, err)
	}
	if liveList[3].State != StateError || liveList[3].Error != "vm_boot_timeout" {
		t.Fatalf("expected failed session normalized to StateError, got %+v", liveList[3])
	}
	if sel, ok := selectReusableSession(liveList, "hatchery-ios"); !ok || sel.ID != "ses_ok" {
		t.Fatalf("selectReusableSession live list = (%+v, %v), want ses_ok", sel, ok)
	}
	jobEnv, err := decodeNoMacJob([]byte(`{"job":{"id":"j1","status":"completed","exit_code":0}}`))
	if err != nil || jobEnv.JobID != "j1" {
		t.Fatalf("decode job envelope = (%+v, %v)", jobEnv, err)
	}
	if got := p.redact("key=secret-key-1234"); strings.Contains(got, "secret-key-1234") {
		t.Fatalf("redact leaked apiKey: %q", got)
	}
}
