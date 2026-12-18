package forge

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func signWebhook(body, secret []byte) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestVerifyWebhookSignature(t *testing.T) {
	body := []byte(`{"action":"created"}`)
	secret := []byte("top-secret")
	sig := signWebhook(body, secret)

	if !VerifyWebhookSignature(body, sig, secret) {
		t.Fatal("expected valid raw hex signature to pass")
	}
	if !VerifyWebhookSignature(body, "sha256="+sig, secret) {
		t.Fatal("expected valid sha256= prefixed signature to pass")
	}
	if VerifyWebhookSignature(body, "deadbeef", secret) {
		t.Fatal("expected invalid signature to fail")
	}
	if VerifyWebhookSignature(body, sig, nil) {
		t.Fatal("expected empty secret to fail closed")
	}
}

func TestClassifyForgejoWebhook(t *testing.T) {
	cases := []struct {
		name      string
		event     string
		body      string
		botUser   string
		wantKind  WebhookActionKind
		wantState string
		wantPR    int
		wantAct   string
	}{
		{
			name:      "commit status success",
			event:     "status",
			body:      `{"sha":"abc1234567","state":"success","repository":{"full_name":"sachin/hatchery-test"}}`,
			wantKind:  WebhookActionCIStatus,
			wantState: "success",
		},
		{
			name:      "workflow_run failure",
			event:     "workflow_run",
			body:      `{"repository":{"full_name":"sachin/hatchery-test"},"workflow_run":{"head_sha":"def9876543","conclusion":"failure"}}`,
			wantKind:  WebhookActionCIStatus,
			wantState: "failure",
		},
		{
			name:      "forgejo action_run_failure",
			event:     "action_run_failure",
			body:      `{"repository":{"full_name":"sachin/hatchery-test"},"run":{"commit_sha":"fed1234567","status":"failure"}}`,
			wantKind:  WebhookActionCIStatus,
			wantState: "failure",
		},
		{
			name:      "forgejo action_run_success",
			event:     "action_run_success",
			body:      `{"repository":{"full_name":"sachin/hatchery-test"},"run":{"commit_sha":"fed1234567"}}`,
			wantKind:  WebhookActionCIStatus,
			wantState: "success",
		},
		{
			name:     "pull_request_review_approved",
			event:    "pull_request_review_approved",
			body:     `{"repository":{"full_name":"sachin/hatchery-test"},"sender":{"login":"sachin"},"pull_request":{"number":12}}`,
			botUser:  "hatchery-bot",
			wantKind: WebhookActionPREvent,
			wantPR:   12,
			wantAct:  "approved",
		},
		{
			name:     "pull_request_approved",
			event:    "pull_request_approved",
			body:     `{"repository":{"full_name":"sachin/hatchery-test"},"sender":{"login":"sachin"},"pull_request":{"number":12}}`,
			botUser:  "hatchery-bot",
			wantKind: WebhookActionPREvent,
			wantPR:   12,
			wantAct:  "approved",
		},
		{
			name:     "pull_request_rejected",
			event:    "pull_request_rejected",
			body:     `{"repository":{"full_name":"sachin/hatchery-test"},"sender":{"login":"sachin"},"pull_request":{"number":12}}`,
			botUser:  "hatchery-bot",
			wantKind: WebhookActionPREvent,
			wantPR:   12,
			wantAct:  "request_changes",
		},
		{
			name:     "pull_request_comment inline or review",
			event:    "pull_request_comment",
			body:     `{"repository":{"full_name":"sachin/hatchery-test"},"sender":{"login":"sachin"},"pull_request":{"number":12}}`,
			botUser:  "hatchery-bot",
			wantKind: WebhookActionPREvent,
			wantPR:   12,
			wantAct:  "comment",
		},
		{
			name:     "issue_comment on PR",
			event:    "issue_comment",
			body:     `{"action":"created","is_pull":true,"repository":{"full_name":"sachin/hatchery-test"},"sender":{"login":"sachin"},"issue":{"number":12}}`,
			botUser:  "hatchery-bot",
			wantKind: WebhookActionPREvent,
			wantPR:   12,
			wantAct:  "comment",
		},
		{
			name:     "issue_comment from bot ignored",
			event:    "issue_comment",
			body:     `{"action":"created","is_pull":true,"repository":{"full_name":"sachin/hatchery-test"},"sender":{"login":"hatchery-bot"},"issue":{"number":12}}`,
			botUser:  "hatchery-bot",
			wantKind: WebhookActionIgnore,
		},
		{
			name:     "issue_comment on plain issue ignored",
			event:    "issue_comment",
			body:     `{"action":"created","is_pull":false,"repository":{"full_name":"sachin/hatchery-test"},"sender":{"login":"sachin"},"issue":{"number":5}}`,
			botUser:  "hatchery-bot",
			wantKind: WebhookActionIgnore,
		},
		{
			name:     "pull_request merged",
			event:    "pull_request",
			body:     `{"action":"closed","repository":{"full_name":"sachin/hatchery-test"},"sender":{"login":"sachin"},"pull_request":{"number":12,"merged":true}}`,
			wantKind: WebhookActionPREvent,
			wantPR:   12,
			wantAct:  "merged",
		},
		{
			name:     "pull_request closed without merge",
			event:    "pull_request",
			body:     `{"action":"closed","repository":{"full_name":"sachin/hatchery-test"},"sender":{"login":"sachin"},"pull_request":{"number":12,"merged":false}}`,
			wantKind: WebhookActionPREvent,
			wantPR:   12,
			wantAct:  "closed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ClassifyForgejoWebhook(tc.event, []byte(tc.body), tc.botUser)
			if err != nil {
				t.Fatalf("ClassifyForgejoWebhook: %v", err)
			}
			if got.Kind != tc.wantKind {
				t.Fatalf("Kind = %q, want %q (reason=%q)", got.Kind, tc.wantKind, got.Reason)
			}
			if tc.wantKind == WebhookActionCIStatus {
				if got.CIEvent == nil || got.CIEvent.State != tc.wantState {
					t.Fatalf("CIEvent = %+v, want state %q", got.CIEvent, tc.wantState)
				}
			}
			if tc.wantKind == WebhookActionPREvent {
				if got.PREvent == nil || got.PREvent.PRNumber != tc.wantPR || got.PREvent.Action != tc.wantAct {
					t.Fatalf("PREvent = %+v, want pr=%d action=%q", got.PREvent, tc.wantPR, tc.wantAct)
				}
			}
		})
	}
}

func TestClassifyForgejoWebhookDeletedHeadBranchFallsBackToLabel(t *testing.T) {
	body := `{"action":"closed","repository":{"full_name":"sachin/polestr"},"sender":{"login":"sachin"},"pull_request":{"number":67,"merged":true,"head":{"ref":"refs/pull/67/head","label":"hatchery/sac-366-proposal"}}}`
	got, err := ClassifyForgejoWebhook("pull_request", []byte(body), "hatchery-bot")
	if err != nil {
		t.Fatalf("ClassifyForgejoWebhook: %v", err)
	}
	if got.Kind != WebhookActionPREvent || got.PREvent == nil {
		t.Fatalf("unexpected classification: %+v", got)
	}
	if got.PREvent.HeadBranch != "hatchery/sac-366-proposal" {
		t.Fatalf("HeadBranch = %q, want hatchery/sac-366-proposal", got.PREvent.HeadBranch)
	}
}
