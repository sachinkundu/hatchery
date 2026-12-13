package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type promoteSnapshot struct {
	State               PromoteState
	Reason              string
	DrainArmedAt        *time.Time
	LastPromotedVersion string
	LastPromotedAt      *time.Time
	LastPromoteError    string
}

type promoteCoordinator struct {
	mu           sync.Mutex
	state        PromoteState
	reason       string
	armedAt      time.Time
	lastVersion  string
	lastAt       time.Time
	lastErr      string
	cancelDrain  context.CancelFunc
	pollInterval time.Duration
	nowFn        func() time.Time
}

func newPromoteCoordinator(pollInterval time.Duration, nowFn func() time.Time) *promoteCoordinator {
	if pollInterval <= 0 {
		pollInterval = defaultSafePointPollPeriod
	}
	return &promoteCoordinator{
		state:        PromoteStateIdle,
		pollInterval: pollInterval,
		nowFn:        nowFn,
	}
}

func (p *promoteCoordinator) now() time.Time {
	if p.nowFn != nil {
		return p.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (p *promoteCoordinator) snapshot() promoteSnapshot {
	if p == nil {
		return promoteSnapshot{State: PromoteStateIdle}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	st := cmp.Or(p.state, PromoteStateIdle)
	out := promoteSnapshot{
		State:               st,
		Reason:              p.reason,
		LastPromotedVersion: p.lastVersion,
		LastPromoteError:    p.lastErr,
	}
	if (st == PromoteStateDraining || st == PromoteStatePromoting) && !p.armedAt.IsZero() {
		ts := p.armedAt.UTC()
		out.DrainArmedAt = &ts
	}
	if !p.lastAt.IsZero() {
		ts := p.lastAt.UTC()
		out.LastPromotedAt = &ts
	}
	return out
}

func (s *cdServer) ensurePromoter() *promoteCoordinator {
	s.initMu.Lock()
	defer s.initMu.Unlock()
	if s.promoter == nil {
		s.promoter = newPromoteCoordinator(s.promotePollInterval, nil)
	}
	return s.promoter
}

func (s *cdServer) computeStagingAhead(stagingVer, prodVer, rolledBackSHA string) bool {
	stgSHA := extractVersionSHA(stagingVer)
	if stgSHA == "" {
		return strings.TrimSpace(stagingVer) != "" && strings.TrimSpace(stagingVer) != strings.TrimSpace(prodVer)
	}
	if rolledBackSHA != "" && stgSHA == rolledBackSHA {
		return false
	}
	prodSHA := extractVersionSHA(prodVer)
	return stgSHA != prodSHA
}

func (s *cdServer) handleSafePoint(w http.ResponseWriter, r *http.Request) {
	if s.safePoint == nil {
		writeError(w, http.StatusServiceUnavailable, "production safe-point inspector is not configured")
		return
	}
	res, err := s.safePoint.Evaluate(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, s.redactOutput(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

type promoteProdWireRequest struct {
	Drain   *bool  `json:"drain,omitempty"`
	Timeout int    `json:"timeout_seconds,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

func (s *cdServer) handlePromoteProd(w http.ResponseWriter, r *http.Request) {
	var wire promoteProdWireRequest
	if err := decodeStrictJSON(w, r, &wire); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
		return
	}
	drain := true
	if wire.Drain != nil {
		drain = *wire.Drain
	}

	stagingVer := readFirstLine(filepath.Join(s.stagingDir, "VERSION"))
	prodVer := readFirstLine(filepath.Join(s.prodDir, "VERSION"))
	rolledBack := readFirstLine(filepath.Join(s.stagingDir, ".rolled-back-sha"))
	if strings.TrimSpace(stagingVer) == "" {
		writeError(w, http.StatusConflict, "staging VERSION is missing; deploy staging before promoting")
		return
	}
	if rolledBack != "" && versionHasSHA(stagingVer, rolledBack) {
		writeError(w, http.StatusConflict, fmt.Sprintf("staging is pinned to rolled-back SHA %s", rolledBack))
		return
	}
	if !s.computeStagingAhead(stagingVer, prodVer, rolledBack) {
		writeJSON(w, http.StatusOK, promoteProdResponse{
			Status:          "ok",
			State:           PromoteStateIdle,
			AlreadyPromoted: true,
			StagingVersion:  stagingVer,
			ProdVersion:     prodVer,
			Reason:          "Production already matches Staging",
		})
		return
	}
	if s.safePoint == nil {
		writeError(w, http.StatusServiceUnavailable, "production safe-point inspector is not configured")
		return
	}

	if !drain {
		s.handleImmediatePromote(w, r, stagingVer)
		return
	}
	s.startArmedDrainPromotion(r.Context(), w, stagingVer, prodVer, wire.Reason, wire.Timeout)
}

func (s *cdServer) handleImmediatePromote(w http.ResponseWriter, r *http.Request, stagingVer string) {
	res, err := s.safePoint.Evaluate(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, s.redactOutput(err.Error()))
		return
	}
	if !res.Safe {
		writeError(w, http.StatusConflict, cmp.Or(res.Reason, "Production is not at a safe point"))
		return
	}
	newVer, promErr := s.executePromotionSwap(context.WithoutCancel(r.Context()))
	if promErr != nil {
		writeError(w, http.StatusInternalServerError, promErr.Error())
		return
	}
	writeJSON(w, http.StatusOK, promoteProdResponse{
		Status:         "ok",
		State:          PromoteStateIdle,
		StagingVersion: stagingVer,
		ProdVersion:    newVer,
		Reason:         "Promoted Production at safe point (" + res.Kind + ")",
	})
}

func (s *cdServer) startArmedDrainPromotion(
	reqCtx context.Context,
	w http.ResponseWriter,
	stagingVer, prodVer, rawReason string,
	timeoutSec int,
) {
	coord := s.ensurePromoter()
	coord.mu.Lock()
	if coord.state == PromoteStateDraining || coord.state == PromoteStatePromoting {
		curState := coord.state
		curReason := coord.reason
		coord.mu.Unlock()
		writeJSON(w, http.StatusOK, promoteProdResponse{
			Status:         "ok",
			State:          curState,
			StagingVersion: stagingVer,
			ProdVersion:    prodVer,
			Reason:         curReason,
		})
		return
	}

	shortSHA := shortVersionLabel(stagingVer)
	armReason := cmp.Or(strings.TrimSpace(rawReason), "Draining to promote "+shortSHA+" to Production")
	if s.linearDrain != nil {
		if err := s.linearDrain.ArmDrain(reqCtx, armReason); err != nil {
			coord.mu.Unlock()
			writeError(w, http.StatusBadGateway, s.redactOutput(fmt.Sprintf("arm production drain: %v", err)))
			return
		}
	}

	detachedCtx := context.WithoutCancel(reqCtx)
	var bgCtx context.Context
	var cancel context.CancelFunc
	if timeoutSec > 0 {
		bgCtx, cancel = context.WithTimeout(detachedCtx, time.Duration(timeoutSec)*time.Second)
	} else {
		bgCtx, cancel = context.WithCancel(detachedCtx)
	}

	coord.state = PromoteStateDraining
	coord.reason = armReason
	coord.armedAt = coord.now()
	coord.lastErr = ""
	coord.cancelDrain = cancel
	coord.mu.Unlock()

	go s.runDrainPromotionLoop(bgCtx, cancel, coord, shortSHA)

	snap := coord.snapshot()
	writeJSON(w, http.StatusOK, promoteProdResponse{
		Status:         "ok",
		State:          snap.State,
		StagingVersion: stagingVer,
		ProdVersion:    prodVer,
		Reason:         snap.Reason,
	})
}

func (s *cdServer) runDrainPromotionLoop(
	ctx context.Context,
	cancel context.CancelFunc,
	coord *promoteCoordinator,
	shortSHA string,
) {
	defer cancel()

	for {
		res, err := s.safePoint.Evaluate(ctx)
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return
			}
			s.updateDrainReason(coord, "Safe-point check error: "+s.redactOutput(err.Error()))
		case res.Safe:
			if !s.transitionDrainToPromoting(coord, "Promoting "+shortSHA+" ("+res.Kind+")") {
				return
			}
			newVer, promErr := s.executePromotionSwap(context.WithoutCancel(ctx))
			s.releaseLinearDrainWithRetry()
			s.finishPromotionAttempt(coord, newVer, promErr)
			return
		default:
			s.updateDrainReason(coord, cmp.Or(res.Reason, "Waiting for safe point"))
		}

		timer := time.NewTimer(coord.pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				s.releaseLinearDrainWithRetry()
				s.finishPromotionAttempt(coord, "", errors.New("timed out waiting for Production safe point"))
			}
			return
		case <-timer.C:
		}
	}
}

func (s *cdServer) updateDrainReason(coord *promoteCoordinator, reason string) {
	coord.mu.Lock()
	defer coord.mu.Unlock()
	if coord.state == PromoteStateDraining {
		coord.reason = reason
	}
}

func (s *cdServer) transitionDrainToPromoting(coord *promoteCoordinator, reason string) bool {
	coord.mu.Lock()
	defer coord.mu.Unlock()
	if coord.state != PromoteStateDraining {
		return false
	}
	coord.state = PromoteStatePromoting
	coord.reason = reason
	coord.cancelDrain = nil
	return true
}

func (s *cdServer) finishPromotionAttempt(coord *promoteCoordinator, promotedVer string, promErr error) {
	coord.mu.Lock()
	defer coord.mu.Unlock()
	coord.cancelDrain = nil
	if promErr != nil {
		coord.state = PromoteStateFailed
		coord.lastErr = promErr.Error()
		coord.reason = promErr.Error()
		log.Printf("hatchery-cd: production promotion failed: %v", promErr)
		return
	}
	coord.state = PromoteStateIdle
	coord.reason = ""
	coord.lastErr = ""
	coord.lastVersion = promotedVer
	coord.lastAt = coord.now()
	log.Printf("hatchery-cd: promoted Production to %s", promotedVer)
}

func (s *cdServer) executePromotionSwap(ctx context.Context) (string, error) {
	s.deployMu.Lock()
	defer s.deployMu.Unlock()

	script := strings.TrimSpace(s.promoteScript)
	if script == "" {
		script = filepath.Join(s.srcDir, "deploy", "promote-prod.sh")
	}
	scriptCtx, cancel := context.WithTimeout(ctx, promoteScriptTimeout)
	defer cancel()

	out, err := s.execRunner().Run(scriptCtx, script, "--at-safe-point")
	if err != nil {
		return "", errors.New(s.formatCommandError("promote-prod", err, out))
	}
	return readFirstLine(filepath.Join(s.prodDir, "VERSION")), nil
}

func (s *cdServer) releaseLinearDrainWithRetry() {
	if s.linearDrain == nil {
		return
	}
	for attempt := range 5 {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		err := s.linearDrain.ReleaseDrain(ctx)
		cancel()
		if err == nil {
			return
		}
		log.Printf("hatchery-cd: release linear drain attempt %d failed: %v", attempt+1, err)
		time.Sleep(400 * time.Millisecond)
	}
}

func (s *cdServer) handleCancelPromote(w http.ResponseWriter, r *http.Request) {
	coord := s.ensurePromoter()
	coord.mu.Lock()
	if coord.state == PromoteStatePromoting {
		coord.mu.Unlock()
		writeError(w, http.StatusConflict, "atomic promotion swap is already in progress and cannot be cancelled")
		return
	}
	cancel := coord.cancelDrain
	coord.cancelDrain = nil
	coord.state = PromoteStateIdle
	coord.reason = ""
	coord.lastErr = ""
	coord.armedAt = time.Time{}
	coord.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if s.linearDrain != nil {
		if err := s.linearDrain.ReleaseDrain(r.Context()); err != nil {
			log.Printf("hatchery-cd: release linear drain on cancel warning: %v", err)
		}
	}
	writeJSON(w, http.StatusOK, promoteProdResponse{
		Status:         "ok",
		State:          PromoteStateIdle,
		StagingVersion: readFirstLine(filepath.Join(s.stagingDir, "VERSION")),
		ProdVersion:    readFirstLine(filepath.Join(s.prodDir, "VERSION")),
		Reason:         "Promotion drain cancelled",
	})
}

func shortVersionLabel(version string) string {
	sha := extractVersionSHA(version)
	if len(sha) >= 7 {
		return sha[:7]
	}
	trimmed := strings.TrimSpace(version)
	if len(trimmed) > 12 {
		return trimmed[:12]
	}
	return cmp.Or(trimmed, "staging")
}
