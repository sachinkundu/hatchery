package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"hatchery/internal/feedback"
	"hatchery/internal/linear"
)

const maxFeedbackWebhookBodyBytes = 2 << 20 // 2 MiB

var supportedFeedbackSources = []string{feedback.SourceTestFlight, feedback.SourceWebhook}

func (b *bridge) handleFeedbackWebhook(w http.ResponseWriter, r *http.Request) {
	rawSource := strings.TrimSpace(r.PathValue("source"))
	source, ok := canonicalFeedbackSource(rawSource)
	if !ok {
		writeJSON(w, http.StatusNotFound, webhookResponse{
			Status: "error",
			Reason: fmt.Sprintf("unsupported feedback source %q", rawSource),
		})
		return
	}

	rawProject := strings.TrimSpace(r.PathValue("project"))
	canonicalProject, cfg, tracked := b.lookupFeedbackProject(rawProject)
	if !tracked {
		writeJSON(w, http.StatusOK, webhookResponse{
			Status: "ignored",
			Reason: fmt.Sprintf("untracked project %q", rawProject),
		})
		return
	}
	if !cfg.Feedback.Enabled {
		writeJSON(w, http.StatusOK, webhookResponse{
			Status: "ignored",
			Reason: fmt.Sprintf("feedback disabled for project %q", canonicalProject),
		})
		return
	}
	srcCfg, enabled := cfg.Feedback.SourceConfig(source)
	if !enabled {
		writeJSON(w, http.StatusOK, webhookResponse{
			Status: "ignored",
			Reason: fmt.Sprintf("feedback source %q disabled for project %q", source, canonicalProject),
		})
		return
	}

	secret, err := b.resolveFeedbackSecret(srcCfg.WebhookSecretCredential)
	if err != nil {
		log.Printf("feedback webhook secret unavailable (project=%s source=%s cred=%s): %v",
			sanitizeLogValue(canonicalProject), sanitizeLogValue(source), sanitizeLogValue(srcCfg.WebhookSecretCredential), err)
		writeJSON(w, http.StatusServiceUnavailable, webhookResponse{
			Status: "error",
			Reason: "feedback webhook secret unavailable",
		})
		return
	}

	body, status, reason := readFeedbackWebhookBody(w, r)
	if status != 0 {
		writeJSON(w, status, webhookResponse{Status: "error", Reason: reason})
		return
	}

	classified, status, reason := b.verifyAndParseFeedbackWebhook(r, source, canonicalProject, body, secret)
	if status != 0 {
		writeJSON(w, status, webhookResponse{Status: "error", Reason: reason})
		return
	}

	b.dispatchFeedback(r.Context(), w, canonicalProject, source, cfg.EffectiveEnv(), classified)
}

func canonicalFeedbackSource(raw string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if !slices.Contains(supportedFeedbackSources, lower) {
		return "", false
	}
	if lower == feedback.SourceTestFlight {
		return feedback.SourceTestFlight, true
	}
	return feedback.SourceWebhook, true
}

func (b *bridge) lookupFeedbackProject(rawName string) (string, linear.ProjectConfig, bool) {
	trimmed := strings.TrimSpace(rawName)
	if trimmed == "" || len(b.router.Projects) == 0 {
		return "", linear.ProjectConfig{}, false
	}
	for _, key := range slices.Sorted(maps.Keys(b.router.Projects)) {
		cleanKey := strings.TrimSpace(key)
		if strings.EqualFold(cleanKey, trimmed) {
			return cleanKey, b.router.Projects[key], true
		}
	}
	return "", linear.ProjectConfig{}, false
}

func (b *bridge) resolveFeedbackSecret(credName string) ([]byte, error) {
	loader := b.feedbackSecretLoader
	if loader == nil {
		loader = loadFeedbackWebhookSecret
	}
	secret, err := loader(credName)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(secret)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty feedback webhook secret for credential %q", credName)
	}
	return trimmed, nil
}

func loadFeedbackWebhookSecret(credName string) ([]byte, error) {
	clean, err := validateFeedbackCredentialName(credName)
	if err != nil {
		return nil, err
	}
	if credDir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY")); credDir != "" {
		credPath := filepath.Join(credDir, clean)
		data, readErr := os.ReadFile(credPath) //nolint:gosec // path is systemd CREDENTIALS_DIRECTORY + validated credential name
		if readErr == nil {
			if secret := strings.TrimSpace(string(data)); secret != "" {
				return []byte(secret), nil
			}
		} else if !errors.Is(readErr, os.ErrNotExist) {
			return nil, fmt.Errorf("read feedback credential %s: %w", clean, readErr)
		}
	}
	envKey := feedbackSecretEnvKey(clean)
	if secret := strings.TrimSpace(os.Getenv(envKey)); secret != "" {
		return []byte(secret), nil
	}
	return nil, fmt.Errorf("missing feedback webhook secret credential %s (and %s)", clean, envKey)
}

func validateFeedbackCredentialName(credName string) (string, error) {
	clean := strings.TrimSpace(credName)
	if clean == "" {
		return "", errors.New("empty feedback webhook secret credential name")
	}
	if clean == "." || strings.Contains(clean, "..") || strings.ContainsAny(clean, "/\\\x00") {
		return "", fmt.Errorf("invalid feedback webhook secret credential name %q", credName)
	}
	for i, r := range clean {
		if !isFeedbackCredentialRune(r, i == 0) {
			return "", fmt.Errorf("invalid feedback webhook secret credential name %q", credName)
		}
	}
	return clean, nil
}

func isFeedbackCredentialRune(r rune, first bool) bool {
	isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
	if first {
		return isAlphaNum
	}
	return isAlphaNum || r == '.' || r == '_' || r == '-'
}

func feedbackSecretEnvKey(credName string) string {
	replacer := strings.NewReplacer("-", "_", ".", "_")
	return "HATCHERY_FEEDBACK_SECRET_" + strings.ToUpper(replacer.Replace(strings.TrimSpace(credName)))
}

func readFeedbackWebhookBody(w http.ResponseWriter, r *http.Request) ([]byte, int, string) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFeedbackWebhookBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return nil, http.StatusRequestEntityTooLarge, "payload too large"
		}
		return nil, http.StatusBadRequest, "failed to read request body"
	}
	return body, 0, ""
}

func (b *bridge) verifyAndParseFeedbackWebhook(
	r *http.Request,
	source, canonicalProject string,
	body, secret []byte,
) (feedback.ClassifiedWebhook, int, string) {
	nowFn := b.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()

	switch source {
	case feedback.SourceTestFlight:
		sig := r.Header.Get(feedback.AppleSignatureHeader)
		if !feedback.VerifyAppStoreConnectSignature(body, sig, secret) {
			return feedback.ClassifiedWebhook{}, http.StatusUnauthorized, "invalid signature"
		}
		classified, err := feedback.ParseAppStoreConnectWebhook(canonicalProject, body, now)
		if err != nil {
			return feedback.ClassifiedWebhook{}, http.StatusBadRequest, err.Error()
		}
		return classified, 0, ""
	default:
		sig := r.Header.Get(feedback.HatcherySignatureHeader)
		if !feedback.VerifyGenericWebhookSignature(body, sig, secret) {
			return feedback.ClassifiedWebhook{}, http.StatusUnauthorized, "invalid signature"
		}
		classified, err := feedback.ParseGenericWebhook(canonicalProject, body, now)
		if err != nil {
			return feedback.ClassifiedWebhook{}, http.StatusBadRequest, err.Error()
		}
		return classified, 0, ""
	}
}

func (b *bridge) dispatchFeedback(
	ctx context.Context,
	w http.ResponseWriter,
	canonicalProject, source, env string,
	classified feedback.ClassifiedWebhook,
) {
	switch classified.Action {
	case feedback.ActionPing:
		log.Printf("feedback webhook ping ok project=%s source=%s (%s)",
			sanitizeLogValue(canonicalProject), sanitizeLogValue(source), sanitizeLogValue(classified.Reason))
		writeJSON(w, http.StatusOK, webhookResponse{
			Status: "ok",
			Action: feedback.ActionPing,
			Reason: classified.Reason,
		})
	case feedback.ActionIgnore:
		writeJSON(w, http.StatusOK, webhookResponse{
			Status: "ignored",
			Reason: classified.Reason,
		})
	case feedback.ActionTrigger:
		if classified.Trigger == nil {
			writeJSON(w, http.StatusBadRequest, webhookResponse{
				Status: "error",
				Reason: "feedback trigger payload missing",
			})
			return
		}
		b.triggerFeedbackFlow(ctx, w, canonicalProject, source, env, classified)
	default:
		writeJSON(w, http.StatusOK, webhookResponse{
			Status: "ignored",
			Reason: "unknown feedback action",
		})
	}
}

func (b *bridge) triggerFeedbackFlow(
	ctx context.Context,
	w http.ResponseWriter,
	canonicalProject, source, env string,
	classified feedback.ClassifiedWebhook,
) {
	envLabel := normalizeEnvLabel(env)
	disp, err := b.dispatcherForEnv(env)
	if err != nil {
		log.Printf("hatchet dispatcher unavailable (env=%s action=%s project=%s): %v",
			envLabel, feedback.ActionTrigger, sanitizeLogValue(canonicalProject), err)
		writeJSON(w, http.StatusBadGateway, webhookResponse{Status: "error", Reason: err.Error()})
		return
	}
	trig := *classified.Trigger
	if b.tryHoldTriggerForDrain(w, env, feedback.ActionTrigger, heldTrigger{
		Key:      fmt.Sprintf("feedback-flow:%s:%s", strings.ToLower(strings.TrimSpace(canonicalProject)), strings.TrimSpace(trig.SubmissionID)),
		Kind:     heldFeedbackFlow,
		Reason:   classified.Reason,
		Feedback: &trig,
	}) {
		return
	}
	runID, err := disp.TriggerFeedbackFlow(ctx, trig)
	if err != nil {
		log.Printf("hatchet trigger %s (env=%s project=%s source=%s submission=%s) failed: %v",
			feedback.WorkflowName, envLabel, sanitizeLogValue(canonicalProject), sanitizeLogValue(source), sanitizeLogValue(trig.SubmissionID), err)
		writeJSON(w, http.StatusBadGateway, webhookResponse{Status: "error", Reason: "failed to trigger feedback-flow"})
		return
	}
	log.Printf("triggered feedback-flow env=%s run=%s project=%s source=%s submission=%s kind=%s",
		envLabel, sanitizeLogValue(runID), sanitizeLogValue(canonicalProject), sanitizeLogValue(source), sanitizeLogValue(trig.SubmissionID), sanitizeLogValue(trig.Kind))
	writeJSON(w, http.StatusOK, webhookResponse{
		Status: "ok",
		Action: feedback.ActionTrigger,
		RunID:  runID,
		Reason: classified.Reason,
	})
}

func sanitizeLogValue(s string) string {
	return strings.NewReplacer("\r", "_", "\n", "_").Replace(strings.TrimSpace(s))
}
