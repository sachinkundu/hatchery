package workflowrt

import (
	"errors"
	"fmt"
	"strings"
	"time"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/forge"
)

var (
	// ErrCINoChecksReported indicates Forge CI reported no checks past NoChecksGrace.
	ErrCINoChecksReported = errors.New("no CI checks reported")
	// ErrCIWaitTimeout indicates pending CI exceeded MaxWait without reaching a terminal state.
	ErrCIWaitTimeout = errors.New("CI wait timed out")
)

// IsCIWaitBoundError reports whether err was caused by exceeding a BaseFlow CIWaitPolicy bound.
func IsCIWaitBoundError(err error) bool {
	return errors.Is(err, ErrCINoChecksReported) || errors.Is(err, ErrCIWaitTimeout)
}

// ForgeEventWaiter is an optional test hook implemented by fake durable contexts
// to supply deterministic Forge webhook events without real Hatchet durable waits.
type ForgeEventWaiter interface {
	WaitForForgeEvent(eventKey, expr string, out any) error
}

// CIWaitRequest configures a bounded BaseFlow.WaitForCI call.
type CIWaitRequest struct {
	Provider      forge.Provider
	Repo          string
	SHA           string
	InitialStatus forge.CIStatus
	NonDurable    bool
	OnWaitStart   func()
}

// CIWaitResult contains the observed CI status and any provider polling error.
type CIWaitResult struct {
	Status    forge.CIStatus
	StatusErr error
}

// WaitForCI waits for pending Forge CI checks to reach a terminal state while enforcing
// BaseFlow's NoChecksGrace and MaxWait bounds.
func (b BaseFlow) WaitForCI(ctx hatchet.DurableContext, req CIWaitRequest) (CIWaitResult, error) {
	status := req.InitialStatus
	if status.State != forge.CIStatePending {
		return CIWaitResult{Status: status}, nil
	}
	if req.Provider == nil {
		return CIWaitResult{Status: status}, errors.New("wait for CI: forge provider is required")
	}

	policy := b.CIWaitPolicy()
	start := b.Now()
	emittedWait := false
	var lastStatusErr error

	for status.State == forge.CIStatePending {
		if boundErr := checkCIWaitBounds(req.SHA, status, b.Now().Sub(start), policy); boundErr != nil {
			return CIWaitResult{Status: status}, boundErr
		}
		if !emittedWait {
			if req.OnWaitStart != nil {
				req.OnWaitStart()
			}
			emittedWait = true
		}

		evt, waitErr := waitForgeCIEvent(ctx, req.Repo, req.SHA, req.NonDurable, policy.SafetyInterval)
		if waitErr != nil {
			return CIWaitResult{Status: status}, fmt.Errorf("wait for CI webhook on %s: %w", shortCISHA(req.SHA), waitErr)
		}

		nextStatus, statusErr := req.Provider.GetCIStatus(ctx, req.Repo, req.SHA)
		if statusErr != nil {
			status = nextStatus
			lastStatusErr = statusErr
			break
		}
		status = applyCIWebhookFallback(nextStatus, evt)
	}

	return CIWaitResult{Status: status, StatusErr: lastStatusErr}, nil
}

func checkCIWaitBounds(sha string, status forge.CIStatus, elapsed time.Duration, policy CIWaitPolicy) error {
	if elapsed >= policy.MaxWait {
		return fmt.Errorf("%w for %s after %s (last state=%s, summary=%q)",
			ErrCIWaitTimeout, shortCISHA(sha), policy.MaxWait, status.State, strings.TrimSpace(status.Summary))
	}
	if len(status.Jobs) == 0 && status.Summary == "no checks reported" && elapsed >= policy.NoChecksGrace {
		return fmt.Errorf("%w for %s after %s", ErrCINoChecksReported, shortCISHA(sha), policy.NoChecksGrace)
	}
	return nil
}

func applyCIWebhookFallback(status forge.CIStatus, evt forge.CIWebhookEvent) forge.CIStatus {
	evtState := strings.TrimSpace(evt.State)
	if status.State == forge.CIStatePending && len(status.Jobs) == 0 && evtState != "" && !strings.EqualFold(evtState, string(forge.CIStatePending)) {
		status.State = forge.CIState(evtState)
		status.Summary = "reported via webhook: " + evtState
	}
	return status
}

func waitForgeCIEvent(
	ctx hatchet.DurableContext,
	repo, sha string,
	nonDurable bool,
	safetyInterval time.Duration,
) (forge.CIWebhookEvent, error) {
	expr := fmt.Sprintf("input.repo == '%s' && input.sha == '%s' && input.state != 'pending'", repo, sha)
	if waiter, ok := ctx.(ForgeEventWaiter); ok {
		SafeLog(ctx, fmt.Sprintf("[wait:%s] waiting for Hatchet event (%s) with %s safety recheck", forge.CIStatusEventKey, expr, safetyInterval))
		var evt forge.CIWebhookEvent
		if err := waiter.WaitForForgeEvent(forge.CIStatusEventKey, expr, &evt); err != nil {
			return forge.CIWebhookEvent{}, err
		}
		return evt, nil
	}
	if nonDurable {
		// Inside pr-review (post-approval auto-rebase or PR feedback rounds), the parent durable
		// task has already recorded forge:pr-event WaitFor nodes prior to DURABLE_EVICTED. Polling
		// with a plain context-aware timer avoids recording a mismatched durable WaitFor node.
		if err := ctx.Err(); err != nil {
			return forge.CIWebhookEvent{}, err
		}
		SafeLog(ctx, fmt.Sprintf("[wait:%s] polling Forge CI on %s every %s (non-durable PR review mode)", forge.CIStatusEventKey, shortCISHA(sha), safetyInterval))
		timer := time.NewTimer(safetyInterval)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return forge.CIWebhookEvent{}, ctx.Err()
		case <-timer.C:
			return forge.CIWebhookEvent{}, nil
		}
	}
	SafeLog(ctx, fmt.Sprintf("[wait:%s] waiting for Hatchet event (%s) with %s safety recheck", forge.CIStatusEventKey, expr, safetyInterval))
	res, err := ctx.WaitFor(hatchet.OrCondition(
		hatchet.UserEventCondition(forge.CIStatusEventKey, expr),
		hatchet.SleepCondition(safetyInterval),
	))
	if err != nil {
		return forge.CIWebhookEvent{}, err
	}
	var evt forge.CIWebhookEvent
	for _, key := range res.Keys() {
		if unmarshalErr := res.Unmarshal(key, &evt); unmarshalErr == nil && evt.State != "" {
			return evt, nil
		}
	}
	return evt, nil
}

func shortCISHA(sha string) string {
	s := strings.TrimSpace(sha)
	if len(s) > 8 {
		return s[:8]
	}
	return s
}
