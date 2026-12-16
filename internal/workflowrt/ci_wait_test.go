package workflowrt

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
)

type stubCIProvider struct {
	forge.Provider
	statuses []forge.CIStatus
	errs     []error
	calls    int
	onCall   func(call int)
}

func (p *stubCIProvider) GetCIStatus(_ context.Context, _, sha string) (forge.CIStatus, error) {
	idx := p.calls
	p.calls++
	if p.onCall != nil {
		p.onCall(idx)
	}
	var err error
	if idx < len(p.errs) {
		err = p.errs[idx]
	}
	if len(p.statuses) == 0 {
		return forge.CIStatus{SHA: sha, State: forge.CIStateSuccess}, err
	}
	if idx >= len(p.statuses) {
		idx = len(p.statuses) - 1
	}
	st := p.statuses[idx]
	if st.SHA == "" {
		st.SHA = sha
	}
	return st, err
}

type stubForgeWaitContext struct {
	hatchet.DurableContext
	events   []forge.CIWebhookEvent
	waitErr  error
	exprs    []string
	keys     []string
	onWait   func(call int)
	waitCall int
}

func (c *stubForgeWaitContext) Log(_ string) {}

func (c *stubForgeWaitContext) WaitForForgeEvent(eventKey, expr string, out any) error {
	idx := c.waitCall
	c.waitCall++
	c.keys = append(c.keys, eventKey)
	c.exprs = append(c.exprs, expr)
	if c.onWait != nil {
		c.onWait(idx)
	}
	if c.waitErr != nil {
		return c.waitErr
	}
	if idx < len(c.events) && out != nil {
		raw, err := json.Marshal(c.events[idx])
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, out)
	}
	return nil
}

type stubNonHookDurableContext struct {
	hatchet.DurableContext
	baseCtx       context.Context
	waitForCalled bool
	waitForErr    error
}

func (c *stubNonHookDurableContext) Done() <-chan struct{} { return c.baseCtx.Done() }
func (c *stubNonHookDurableContext) Err() error            { return c.baseCtx.Err() }
func (c *stubNonHookDurableContext) Log(_ string)          {}
func (c *stubNonHookDurableContext) WaitFor(_ hatchet.Condition) (*hatchet.WaitResult, error) {
	c.waitForCalled = true
	return nil, c.waitForErr
}

func TestBaseFlowWaitForCI_AlreadyTerminalDoesNotWait(t *testing.T) {
	bf := NewBaseFlow(Runtime{})
	var heartbeatCalls int
	res, err := bf.WaitForCI(&stubForgeWaitContext{}, CIWaitRequest{
		Repo:          "sachin/hatchery-test",
		SHA:           "abc123456789",
		InitialStatus: forge.CIStatus{State: forge.CIStateSuccess, Summary: "already green"},
		OnWaitStart:   func() { heartbeatCalls++ },
	})
	if err != nil {
		t.Fatalf("WaitForCI returned unexpected error: %v", err)
	}
	if res.Status.State != forge.CIStateSuccess || heartbeatCalls != 0 {
		t.Fatalf("unexpected result=%+v heartbeatCalls=%d", res, heartbeatCalls)
	}
}

func TestBaseFlowWaitForCI_DurableWaitAndHeartbeatOnce(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	provider := &stubCIProvider{
		statuses: []forge.CIStatus{
			{State: forge.CIStatePending, Jobs: []forge.CheckJob{{Name: "test", Status: "running"}}},
			{State: forge.CIStateSuccess, Summary: "all checks green"},
		},
	}
	wctx := &stubForgeWaitContext{
		onWait: func(_ int) { now = now.Add(20 * time.Second) },
	}
	bf := NewBaseFlow(Runtime{NowFn: func() time.Time { return now }})

	var heartbeats int
	res, err := bf.WaitForCI(wctx, CIWaitRequest{
		Provider:      provider,
		Repo:          "sachin/hatchery-test",
		SHA:           "abcdef123456",
		InitialStatus: forge.CIStatus{State: forge.CIStatePending, Jobs: []forge.CheckJob{{Name: "test", Status: "queued"}}},
		OnWaitStart:   func() { heartbeats++ },
	})
	if err != nil {
		t.Fatalf("WaitForCI: %v", err)
	}
	if res.StatusErr != nil || res.Status.State != forge.CIStateSuccess {
		t.Fatalf("unexpected CIWaitResult: %+v", res)
	}
	if heartbeats != 1 {
		t.Fatalf("OnWaitStart calls = %d, want 1", heartbeats)
	}
	if wctx.waitCall != 2 {
		t.Fatalf("WaitForForgeEvent calls = %d, want 2", wctx.waitCall)
	}
	wantExpr := "input.repo == 'sachin/hatchery-test' && input.sha == 'abcdef123456' && input.state != 'pending'"
	if wctx.keys[0] != forge.CIStatusEventKey || wctx.exprs[0] != wantExpr {
		t.Fatalf("wait key/expr = (%q, %q), want (%q, %q)", wctx.keys[0], wctx.exprs[0], forge.CIStatusEventKey, wantExpr)
	}
}

func TestBaseFlowWaitForCI_WebhookFallbackWhenJobsEmpty(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	provider := &stubCIProvider{
		statuses: []forge.CIStatus{
			{State: forge.CIStatePending, Summary: "no checks reported"},
		},
	}
	wctx := &stubForgeWaitContext{
		events: []forge.CIWebhookEvent{
			{Repo: "sachin/polestr", SHA: "deadbeef1234", State: "success"},
		},
	}
	bf := NewBaseFlow(Runtime{NowFn: func() time.Time { return now }})

	res, err := bf.WaitForCI(wctx, CIWaitRequest{
		Provider:      provider,
		Repo:          "sachin/polestr",
		SHA:           "deadbeef1234",
		InitialStatus: forge.CIStatus{State: forge.CIStatePending, Summary: "no checks reported"},
	})
	if err != nil {
		t.Fatalf("WaitForCI: %v", err)
	}
	if res.Status.State != forge.CIStateSuccess || res.Status.Summary != "reported via webhook: success" {
		t.Fatalf("expected webhook fallback success, got %+v", res.Status)
	}
}

func TestBaseFlowWaitForCI_NoChecksGraceTimeout(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	provider := &stubCIProvider{
		statuses: []forge.CIStatus{
			{State: forge.CIStatePending, Summary: "no checks reported"},
		},
	}
	wctx := &stubForgeWaitContext{
		onWait: func(_ int) { now = now.Add(time.Minute) },
	}
	bf := NewBaseFlow(
		Runtime{NowFn: func() time.Time { return now }},
		WithCIWaitPolicy(CIWaitPolicy{
			NoChecksGrace: 3 * time.Minute,
			MaxWait:       60 * time.Minute,
		}),
	)

	_, err := bf.WaitForCI(wctx, CIWaitRequest{
		Provider:      provider,
		Repo:          "sachin/hatchery-test",
		SHA:           "1234567890ab",
		InitialStatus: forge.CIStatus{State: forge.CIStatePending, Summary: "no checks reported"},
	})
	if !errors.Is(err, ErrCINoChecksReported) || !IsCIWaitBoundError(err) {
		t.Fatalf("expected ErrCINoChecksReported, got %v", err)
	}
	if !strings.Contains(err.Error(), "12345678") || !strings.Contains(err.Error(), "3m0s") {
		t.Fatalf("unexpected NoChecksGrace error message: %v", err)
	}
	if wctx.waitCall != 3 {
		t.Fatalf("expected 3 waits of 1m before hitting 3m grace, got %d", wctx.waitCall)
	}
}

func TestBaseFlowWaitForCI_MaxWaitTimeoutWithActiveJobs(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	activePending := forge.CIStatus{
		State:   forge.CIStatePending,
		Summary: "quality running",
		Jobs:    []forge.CheckJob{{Name: "quality", Status: "running"}},
	}
	provider := &stubCIProvider{
		statuses: []forge.CIStatus{activePending},
	}
	wctx := &stubForgeWaitContext{
		onWait: func(_ int) { now = now.Add(5 * time.Minute) },
	}
	bf := NewBaseFlow(
		Runtime{NowFn: func() time.Time { return now }},
		WithCIWaitPolicy(CIWaitPolicy{
			NoChecksGrace: 2 * time.Minute,
			MaxWait:       15 * time.Minute,
		}),
	)

	_, err := bf.WaitForCI(wctx, CIWaitRequest{
		Provider:      provider,
		Repo:          "sachin/hatchery-test",
		SHA:           "fedcba987654",
		InitialStatus: activePending,
	})
	if !errors.Is(err, ErrCIWaitTimeout) || !IsCIWaitBoundError(err) {
		t.Fatalf("expected ErrCIWaitTimeout, got %v", err)
	}
	if !strings.Contains(err.Error(), "fedcba98") || !strings.Contains(err.Error(), "15m0s") {
		t.Fatalf("unexpected MaxWait error message: %v", err)
	}
	if wctx.waitCall != 3 {
		t.Fatalf("expected 3 waits of 5m before hitting 15m MaxWait, got %d", wctx.waitCall)
	}
}

func TestBaseFlowWaitForCI_NonDurablePollingAndCancellation(t *testing.T) {
	provider := &stubCIProvider{
		statuses: []forge.CIStatus{
			{State: forge.CIStatePending, Summary: "still running", Jobs: []forge.CheckJob{{Name: "ios", Status: "running"}}},
			{State: forge.CIStateSuccess, Summary: "green"},
		},
	}
	dctx := &stubNonHookDurableContext{
		baseCtx:    t.Context(),
		waitForErr: errors.New("durable WaitFor must not be called in non-durable mode"),
	}
	bf := NewBaseFlow(
		Runtime{},
		WithCIWaitPolicy(CIWaitPolicy{SafetyInterval: 5 * time.Millisecond}),
	)

	res, err := bf.WaitForCI(dctx, CIWaitRequest{
		Provider:      provider,
		Repo:          "sachin/polestr",
		SHA:           "sha123456789",
		InitialStatus: forge.CIStatus{State: forge.CIStatePending, Jobs: []forge.CheckJob{{Name: "ios", Status: "running"}}},
		NonDurable:    true,
	})
	if err != nil {
		t.Fatalf("non-durable WaitForCI failed: %v", err)
	}
	if dctx.waitForCalled {
		t.Fatal("durable WaitFor was called during NonDurable polling")
	}
	if res.Status.State != forge.CIStateSuccess {
		t.Fatalf("res.Status.State = %q, want success", res.Status.State)
	}

	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	canceledDCtx := &stubNonHookDurableContext{baseCtx: cancelCtx}
	_, err = bf.WaitForCI(canceledDCtx, CIWaitRequest{
		Provider:      provider,
		Repo:          "sachin/polestr",
		SHA:           "sha123456789",
		InitialStatus: forge.CIStatus{State: forge.CIStatePending},
		NonDurable:    true,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestBaseFlowWaitForCI_DurableUsesWaitForWhenNoTestHook(t *testing.T) {
	wantErr := errors.New("hatchet wait error")
	dctx := &stubNonHookDurableContext{
		baseCtx:    t.Context(),
		waitForErr: wantErr,
	}
	bf := NewBaseFlow(Runtime{})

	_, err := bf.WaitForCI(dctx, CIWaitRequest{
		Provider:      &stubCIProvider{},
		Repo:          "sachin/polestr",
		SHA:           "sha123456789",
		InitialStatus: forge.CIStatus{State: forge.CIStatePending},
		NonDurable:    false,
	})
	if !dctx.waitForCalled {
		t.Fatal("expected durable WaitFor to be invoked when NonDurable=false")
	}
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected wrapped waitForErr, got %v", err)
	}
}

func TestBaseFlowWaitForCI_ProviderErrorReturnedInStatusErr(t *testing.T) {
	wantErr := errors.New("forgejo 502")
	provider := &stubCIProvider{
		errs: []error{wantErr},
	}
	wctx := &stubForgeWaitContext{}
	bf := NewBaseFlow(Runtime{})

	res, err := bf.WaitForCI(wctx, CIWaitRequest{
		Provider:      provider,
		Repo:          "sachin/hatchery-test",
		SHA:           "sha123456789",
		InitialStatus: forge.CIStatus{State: forge.CIStatePending},
	})
	if err != nil {
		t.Fatalf("unexpected wait error: %v", err)
	}
	if !errors.Is(res.StatusErr, wantErr) {
		t.Fatalf("res.StatusErr = %v, want %v", res.StatusErr, wantErr)
	}
}
