package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"hatchery/internal/forge"
	"hatchery/internal/microvm"
)

const (
	defaultSockPath       = "/run/hatchery-cd.sock"
	defaultForgejoURL     = "http://127.0.0.1:8098"
	defaultCDRepo         = "sachin/hatchery"
	defaultSrcDir         = "/opt/hatchery/src"
	defaultStagingDir     = "/opt/hatchery-staging"
	defaultStagingPrevDir = "/opt/hatchery-staging-prev"
	defaultProdDir        = "/opt/hatchery"

	maxRequestBodyBytes   = 64 << 10
	maxErrorOutputBytes   = 1024
	deployWriteDeadline   = 35 * time.Minute
	syncWriteDeadline     = 12 * time.Minute
	rollbackWriteDeadline = 6 * time.Minute
	deployScriptTimeout   = 10 * time.Minute
	rollbackScriptTimeout = 5 * time.Minute
	cmdKillWaitDelay      = 5 * time.Second

	defaultCIPollInterval = 10 * time.Second
	defaultCIWaitTimeout  = 20 * time.Minute
	defaultCIGracePeriod  = 90 * time.Second
)

var hexSHARegexp = regexp.MustCompile("^[0-9a-f]{40}$")

type ciChecker interface {
	GetCIStatus(ctx context.Context, repo, sha string) (forge.CIStatus, error)
	WaitForCI(ctx context.Context, repo, sha string, opts forge.WaitCIOptions) (forge.CIStatus, error)
}

type cmdRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

type execCmdRunner struct {
	env           []string
	killWaitDelay time.Duration
}

func (r execCmdRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd := exec.Command(name, args...) //nolint:gosec // operator-configured git and deploy scripts
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if len(r.env) > 0 {
		cmd.Env = r.env
	}
	var out syncBuffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	if err := cmd.Start(); err != nil {
		return nil, err
	}

	waitDelay := r.killWaitDelay
	if waitDelay <= 0 {
		waitDelay = cmdKillWaitDelay
	}
	pgid := cmd.Process.Pid
	waitDone := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-waitDone:
			return
		case <-ctx.Done():
			_ = syscall.Kill(-pgid, syscall.SIGTERM)
			timer := time.NewTimer(waitDelay)
			defer timer.Stop()
			select {
			case <-waitDone:
				return
			case <-timer.C:
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
		}
	}()

	err := cmd.Wait()
	close(waitDone)
	<-watcherDone

	if err != nil {
		return out.Bytes(), err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return out.Bytes(), ctxErr
	}
	return out.Bytes(), nil
}

type cdServer struct {
	repo                string
	srcDir              string
	stagingDir          string
	stagingPrevDir      string
	prodDir             string
	deployScript        string
	uiDeployScript      string
	rollbackScript      string
	promoteScript       string
	ci                  ciChecker
	runner              cmdRunner
	safePoint           safePointEvaluator
	linearDrain         linearDrainClient
	promotePollInterval time.Duration
	waitCIOpts          forge.WaitCIOptions
	secrets             []string

	initMu   sync.Mutex
	promoter *promoteCoordinator
	deployMu sync.Mutex
}

type statusResponse struct {
	Status              string       `json:"status"`
	StagingVersion      string       `json:"staging_version"`
	StagingPrevVersion  string       `json:"staging_prev_version"`
	RolledBackSHA       string       `json:"rolled_back_sha"`
	ProdVersion         string       `json:"prod_version"`
	StagingAhead        bool         `json:"staging_ahead"`
	PromoteState        PromoteState `json:"promote_state,omitempty"`
	PromoteReason       string       `json:"promote_reason,omitempty"`
	DrainArmedAt        *time.Time   `json:"drain_armed_at,omitempty"`
	HeldTriggersCount   int          `json:"held_triggers_count"`
	LastPromotedVersion string       `json:"last_promoted_version,omitempty"`
	LastPromotedAt      *time.Time   `json:"last_promoted_at,omitempty"`
	LastPromoteError    string       `json:"last_promote_error,omitempty"`
}

type deployStagingRequest struct {
	MinSHA string `json:"min_sha"`
	Force  bool   `json:"force"`
}

type deployStagingResponse struct {
	Status          string `json:"status"`
	SHA             string `json:"sha"`
	Version         string `json:"version"`
	AlreadyDeployed bool   `json:"already_deployed"`
	SkippedDocsOnly bool   `json:"skipped_docs_only,omitempty"`
}

type syncMainResponse struct {
	Status    string `json:"status"`
	Action    string `json:"action"`
	Reason    string `json:"reason,omitempty"`
	SHA       string `json:"sha,omitempty"`
	Version   string `json:"version,omitempty"`
	UIVersion string `json:"ui_version,omitempty"`
}

type rollbackStagingResponse struct {
	Status        string `json:"status"`
	Version       string `json:"version"`
	RolledBackSHA string `json:"rolled_back_sha"`
}

type errorResponse struct {
	Status string `json:"status"`
	Error  string `json:"error"`
}

func (s *cdServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", s.handleStatus)
	mux.HandleFunc("GET /safe-point", s.handleSafePoint)
	mux.HandleFunc("POST /deploy-staging", s.handleDeployStaging)
	mux.HandleFunc("POST /sync-main", s.handleSyncMain)
	mux.HandleFunc("POST /rollback-staging", s.handleRollbackStaging)
	mux.HandleFunc("POST /promote-prod", s.handlePromoteProd)
	mux.HandleFunc("POST /cancel-promote", s.handleCancelPromote)
	return mux
}

func (s *cdServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	stagingVer := readFirstLine(filepath.Join(s.stagingDir, "VERSION"))
	stagingPrevVer := readFirstLine(filepath.Join(s.stagingPrevDir, "VERSION"))
	rolledBack := readFirstLine(filepath.Join(s.stagingDir, ".rolled-back-sha"))
	prodVer := readFirstLine(filepath.Join(s.prodDir, "VERSION"))

	snap := s.ensurePromoter().snapshot()
	heldCount := s.mergeLinearDrainSnapshot(r.Context(), &snap)

	writeJSON(w, http.StatusOK, statusResponse{
		Status:              "ok",
		StagingVersion:      stagingVer,
		StagingPrevVersion:  stagingPrevVer,
		RolledBackSHA:       rolledBack,
		ProdVersion:         prodVer,
		StagingAhead:        s.computeStagingAhead(stagingVer, prodVer, rolledBack),
		PromoteState:        snap.State,
		PromoteReason:       snap.Reason,
		DrainArmedAt:        snap.DrainArmedAt,
		HeldTriggersCount:   heldCount,
		LastPromotedVersion: snap.LastPromotedVersion,
		LastPromotedAt:      snap.LastPromotedAt,
		LastPromoteError:    snap.LastPromoteError,
	})
}

func (s *cdServer) mergeLinearDrainSnapshot(parentCtx context.Context, snap *promoteSnapshot) int {
	if s.linearDrain == nil || snap == nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(parentCtx, 1500*time.Millisecond)
	defer cancel()
	linSt, ok := s.linearDrain.GetDrainStatus(ctx)
	if !ok {
		return 0
	}
	if snap.State == PromoteStateIdle && linSt.Draining {
		snap.State = PromoteStateDraining
		snap.Reason = cmp.Or(strings.TrimSpace(linSt.Reason), "CLI production drain active")
	}
	return linSt.HeldCount
}

func (s *cdServer) handleDeployStaging(w http.ResponseWriter, r *http.Request) {
	var req deployStagingRequest
	if err := decodeStrictJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
		return
	}
	if req.MinSHA != "" && !hexSHARegexp.MatchString(req.MinSHA) {
		writeError(w, http.StatusBadRequest, "min_sha must be a 40-character lowercase hex SHA")
		return
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(deployWriteDeadline))

	s.deployMu.Lock()
	defer s.deployMu.Unlock()
	_ = rc.SetWriteDeadline(time.Now().Add(deployWriteDeadline))

	mainSHA, statusCode, errMsg := s.prepareDeployStaging(r.Context(), req)
	if statusCode != 0 {
		writeError(w, statusCode, errMsg)
		return
	}

	curVer := readFirstLine(filepath.Join(s.stagingDir, "VERSION"))
	docsOnly := s.isDocsOnlyCommit(r.Context(), curVer, mainSHA)
	if docsOnly && !req.Force {
		log.Printf("skipped docs-only staging deploy sha=%s (staging already running %s)", mainSHA, extractVersionSHA(curVer))
		writeJSON(w, http.StatusOK, deployStagingResponse{
			Status:          "ok",
			SHA:             mainSHA,
			Version:         curVer,
			AlreadyDeployed: true,
			SkippedDocsOnly: true,
		})
		return
	}

	if !docsOnly {
		if msg, ok := s.waitForDeployCI(r.Context(), mainSHA); !ok {
			writeError(w, http.StatusBadGateway, msg)
			return
		}
	}

	if !req.Force && versionHasSHA(curVer, mainSHA) {
		writeJSON(w, http.StatusOK, deployStagingResponse{
			Status:          "ok",
			SHA:             mainSHA,
			Version:         curVer,
			AlreadyDeployed: true,
		})
		return
	}

	newVer, err := s.runDeployScript(r.Context(), mainSHA, req.Force)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	log.Printf("deployed staging sha=%s version=%q force=%t", mainSHA, newVer, req.Force)
	writeJSON(w, http.StatusOK, deployStagingResponse{
		Status:          "ok",
		SHA:             mainSHA,
		Version:         newVer,
		AlreadyDeployed: false,
	})
}

func (s *cdServer) handleSyncMain(w http.ResponseWriter, r *http.Request) {
	var req struct{}
	if err := decodeStrictJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
		return
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(syncWriteDeadline))

	if !s.deployMu.TryLock() {
		writeJSON(w, http.StatusOK, syncMainResponse{
			Status: "ok",
			Action: "noop",
			Reason: "deploy_in_progress",
		})
		return
	}
	defer s.deployMu.Unlock()
	_ = rc.SetWriteDeadline(time.Now().Add(syncWriteDeadline))

	if s.ci == nil {
		writeError(w, http.StatusBadGateway, "Forgejo CI checker is not configured")
		return
	}

	mainSHA, err := s.fetchMainSHA(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	curVer := readFirstLine(filepath.Join(s.stagingDir, "VERSION"))
	if versionHasSHA(curVer, mainSHA) {
		s.handleSyncMainAlreadyDeployed(r.Context(), w, mainSHA, curVer)
		return
	}

	if readFirstLine(filepath.Join(s.stagingDir, ".rolled-back-sha")) == mainSHA {
		writeJSON(w, http.StatusOK, syncMainResponse{
			Status: "ok",
			Action: "noop",
			Reason: "pinned_rollback",
			SHA:    mainSHA,
		})
		return
	}

	if curSHA := extractVersionSHA(curVer); curSHA != "" && s.isDocsOnlySince(r.Context(), curSHA, mainSHA) {
		log.Printf("sync-main skipped docs-only sha=%s (staging already running %s)", mainSHA, curSHA)
		writeJSON(w, http.StatusOK, syncMainResponse{
			Status:  "ok",
			Action:  "noop",
			Reason:  "docs_only",
			SHA:     mainSHA,
			Version: curVer,
		})
		return
	}

	ciStatus, err := s.ci.GetCIStatus(r.Context(), s.repo, mainSHA)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("check Forgejo CI on %s: %v", mainSHA, err))
		return
	}

	s.applySyncMainCI(r.Context(), w, mainSHA, ciStatus)
}

func (s *cdServer) handleSyncMainAlreadyDeployed(ctx context.Context, w http.ResponseWriter, mainSHA, curVer string) {
	if s.uiNeedsDeploy(mainSHA) {
		ciStatus, err := s.ci.GetCIStatus(ctx, s.repo, mainSHA)
		if err != nil {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("check Forgejo CI on %s: %v", mainSHA, err))
			return
		}
		if ciStatus.State == forge.CIStateSuccess {
			uiVer, err := s.syncUIIfNeeded(ctx, mainSHA)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			log.Printf("sync-main deployed hatchery-ui sha=%s version=%q", mainSHA, uiVer)
			writeJSON(w, http.StatusOK, syncMainResponse{
				Status:    "ok",
				Action:    "deployed_ui",
				SHA:       mainSHA,
				Version:   curVer,
				UIVersion: uiVer,
			})
			return
		}
	}
	writeJSON(w, http.StatusOK, syncMainResponse{
		Status: "ok",
		Action: "noop",
		Reason: "already_deployed",
		SHA:    mainSHA,
	})
}

func (s *cdServer) applySyncMainCI(ctx context.Context, w http.ResponseWriter, mainSHA string, ciStatus forge.CIStatus) {
	switch ciStatus.State {
	case forge.CIStatePending:
		writeJSON(w, http.StatusOK, syncMainResponse{
			Status: "ok",
			Action: "pending_ci",
			SHA:    mainSHA,
		})
	case forge.CIStateSuccess:
		newVer, err := s.runDeployScript(ctx, mainSHA, false)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		log.Printf("sync-main deployed staging sha=%s version=%q", mainSHA, newVer)
		uiVer, uiErr := s.syncUIIfNeeded(ctx, mainSHA)
		if uiErr != nil {
			writeError(w, http.StatusInternalServerError, uiErr.Error())
			return
		}
		if uiVer != "" {
			log.Printf("sync-main deployed hatchery-ui sha=%s version=%q", mainSHA, uiVer)
		}
		writeJSON(w, http.StatusOK, syncMainResponse{
			Status:    "ok",
			Action:    "deployed",
			SHA:       mainSHA,
			Version:   newVer,
			UIVersion: uiVer,
		})
	default:
		writeJSON(w, http.StatusOK, syncMainResponse{
			Status: "ok",
			Action: "skipped_failed_ci",
			SHA:    mainSHA,
		})
	}
}

func (s *cdServer) handleRollbackStaging(w http.ResponseWriter, r *http.Request) {
	var req struct{}
	if err := decodeStrictJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
		return
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(rollbackWriteDeadline))

	s.deployMu.Lock()
	defer s.deployMu.Unlock()
	_ = rc.SetWriteDeadline(time.Now().Add(rollbackWriteDeadline))

	// Detach from HTTP request cancellation once we commit to executing the script so a
	// short-lived caller (such as a webhook nudge) cannot kill a staging rollback mid-swap.
	scriptCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), rollbackScriptTimeout)
	defer cancel()

	out, err := s.execRunner().Run(scriptCtx, s.rollbackScript)
	if err != nil {
		writeError(w, http.StatusInternalServerError, s.formatCommandError("rollback-staging", err, out))
		return
	}

	restoredVer := readFirstLine(filepath.Join(s.stagingDir, "VERSION"))
	rolledBackSHA := readFirstLine(filepath.Join(s.stagingDir, ".rolled-back-sha"))
	log.Printf("rolled back staging version=%q rolled_back_sha=%s", restoredVer, rolledBackSHA)
	writeJSON(w, http.StatusOK, rollbackStagingResponse{
		Status:        "ok",
		Version:       restoredVer,
		RolledBackSHA: rolledBackSHA,
	})
}

func (s *cdServer) execRunner() cmdRunner {
	if s.runner != nil {
		return s.runner
	}
	return execCmdRunner{}
}

func (s *cdServer) prepareDeployStaging(ctx context.Context, req deployStagingRequest) (string, int, string) {
	if s.ci == nil {
		return "", http.StatusBadGateway, "Forgejo CI checker is not configured"
	}
	mainSHA, err := s.fetchMainSHA(ctx)
	if err != nil {
		return "", http.StatusBadGateway, err.Error()
	}
	if req.MinSHA != "" {
		if err := s.verifyAncestor(ctx, req.MinSHA, mainSHA); err != nil {
			return "", http.StatusConflict, err.Error()
		}
	}
	if !req.Force && readFirstLine(filepath.Join(s.stagingDir, ".rolled-back-sha")) == mainSHA {
		return "", http.StatusConflict, fmt.Sprintf("refusing to redeploy rolled-back commit %s (pass force=true to override)", mainSHA)
	}
	return mainSHA, 0, ""
}

func (s *cdServer) isDocsOnlyCommit(ctx context.Context, curVer, mainSHA string) bool {
	curSHA := extractVersionSHA(curVer)
	return curSHA != "" && curSHA != mainSHA && s.isDocsOnlySince(ctx, curSHA, mainSHA)
}

func (s *cdServer) waitForDeployCI(ctx context.Context, mainSHA string) (string, bool) {
	ciStatus, err := s.ci.WaitForCI(ctx, s.repo, mainSHA, s.effectiveWaitCIOpts())
	if err != nil {
		return fmt.Sprintf("wait for Forgejo CI on %s: %v", mainSHA, err), false
	}
	if ciStatus.State != forge.CIStateSuccess {
		return formatFailedCISummary(mainSHA, ciStatus), false
	}
	return "", true
}

func (s *cdServer) effectiveWaitCIOpts() forge.WaitCIOptions {
	opts := s.waitCIOpts
	if opts.PollInterval <= 0 {
		opts.PollInterval = defaultCIPollInterval
	}
	if opts.Timeout <= 0 {
		opts.Timeout = defaultCIWaitTimeout
	}
	if opts.InitialGracePeriod <= 0 {
		opts.InitialGracePeriod = defaultCIGracePeriod
	}
	return opts
}

func (s *cdServer) fetchMainSHA(ctx context.Context) (string, error) {
	runner := s.execRunner()
	if out, err := runner.Run(ctx, "git", "-C", s.srcDir, "fetch", "--prune", "origin"); err != nil {
		return "", fmt.Errorf("%s", s.formatCommandError("git fetch origin", err, out))
	}
	out, err := runner.Run(ctx, "git", "-C", s.srcDir, "rev-parse", "--verify", "origin/main^{commit}")
	if err != nil {
		return "", fmt.Errorf("%s", s.formatCommandError("resolve origin/main", err, out))
	}
	sha := strings.TrimSpace(string(out))
	if !hexSHARegexp.MatchString(sha) {
		return "", fmt.Errorf("resolve origin/main: unexpected commit SHA %q", sha)
	}
	return sha, nil
}

func (s *cdServer) verifyAncestor(ctx context.Context, minSHA, mainSHA string) error {
	if out, err := s.execRunner().Run(ctx, "git", "-C", s.srcDir, "merge-base", "--is-ancestor", minSHA, mainSHA); err != nil {
		detail := s.redactOutput(trimOutput(out))
		if detail != "" {
			return fmt.Errorf("min_sha %s is not an ancestor of origin/main (%s): %s", minSHA, mainSHA, detail)
		}
		return fmt.Errorf("min_sha %s is not an ancestor of origin/main (%s)", minSHA, mainSHA)
	}
	return nil
}

// isDocsOnlySince reports whether headSHA is a descendant of baseSHA and every
// changed path between baseSHA and headSHA matches the non-runtime Markdown or
// OpenSpec paths ignored by .forgejo/workflows/ci.yml (**/*.md, openspec/**).
// Any git error, non-ancestor history, empty diff, or runtime path fails closed
// (returns false) so CI and binary deployment are never skipped unsafely.
func (s *cdServer) isDocsOnlySince(ctx context.Context, baseSHA, headSHA string) bool {
	if !hexSHARegexp.MatchString(baseSHA) || !hexSHARegexp.MatchString(headSHA) || baseSHA == headSHA {
		return false
	}
	runner := s.execRunner()
	if _, err := runner.Run(ctx, "git", "-C", s.srcDir, "merge-base", "--is-ancestor", baseSHA, headSHA); err != nil {
		return false
	}
	out, err := runner.Run(ctx, "git", "-C", s.srcDir, "diff", "--name-only", baseSHA+".."+headSHA)
	if err != nil {
		return false
	}
	return allDocsOnlyPaths(string(out))
}

func allDocsOnlyPaths(diffOutput string) bool {
	var count int
	for line := range strings.SplitSeq(diffOutput, "\n") {
		p := strings.TrimSpace(line)
		if p == "" {
			continue
		}
		count++
		if !isDocsOnlyPath(p) {
			return false
		}
	}
	return count > 0
}

func isDocsOnlyPath(path string) bool {
	p := strings.TrimPrefix(strings.TrimSpace(path), "./")
	if p == "" {
		return false
	}
	return strings.HasSuffix(p, ".md") || strings.HasPrefix(p, "openspec/")
}

func extractVersionSHA(version string) string {
	sha, _, _ := strings.Cut(strings.TrimSpace(version), " ")
	if !hexSHARegexp.MatchString(sha) {
		return ""
	}
	return sha
}

func (s *cdServer) runDeployScript(ctx context.Context, mainSHA string, force bool) (string, error) {
	args := []string{"--ref", mainSHA}
	if force {
		args = append(args, "--force")
	}
	// Detach from HTTP request cancellation once CI is verified so caller disconnects or
	// short nudge timeouts cannot kill deploy-staging.sh mid-build or leave flock orphaned.
	scriptCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deployScriptTimeout)
	defer cancel()

	out, err := s.execRunner().Run(scriptCtx, s.deployScript, args...)
	if err != nil {
		return "", fmt.Errorf("%s", s.formatCommandError("deploy-staging", err, out))
	}
	return readFirstLine(filepath.Join(s.stagingDir, "VERSION")), nil
}

func (s *cdServer) uiNeedsDeploy(mainSHA string) bool {
	if strings.TrimSpace(s.uiDeployScript) == "" || mainSHA == "" {
		return false
	}
	curUIVer := readFirstLine(filepath.Join(s.prodDir, "UI_VERSION"))
	return !versionHasSHA(curUIVer, mainSHA)
}

func (s *cdServer) syncUIIfNeeded(ctx context.Context, mainSHA string) (string, error) {
	if !s.uiNeedsDeploy(mainSHA) {
		return readFirstLine(filepath.Join(s.prodDir, "UI_VERSION")), nil
	}
	scriptCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deployScriptTimeout)
	defer cancel()

	out, err := s.execRunner().Run(scriptCtx, s.uiDeployScript, "--ref", mainSHA)
	if err != nil {
		return "", fmt.Errorf("%s", s.formatCommandError("deploy-ui", err, out))
	}
	return readFirstLine(filepath.Join(s.prodDir, "UI_VERSION")), nil
}

func (s *cdServer) formatCommandError(action string, err error, out []byte) string {
	detail := s.redactOutput(trimOutput(out))
	if detail != "" {
		return fmt.Sprintf("%s failed: %v (%s)", action, err, detail)
	}
	return fmt.Sprintf("%s failed: %v", action, err)
}

func (s *cdServer) redactOutput(text string) string {
	if len(s.secrets) == 0 || text == "" {
		return text
	}
	return microvm.RedactString(text, s.secrets)
}

func versionHasSHA(version, sha string) bool {
	return sha != "" && strings.HasPrefix(version, sha+" ")
}

func readFirstLine(path string) string {
	data, err := os.ReadFile(path) //nolint:gosec // operator-configured staging/prod metadata files
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(data), "\n")
	return strings.TrimSpace(line)
}

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

func formatFailedCISummary(sha string, status forge.CIStatus) string {
	summary := strings.TrimSpace(status.Summary)
	if summary != "" {
		return fmt.Sprintf("Forgejo CI on %s did not succeed (state=%s: %s)", sha, status.State, summary)
	}
	return fmt.Sprintf("Forgejo CI on %s did not succeed (state=%s)", sha, status.State)
}

func trimOutput(out []byte) string {
	trimmed := strings.TrimSpace(string(out))
	if len(trimmed) > maxErrorOutputBytes {
		return trimmed[len(trimmed)-maxErrorOutputBytes:]
	}
	return trimmed
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorResponse{
		Status: "error",
		Error:  msg,
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
