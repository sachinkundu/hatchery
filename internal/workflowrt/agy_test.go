package workflowrt

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"

	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/packs"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt/flowtest"
)

func iosMobbinDevFlowState() *DevFlowState {
	return &DevFlowState{
		IssueID: "SAC-410",
		Repo:    "sachin/hatchery-ios-test",
		UIDesign: linear.UIDesignConfig{
			Enabled:          true,
			Platform:         linear.UIPlatformIOS,
			Provider:         linear.UIProviderMobbin,
			DesignSystemPath: "docs/design-system.md",
		},
	}
}

func TestRunAgyStep_MobbinCredentialAttachment(t *testing.T) {
	t.Run("attaches CredentialMobbin on propose, design, and pr-feedback for iOS Mobbin projects", func(t *testing.T) {
		for _, stage := range []string{"propose", "design", "pr-feedback"} {
			t.Run(stage, func(t *testing.T) {
				var gotCreds []string
				sb := &flowtest.FakeSandboxRunner{
					RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
						gotCreds = slices.Clone(call.Req.Credentials)
						return microvm.Result{
							ID:     "job-" + stage,
							State:  "completed",
							Stdout: flowtest.MustJSON(t, AgyJSONOutput{Status: "SUCCESS", Response: "ok"}),
						}, nil
					},
				}
				rt := Runtime{Sandbox: sb, Prompts: flowtest.MustTestPrompts(t)}
				st := iosMobbinDevFlowState()

				_, out, err := RunAgyStepWithAuthEscalation(&flowtest.FakeDurableContext{}, rt, DevFlowInput{
					IssueID: "SAC-410",
				}, st, AgyStepSpec{
					Stage:  stage,
					Cycle:  1,
					Model:  "ultra/gemini-4-neon-high",
					Mode:   AgyModeAuto,
					Prompt: "design iOS screen",
				})
				if err != nil || out.Status != "SUCCESS" {
					t.Fatalf("stage %s failed: out=%+v err=%v", stage, out, err)
				}
				if !slices.Contains(gotCreds, microvm.CredentialAgy) || !slices.Contains(gotCreds, microvm.CredentialMobbin) {
					t.Fatalf("stage %s credentials = %v, want both %q and %q", stage, gotCreds, microvm.CredentialAgy, microvm.CredentialMobbin)
				}
			})
		}
	})

	t.Run("omits CredentialMobbin on non-Mobbin stages for iOS Mobbin projects", func(t *testing.T) {
		nonMobbinStages := []string{
			"proposal-review",
			"design-review",
			"specs-tasks",
			"specs-tasks-review",
			"plan-demo",
			"implement",
			"code-review",
			"demo-verify",
			"fix-ci",
			"openspec-archive",
		}
		for _, stage := range nonMobbinStages {
			t.Run(stage, func(t *testing.T) {
				var gotCreds []string
				sb := &flowtest.FakeSandboxRunner{
					RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
						gotCreds = slices.Clone(call.Req.Credentials)
						return microvm.Result{
							ID:     "job-" + stage,
							State:  "completed",
							Stdout: flowtest.MustJSON(t, AgyJSONOutput{Status: "SUCCESS", Response: "ok"}),
						}, nil
					},
				}
				rt := Runtime{Sandbox: sb, Prompts: flowtest.MustTestPrompts(t)}
				st := iosMobbinDevFlowState()

				_, _, err := RunAgyStepWithAuthEscalation(&flowtest.FakeDurableContext{}, rt, DevFlowInput{
					IssueID: "SAC-410",
				}, st, AgyStepSpec{
					Stage:  stage,
					Cycle:  1,
					Model:  "ultra/gemini-4-neon-high",
					Mode:   AgyModeAuto,
					Prompt: "run stage",
				})
				if err != nil {
					t.Fatalf("stage %s failed: %v", stage, err)
				}
				if slices.Contains(gotCreds, microvm.CredentialMobbin) {
					t.Fatalf("stage %s unexpectedly attached CredentialMobbin: %v", stage, gotCreds)
				}
			})
		}
	})

	t.Run("omits CredentialMobbin on non-iOS projects, disabled ui_design, provider=none, nil state, and opencode runner", func(t *testing.T) {
		cases := []struct {
			name  string
			state *DevFlowState
			model string
		}{
			{
				name:  "nil state",
				state: nil,
				model: "ultra/gemini-4-neon-high",
			},
			{
				name:  "ui_design omitted",
				state: &DevFlowState{IssueID: "SAC-410", Repo: "sachin/hatchery-test"},
				model: "ultra/gemini-4-neon-high",
			},
			{
				name: "ui_design disabled on ios",
				state: &DevFlowState{
					IssueID:  "SAC-410",
					Repo:     "sachin/hatchery-ios-test",
					UIDesign: linear.UIDesignConfig{Enabled: false, Platform: linear.UIPlatformIOS, Provider: linear.UIProviderMobbin},
				},
				model: "ultra/gemini-4-neon-high",
			},
			{
				name: "ios with provider none",
				state: &DevFlowState{
					IssueID:  "SAC-410",
					Repo:     "sachin/hatchery-ios-test",
					UIDesign: linear.UIDesignConfig{Enabled: true, Platform: linear.UIPlatformIOS, Provider: linear.UIProviderNone},
				},
				model: "ultra/gemini-4-neon-high",
			},
			{
				name: "non-ios platform",
				state: &DevFlowState{
					IssueID:  "SAC-410",
					Repo:     "sachin/hatchery-web",
					UIDesign: linear.UIDesignConfig{Enabled: false, Platform: "web", Provider: linear.UIProviderNone},
				},
				model: "ultra/gemini-4-neon-high",
			},
			{
				name:  "opencode runner on ios propose",
				state: iosMobbinDevFlowState(),
				model: "melious/glm-5.3",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var gotCreds []string
				sb := &flowtest.FakeSandboxRunner{
					RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
						gotCreds = slices.Clone(call.Req.Credentials)
						stdout := flowtest.MustJSON(t, AgyJSONOutput{Status: "SUCCESS", Response: "ok"})
						if strings.HasPrefix(tc.model, "melious/") {
							stdout = strings.Join([]string{
								`{"type":"step_start","timestamp":1710000000000,"sessionID":"ses_1"}`,
								`{"type":"text","timestamp":1710000001000,"sessionID":"ses_1","part":{"id":"p1","type":"text","text":"ok"}}`,
								`{"type":"step_finish","timestamp":1710000001500,"sessionID":"ses_1","part":{"id":"p2","type":"step-finish","reason":"stop"}}`,
							}, "\n")
						}
						return microvm.Result{ID: "job-1", State: "completed", Stdout: stdout}, nil
					},
				}
				rt := Runtime{Sandbox: sb, Prompts: flowtest.MustTestPrompts(t)}

				_, _, err := RunAgyStepWithAuthEscalation(&flowtest.FakeDurableContext{}, rt, DevFlowInput{
					IssueID: "SAC-410",
				}, tc.state, AgyStepSpec{
					Stage:  "propose",
					Cycle:  1,
					Model:  tc.model,
					Mode:   AgyModeAuto,
					Prompt: "propose",
				})
				if err != nil {
					t.Fatalf("%s failed: %v", tc.name, err)
				}
				if slices.Contains(gotCreds, microvm.CredentialMobbin) {
					t.Fatalf("%s unexpectedly attached CredentialMobbin: %v", tc.name, gotCreds)
				}
			})
		}
	})
}

func TestIsMobbinAuthFailure(t *testing.T) {
	mobbinCreds := []string{microvm.CredentialAgy, microvm.CredentialMobbin}
	agyOnlyCreds := []string{microvm.CredentialAgy}

	mobbin412 := &SandboxHTTPError{
		StatusCode: http.StatusPreconditionFailed,
		Status:     "412 Precondition Failed",
		Message:    "requested sandbox credential is not configured: mobbin-oauth-token",
	}
	agy412 := &SandboxHTTPError{
		StatusCode: http.StatusPreconditionFailed,
		Status:     "412 Precondition Failed",
		Message:    "requested sandbox credential is not configured: agy-oauth-token",
	}

	cases := []struct {
		name   string
		creds  []string
		res    microvm.Result
		stdout string
		stderr string
		parsed AgyJSONOutput
		runErr error
		want   bool
	}{
		{
			name:   "inactive without CredentialMobbin even when response mentions Mobbin MCP",
			creds:  agyOnlyCreds,
			parsed: AgyJSONOutput{Status: "SUCCESS", Response: "Sorry, the Mobbin MCP isn't working right now."},
			stderr: "refresh_token_already_used",
			runErr: mobbin412,
			want:   false,
		},
		{
			name:   "HTTP 412 mentioning mobbin triggers detection",
			creds:  mobbinCreds,
			runErr: mobbin412,
			want:   true,
		},
		{
			name:   "HTTP 412 for agy-oauth-token does not trigger Mobbin detection",
			creds:  mobbinCreds,
			runErr: agy412,
			want:   false,
		},
		{
			name:   "SUCCESS response mentioning Mobbin MCP isn't working",
			creds:  mobbinCreds,
			parsed: AgyJSONOutput{Status: "SUCCESS", Response: "Sorry, the Mobbin MCP isn't working right now. Please reconnect."},
			want:   true,
		},
		{
			name:   "SUCCESS response mentioning Mobbin MCP with curly apostrophe",
			creds:  mobbinCreds,
			parsed: AgyJSONOutput{Status: "SUCCESS", Response: "The Mobbin MCP isn\u2019t connected in this workspace."},
			want:   true,
		},
		{
			name:   "stderr refresh_token_already_used",
			creds:  mobbinCreds,
			stderr: `oauth2 error: {"error":"invalid_grant","error_description":"refresh_token_already_used"}`,
			want:   true,
		},
		{
			name:   "parsed error invalid refresh token",
			creds:  mobbinCreds,
			parsed: AgyJSONOutput{Status: "ERROR", Error: "Invalid Refresh Token: Already Used"},
			want:   true,
		},
		{
			name:   "api.mobbin.com/mcp paired with oauth2 cannot fetch token",
			creds:  mobbinCreds,
			stderr: `Post "https://api.mobbin.com/mcp": oauth2: cannot fetch token: 400 Bad Request`,
			want:   true,
		},
		{
			name:  "api.mobbin.com/mcp paired with 401 unauthorized in res.Error",
			creds: mobbinCreds,
			res:   microvm.Result{Error: "request to https://api.mobbin.com/mcp failed with 401 Unauthorized"},
			want:  true,
		},
		{
			name:   "api.mobbin.com/mcp paired with 403 in stdout",
			creds:  mobbinCreds,
			stdout: "MCP https://api.mobbin.com/mcp returned HTTP 403",
			want:   true,
		},
		{
			name:   "api.mobbin.com/mcp without auth failure is ignored",
			creds:  mobbinCreds,
			stdout: "connected to https://api.mobbin.com/mcp and loaded 3 screens",
			parsed: AgyJSONOutput{Status: "SUCCESS", Response: "Found iOS screens via Mobbin."},
			want:   false,
		},
		{
			name:   "unrelated 401 without api.mobbin.com/mcp is ignored",
			creds:  mobbinCreds,
			parsed: AgyJSONOutput{Status: "SUCCESS", Response: "Designed a 401 Unauthorized error screen for login."},
			want:   false,
		},
		{
			name:   "non-412 generic network error is ignored",
			creds:  mobbinCreds,
			runErr: errors.New("dial tcp timeout"),
			want:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := isMobbinAuthFailure(tc.creds, tc.res, tc.stdout, tc.stderr, tc.parsed, tc.runErr)
			if got != tc.want {
				t.Fatalf("isMobbinAuthFailure() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRunAgyStepWithAuthEscalation_MobbinEscalationAndRecovery(t *testing.T) {
	t.Run("HTTP 412 mobbin-oauth-token escalates with Mobbin comment and recovers on /resume auth", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{}
		var attempts int
		var seenCreds [][]string
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				attempts++
				seenCreds = append(seenCreds, slices.Clone(call.Req.Credentials))
				if attempts == 1 {
					return microvm.Result{}, &SandboxHTTPError{
						StatusCode: http.StatusPreconditionFailed,
						Status:     "412 Precondition Failed",
						Message:    "requested sandbox credential is not configured: mobbin-oauth-token",
					}
				}
				return microvm.Result{
					ID:     "job-propose-ok",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, AgyJSONOutput{Status: "SUCCESS", Response: "proposal written with Mobbin refs"}),
				}, nil
			},
		}
		rt := Runtime{Sandbox: sb, Linear: lin, Prompts: flowtest.MustTestPrompts(t)}
		gateCtx := &flowtest.FakeDurableContext{
			WaitResults: []any{HumanGateResponse{IssueID: "SAC-410", Gate: "auth", Action: "resume"}},
		}
		st := iosMobbinDevFlowState()

		res, out, err := RunAgyStepWithAuthEscalation(gateCtx, rt, DevFlowInput{
			IssueID:      "SAC-410",
			WaitForHuman: true,
		}, st, AgyStepSpec{
			Stage:        "propose",
			Cycle:        1,
			Model:        "ultra/gemini-4-neon-high",
			Mode:         AgyModeAuto,
			Prompt:       "propose iOS UX",
			RestoreState: "Planning",
		})
		if err != nil || res.ID != "job-propose-ok" || out.Status != "SUCCESS" {
			t.Fatalf("expected recovery after Mobbin 412, got res=%+v out=%+v err=%v", res, out, err)
		}
		if attempts != 2 {
			t.Fatalf("attempts = %d, want 2", attempts)
		}
		for i, creds := range seenCreds {
			if !slices.Contains(creds, microvm.CredentialMobbin) {
				t.Fatalf("attempt %d missing CredentialMobbin: %v", i+1, creds)
			}
		}
		if len(lin.Moves) < 2 || lin.Moves[0].State != "Needs Human" || lin.Moves[1].State != "Planning" {
			t.Fatalf("unexpected Linear moves: %+v", lin.Moves)
		}
		body := lin.Moves[0].Comment.Body
		if !strings.Contains(body, "./deploy/sync-mobbin-oauth.sh") || !strings.Contains(body, "/resume auth") {
			t.Fatalf("expected Mobbin sync guidance in escalation comment:\n%s", body)
		}
		if strings.Contains(body, "sync-agy-oauth.sh") {
			t.Fatalf("Mobbin escalation comment must not reference agy sync script:\n%s", body)
		}
	})

	t.Run("HTTP 412 agy-oauth-token on iOS Mobbin stage still escalates with agy guidance", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{}
		var attempts int
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
				attempts++
				if attempts == 1 {
					return microvm.Result{}, &SandboxHTTPError{
						StatusCode: http.StatusPreconditionFailed,
						Status:     "412 Precondition Failed",
						Message:    "requested sandbox credential is not configured: agy-oauth-token",
					}
				}
				return microvm.Result{
					ID:     "job-agy-ok",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, AgyJSONOutput{Status: "SUCCESS", Response: "ok"}),
				}, nil
			},
		}
		rt := Runtime{Sandbox: sb, Linear: lin, Prompts: flowtest.MustTestPrompts(t)}
		gateCtx := &flowtest.FakeDurableContext{
			WaitResults: []any{HumanGateResponse{IssueID: "SAC-410", Gate: "auth", Action: "resume"}},
		}
		st := iosMobbinDevFlowState()

		_, out, err := RunAgyStepWithAuthEscalation(gateCtx, rt, DevFlowInput{
			IssueID:      "SAC-410",
			WaitForHuman: true,
		}, st, AgyStepSpec{
			Stage:        "design",
			Cycle:        1,
			Model:        "ultra/gemini-4-neon-high",
			Mode:         AgyModeAuto,
			Prompt:       "design iOS UX",
			RestoreState: "Planning",
		})
		if err != nil || out.Status != "SUCCESS" {
			t.Fatalf("expected recovery after agy 412, got out=%+v err=%v", out, err)
		}
		if len(lin.Moves) == 0 || !strings.Contains(lin.Moves[0].Comment.Body, "./deploy/sync-agy-oauth.sh") {
			t.Fatalf("expected agy OAuth escalation comment, got %+v", lin.Moves)
		}
		if strings.Contains(lin.Moves[0].Comment.Body, "sync-mobbin-oauth.sh") {
			t.Fatalf("agy escalation comment must not mention Mobbin:\n%s", lin.Moves[0].Comment.Body)
		}
	})

	t.Run("status SUCCESS with Mobbin MCP isn't working escalates durably and fails fast when WaitForHuman=false", func(t *testing.T) {
		mobbinBrokenOut := flowtest.MustJSON(t, AgyJSONOutput{
			Status:   "SUCCESS",
			Response: "Sorry, the Mobbin MCP isn't working right now, so I could not inspect your Mobbin collections.",
		})
		var attempts int
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
				attempts++
				if attempts == 1 {
					return microvm.Result{
						ID:     "job-mobbin-soft-fail",
						State:  "completed",
						Stdout: mobbinBrokenOut,
					}, nil
				}
				return microvm.Result{
					ID:     "job-mobbin-recovered",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, AgyJSONOutput{Status: "SUCCESS", Response: "Completed Mobbin design exploration."}),
				}, nil
			},
		}
		lin := &flowtest.FakeLinearClient{}
		rt := Runtime{Sandbox: sb, Linear: lin, Prompts: flowtest.MustTestPrompts(t)}
		st := iosMobbinDevFlowState()

		// WaitForHuman=false -> fails fast with actionable Mobbin error, no Linear escalation.
		_, _, err := RunAgyStepWithAuthEscalation(&flowtest.FakeDurableContext{}, rt, DevFlowInput{
			IssueID:      "SAC-410",
			WaitForHuman: false,
		}, st, AgyStepSpec{
			Stage:        "design",
			Cycle:        1,
			Model:        "ultra/gemini-4-neon-high",
			Mode:         AgyModeAuto,
			Prompt:       "design iOS UX",
			RestoreState: "Planning",
		})
		if err == nil || !strings.Contains(err.Error(), "./deploy/sync-mobbin-oauth.sh") {
			t.Fatalf("expected fast Mobbin auth error, got %v", err)
		}
		if len(lin.Moves) != 0 {
			t.Fatalf("expected no Linear moves when WaitForHuman=false, got %+v", lin.Moves)
		}

		// WaitForHuman=true -> escalates to Needs Human with Mobbin instructions and retries cleanly on /resume auth.
		attempts = 0
		gateCtx := &flowtest.FakeDurableContext{
			WaitResults: []any{HumanGateResponse{IssueID: "SAC-410", Gate: "auth", Action: "resume"}},
		}
		res, out, err := RunAgyStepWithAuthEscalation(gateCtx, rt, DevFlowInput{
			IssueID:      "SAC-410",
			WaitForHuman: true,
		}, st, AgyStepSpec{
			Stage:        "design",
			Cycle:        1,
			Model:        "ultra/gemini-4-neon-high",
			Mode:         AgyModeAuto,
			Prompt:       "design iOS UX",
			RestoreState: "Planning",
		})
		if err != nil || res.ID != "job-mobbin-recovered" || out.Status != "SUCCESS" {
			t.Fatalf("expected recovery after soft Mobbin auth failure, got res=%+v out=%+v err=%v", res, out, err)
		}
		if len(lin.Moves) < 2 || lin.Moves[0].State != "Needs Human" || !strings.Contains(lin.Moves[0].Comment.Body, "./deploy/sync-mobbin-oauth.sh") {
			t.Fatalf("expected Mobbin escalation move, got %+v", lin.Moves)
		}
	})

	t.Run("status SUCCESS with stderr refresh_token_already_used escalates on pr-feedback and supports abort", func(t *testing.T) {
		lin := &flowtest.FakeLinearClient{}
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
				return microvm.Result{
					ID:     "job-pr-feedback-mobbin-err",
					State:  "completed",
					Stdout: flowtest.MustJSON(t, AgyJSONOutput{Status: "SUCCESS", Response: "Done without Mobbin."}),
					Stderr: `mcp[mobbin] Post "https://api.mobbin.com/mcp": oauth2: cannot fetch token: refresh_token_already_used`,
				}, nil
			},
		}
		rt := Runtime{Sandbox: sb, Linear: lin, Prompts: flowtest.MustTestPrompts(t)}
		gateCtx := &flowtest.FakeDurableContext{
			WaitResults: []any{HumanGateResponse{IssueID: "SAC-410", Gate: "auth", Action: "abort", Feedback: "cancelled"}},
		}
		st := iosMobbinDevFlowState()

		_, _, err := RunAgyStepWithAuthEscalation(gateCtx, rt, DevFlowInput{
			IssueID:      "SAC-410",
			WaitForHuman: true,
		}, st, AgyStepSpec{
			Stage:        "pr-feedback",
			Cycle:        1,
			Model:        "ultra/gemini-4-neon-high",
			Mode:         AgyModeAuto,
			Prompt:       "address PR feedback",
			RestoreState: "In Progress",
		})
		if err == nil || !strings.Contains(err.Error(), "aborted at auth escalation") {
			t.Fatalf("expected abort error, got %v", err)
		}
		if len(lin.Moves) != 1 || lin.Moves[0].State != "Needs Human" || !strings.Contains(lin.Moves[0].Comment.Body, "./deploy/sync-mobbin-oauth.sh") {
			t.Fatalf("expected Needs Human move with Mobbin comment, got %+v", lin.Moves)
		}
	})
}

func TestHatchetMacSandboxRunnerDesiredLabelsAndGitFallback(t *testing.T) {
	reg := NewMacJobWorkerRegistry()
	runner := HatchetMacSandboxRunner{Workers: reg}

	t.Run("fresh step prefers local tier with weight 100", func(t *testing.T) {
		labels := runner.DesiredSandboxLabels("")
		if len(labels) != 1 {
			t.Fatalf("labels len = %d, want 1 (%+v)", len(labels), labels)
		}
		tier := labels["tier"]
		if tier == nil || tier.Value != "local" || tier.Required || tier.Weight != 100 {
			t.Fatalf("tier label = %+v, want {Value:local Required:false Weight:100}", tier)
		}
	})

	t.Run("resumed step prefers previous worker with soft weight 200 and local tier 50", func(t *testing.T) {
		reg.Record("job-prev-1", "cloud-nomac-abc123")
		labels := runner.DesiredSandboxLabels("job-prev-1")
		if len(labels) != 2 {
			t.Fatalf("labels len = %d, want 2 (%+v)", len(labels), labels)
		}
		wid := labels["worker_id"]
		tier := labels["tier"]
		if wid == nil || wid.Value != "cloud-nomac-abc123" || wid.Required || wid.Weight != 200 {
			t.Fatalf("worker_id label = %+v, want {Value:cloud-nomac-abc123 Required:false Weight:200}", wid)
		}
		if tier == nil || tier.Value != "local" || tier.Required || tier.Weight != 50 {
			t.Fatalf("tier label = %+v, want {Value:local Required:false Weight:50}", tier)
		}
	})

	t.Run("read-log requires exact worker_id when recorded and nil otherwise", func(t *testing.T) {
		if got := runner.DesiredReadLogLabels("unknown-job"); got != nil {
			t.Fatalf("desiredReadLogLabels(unknown) = %+v, want nil", got)
		}
		labels := runner.DesiredReadLogLabels("job-prev-1")
		if len(labels) != 1 {
			t.Fatalf("read-log labels len = %d, want 1 (%+v)", len(labels), labels)
		}
		wid := labels["worker_id"]
		if wid == nil || wid.Value != "cloud-nomac-abc123" || !wid.Required || wid.Weight != 100 {
			t.Fatalf("read-log worker_id = %+v, want {Value:cloud-nomac-abc123 Required:true Weight:100}", wid)
		}
	})

	t.Run("WithCodeRunner wires Git fallback fields onto HatchetMacSandboxRunner", func(t *testing.T) {
		rt := Runtime{
			MacOSSandbox: HatchetMacSandboxRunner{Workers: reg},
		}
		state := DevFlowState{
			IssueID:      "SAC-451",
			Repo:         "sachin/hatchery-ios-test",
			CodeRunner:   "macos",
			DeveloperDir: "/Applications/Xcode.app/Contents/Developer",
			GitProvider:  "forgejo",
			GitRemote:    "https://homedesktop.tailde98db.ts.net/sachin/hatchery-ios-test.git",
			Branch:       "hatchery/sac-451",
			BaseBranch:   "main",
		}
		codeRT, err := rt.WithCodeRunner(state)
		if err != nil {
			t.Fatalf("WithCodeRunner error = %v", err)
		}
		mac, ok := codeRT.Sandbox.(HatchetMacSandboxRunner)
		if !ok {
			t.Fatalf("codeRT.Sandbox type = %T, want HatchetMacSandboxRunner", codeRT.Sandbox)
		}
		if mac.gitRemote != state.GitRemote ||
			mac.gitBranch != state.Branch ||
			mac.gitBaseBranch != state.BaseBranch ||
			mac.GitCredential != microvm.CredentialForgejo ||
			mac.Workers != reg {
			t.Fatalf("wired mac runner = %+v, want remote=%q branch=%q base=%q cred=%q shared registry",
				mac, state.GitRemote, state.Branch, state.BaseBranch, microvm.CredentialForgejo)
		}
	})

	t.Run("RunStep strips DurableContext so ios-sandbox-job stays outside parent replay log", func(t *testing.T) {
		var (
			gotHatchetCtx bool
			gotDurableCtx bool
			gotName       string
			gotInput      microvm.StepInput
		)
		runner := HatchetMacSandboxRunner{
			Workers:  NewMacJobWorkerRegistry(),
			cacheKey: "sachin/polestr",
			issueID:  "SAC-522",
			runStepFunc: func(ctx context.Context, workflowName string, input microvm.StepInput, _ ...hatchet.RunOptFunc) (microvm.Result, error) {
				_, gotHatchetCtx = ctx.(hatchet.Context)
				_, gotDurableCtx = ctx.(hatchet.DurableContext)
				gotName = workflowName
				gotInput = input
				return microvm.Result{ID: "job-rebase-1", WorkerID: "mac-local", State: "completed"}, nil
			},
		}
		dctx := &flowtest.FakeDurableContext{RunID: "fcac02a8-d622-41ce-b453-7055bf2ddcdc"}
		res, err := runner.RunStep(dctx, "merge-sync-pr", 1, microvm.Request{
			Command:    "git merge origin/main",
			ResumeFrom: "job-prev",
		})
		if err != nil {
			t.Fatalf("RunStep error = %v", err)
		}
		if res.ID != "job-rebase-1" || gotName != "ios-sandbox-job" {
			t.Fatalf("got res=%+v name=%q, want job-rebase-1 / ios-sandbox-job", res, gotName)
		}
		if gotHatchetCtx {
			t.Fatal("RunStep passed hatchet.Context to ios-sandbox-job; must strip durable wrapper to prevent replay non-determinism")
		}
		if gotDurableCtx {
			t.Fatal("RunStep passed hatchet.DurableContext to ios-sandbox-job; must strip durable wrapper")
		}
		if gotInput.ParentRunID != "fcac02a8-d622-41ce-b453-7055bf2ddcdc" || gotInput.Stage != "merge-sync-pr" {
			t.Fatalf("got input=%+v, want ParentRunID=fcac02a8... Stage=merge-sync-pr", gotInput)
		}
	})
}

func runTestShell(t *testing.T, dir, script string) string {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Hatchery Test",
		"GIT_AUTHOR_EMAIL=hatchery@example.com",
		"GIT_COMMITTER_NAME=Hatchery Test",
		"GIT_COMMITTER_EMAIL=hatchery@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("shell failed in %s:\nscript:\n%s\noutput:\n%s\nerr: %v", dir, script, string(out), err)
	}
	return string(out)
}

func writeRepoFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func readRepoFile(t *testing.T, root, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(data)
}

func TestScopedOpenSpecBranchSyncAndPushCarryOver(t *testing.T) {
	t.Run("command structure scopes strictly to openspec/changes/<change-id> via gitctrl", func(t *testing.T) {
		syncCmd := BuildSyncOpenSpecBranchCommand("main", "hatchery/sac-475-design", "sac-475")
		pushCmd := BuildOpenPRPushCommand("main", "hatchery/sac-475", "SAC-475", "Concurrent isolation", "")

		for name, cmd := range map[string]string{
			"sync": syncCmd,
			"push": pushCmd,
		} {
			if strings.Contains(cmd, "cp -a openspec/.") || strings.Contains(cmd, `cp -a "$carry_dir/." openspec/`) {
				t.Fatalf("%s command must not copy entire openspec/ tree:\n%s", name, cmd)
			}
			for _, want := range []string{
				`"${HATCHERY_GIT_BIN:?HATCHERY_GIT_BIN must be set}" git 'sync-openspec'`,
				`'--base' 'main'`,
				`'--change-id' 'sac-475'`,
			} {
				if !strings.Contains(cmd, want) {
					t.Fatalf("%s command missing %q:\n%s", name, want, cmd)
				}
			}
		}
		if !strings.Contains(pushCmd, "'--commit-push'") {
			t.Fatalf("push command missing --commit-push:\n%s", pushCmd)
		}

		// Unsafe/archive changeIDs are rejected by scopedOpenSpecChangeDir.
		for _, bad := range []string{"", ".", "..", "archive", "../etc", "a/b", `a\b`} {
			if dir, ok := scopedOpenSpecChangeDir(bad, ""); ok || dir != "" {
				t.Fatalf("scopedOpenSpecChangeDir(%q) = (%q, %v), want empty/false", bad, dir, ok)
			}
		}
	})

	t.Run("preserves sibling specs, archives, sibling changes, and existing config.yaml on origin/main", func(t *testing.T) {
		tmp := t.TempDir()
		bareDir := filepath.Join(tmp, "remote.git")
		seedDir := filepath.Join(tmp, "seed")
		workDir := filepath.Join(tmp, "workspace")
		siblingDir := filepath.Join(tmp, "sibling")

		for _, d := range []string{bareDir, seedDir} {
			if err := os.MkdirAll(d, 0o750); err != nil {
				t.Fatal(err)
			}
		}
		runTestShell(t, bareDir, "git init --bare --initial-branch=main")

		// 1. Seed initial origin/main with v1 specs and v1 config.yaml.
		runTestShell(t, seedDir, "git init --initial-branch=main && git remote add origin "+ShellQuote(bareDir))
		writeRepoFile(t, seedDir, "openspec/config.yaml", "schema: spec-driven\ncontext: v1-base\n")
		writeRepoFile(t, seedDir, "openspec/specs/auth/spec.md", "# Auth Spec v1 (initial)\n")
		runTestShell(t, seedDir, "git add -A && git commit -m 'seed v1' && git push -u origin main")

		// 2. Clone Slice B workspace (sac-475) at v1, and simulate stale local edits + sibling remnants.
		runTestShell(t, tmp, "git clone --branch main "+ShellQuote(bareDir)+" "+ShellQuote(workDir))
		writeRepoFile(t, workDir, "openspec/config.yaml", "schema: spec-driven\ncontext: stale-local-override\n")
		writeRepoFile(t, workDir, "openspec/specs/auth/spec.md", "# STALE LOCAL AUTH SPEC THAT MUST NOT OVERWRITE MAIN\n")
		writeRepoFile(t, workDir, "openspec/changes/archive/2026-12-01-old/proposal.md", "stale local archive\n")
		writeRepoFile(t, workDir, "openspec/changes/sac-999/proposal.md", "unmerged local sibling distraction\n")
		writeRepoFile(t, workDir, "openspec/changes/sac-475/.openspec.yaml", "schema: spec-driven\n")
		writeRepoFile(t, workDir, "openspec/changes/sac-475/proposal.md", "# SAC-475 Proposal\n")
		writeRepoFile(t, workDir, "openspec/changes/sac-475/design.md", "# SAC-475 Design\n")
		writeRepoFile(t, workDir, "openspec/changes/sac-475/tasks.md", "- [ ] 1.1 Scoped sync\n")
		writeRepoFile(t, workDir, "openspec/changes/sac-475/specs/isolation/spec.md", "## ADDED Requirements\n")

		// 3. Meanwhile, Sibling Slice A (sac-474) archives onto origin/main, updating openspec/specs/auth/spec.md,
		// adding openspec/specs/billing/spec.md, openspec/changes/archive/2026-12-12-sac-474/, and openspec/config.yaml v2!
		runTestShell(t, tmp, "git clone --branch main "+ShellQuote(bareDir)+" "+ShellQuote(siblingDir))
		writeRepoFile(t, siblingDir, "openspec/config.yaml", "schema: spec-driven\ncontext: v2-from-sibling-on-main\n")
		writeRepoFile(t, siblingDir, "openspec/specs/auth/spec.md", "# Auth Spec v2 (landed by SAC-474)\n")
		writeRepoFile(t, siblingDir, "openspec/specs/billing/spec.md", "# Billing Spec v1 (landed by SAC-474)\n")
		writeRepoFile(t, siblingDir, "openspec/changes/archive/2026-12-12-sac-474/proposal.md", "# Archived SAC-474\n")
		writeRepoFile(t, siblingDir, "openspec/changes/sac-476/proposal.md", "# Active sibling SAC-476 on main\n")
		runTestShell(t, siblingDir, "git add -A && git commit -m 'archive SAC-474' && git push origin main")

		// 4. Execute BuildSyncOpenSpecBranchCommand in Slice B's workspace.
		runTestShell(t, workDir, BuildSyncOpenSpecBranchCommand("main", "hatchery/sac-475-design", "sac-475"))

		if got := readRepoFile(t, workDir, "openspec/specs/auth/spec.md"); got != "# Auth Spec v2 (landed by SAC-474)\n" {
			t.Fatalf("openspec/specs/auth/spec.md was overwritten: %q", got)
		}
		if got := readRepoFile(t, workDir, "openspec/specs/billing/spec.md"); got != "# Billing Spec v1 (landed by SAC-474)\n" {
			t.Fatalf("openspec/specs/billing/spec.md missing: %q", got)
		}
		if got := readRepoFile(t, workDir, "openspec/config.yaml"); got != "schema: spec-driven\ncontext: v2-from-sibling-on-main\n" {
			t.Fatalf("existing openspec/config.yaml on origin/main was overwritten: %q", got)
		}
		if got := readRepoFile(t, workDir, "openspec/changes/archive/2026-12-12-sac-474/proposal.md"); got != "# Archived SAC-474\n" {
			t.Fatalf("sibling archive missing: %q", got)
		}
		if _, err := os.Stat(filepath.Join(workDir, "openspec/changes/archive/2026-12-01-old")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale local archive should not be carried over, stat err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(workDir, "openspec/changes/sac-999")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unrelated local change sac-999 should not be carried over, stat err=%v", err)
		}
		if got := readRepoFile(t, workDir, "openspec/changes/sac-475/tasks.md"); got != "- [ ] 1.1 Scoped sync\n" {
			t.Fatalf("active slice change tasks.md not carried: %q", got)
		}
		if got := readRepoFile(t, workDir, "openspec/changes/sac-475/.openspec.yaml"); got != "schema: spec-driven\n" {
			t.Fatalf("active slice dotfile .openspec.yaml not carried: %q", got)
		}

		// 5. Execute BuildOpenPRPushCommand and verify the pushed commit touches ONLY openspec/changes/sac-475/**.
		runTestShell(t, workDir, BuildOpenPRPushCommand("main", "hatchery/sac-475", "SAC-475", "Concurrent isolation", "sac-475"))
		diffNames := strings.TrimSpace(runTestShell(t, workDir, "git diff --name-only origin/main..HEAD"))
		for line := range strings.SplitSeq(diffNames, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			if !strings.HasPrefix(trimmed, "openspec/changes/sac-475/") {
				t.Fatalf("pushed WIP branch modified path outside openspec/changes/sac-475/: %q (all=%s)", trimmed, diffNames)
			}
		}
	})

	t.Run("restores openspec/config.yaml strictly when absent on origin/main", func(t *testing.T) {
		tmp := t.TempDir()
		bareDir := filepath.Join(tmp, "remote.git")
		seedDir := filepath.Join(tmp, "seed")
		workDir := filepath.Join(tmp, "workspace")
		for _, d := range []string{bareDir, seedDir} {
			if err := os.MkdirAll(d, 0o750); err != nil {
				t.Fatal(err)
			}
		}
		runTestShell(t, bareDir, "git init --bare --initial-branch=main")
		runTestShell(t, seedDir, "git init --initial-branch=main && git remote add origin "+ShellQuote(bareDir))
		writeRepoFile(t, seedDir, "README.md", "# Brand new repo without openspec\n")
		runTestShell(t, seedDir, "git add -A && git commit -m 'init' && git push -u origin main")

		runTestShell(t, tmp, "git clone --branch main "+ShellQuote(bareDir)+" "+ShellQuote(workDir))
		writeRepoFile(t, workDir, "openspec/config.yaml", "schema: spec-driven\n")
		writeRepoFile(t, workDir, "openspec/changes/sac-475/proposal.md", "# Proposal\n")
		writeRepoFile(t, workDir, "openspec/changes/sac-475/tasks.md", "- [ ] 1.1 Task\n")

		runTestShell(t, workDir, BuildOpenPRPushCommand("main", "hatchery/sac-475", "SAC-475", "Bootstrap repo", "sac-475"))
		if got := readRepoFile(t, workDir, "openspec/config.yaml"); got != "schema: spec-driven\n" {
			t.Fatalf("expected openspec/config.yaml restored when absent on origin/main, got %q", got)
		}
		diffNames := runTestShell(t, workDir, "git diff --name-only origin/main..HEAD")
		if !strings.Contains(diffNames, "openspec/config.yaml") || !strings.Contains(diffNames, "openspec/changes/sac-475/tasks.md") {
			t.Fatalf("expected restored openspec/config.yaml and change files committed, got:\n%s", diffNames)
		}
	})
}

func TestOutOfRepoScratchCommandsHaveNoGitExclusionHacks(t *testing.T) {
	commands := map[string]string{
		"agy-cmd":            buildAgyCommand("implement feature", AgyModeAuto, ReviewVerdictSchema),
		"opencode-plan-cmd":  BuildOpenCodeCommand("review diff", AgyModePlan, ReviewVerdictSchema),
		"clone":              BuildCloneCommand("https://git.local/r.git", "main", "hatchery/sac-534", "Bot", "bot@local"),
		"code-checkout":      BuildCodeCheckoutCommand("https://git.local/r.git", "hatchery/sac-534", "Bot", "bot@local", ""),
		"open-pr-push":       BuildOpenPRPushCommand("main", "hatchery/sac-534", "SAC-534", "Scratch dir", "sac-534"),
		"fast-track-open-pr": BuildFastTrackOpenWIPPRPushCommand("main", "hatchery/sac-534", "SAC-534", "Scratch dir"),
		"push-pr":            BuildPushPRCommand("hatchery/sac-534", "SAC-534", "Scratch dir"),
		"push-ci-fix":        BuildPushCIFixCommand("hatchery/sac-534", "SAC-534", 1),
		"push-pr-feedback":   BuildPushPRFeedbackCommand("hatchery/sac-534", "SAC-534", 1),
		"materialize-design": BuildMaterializeApprovedDesignCommand("YWJj"),
		"materialize-linear": BuildMaterializeLinearContextCommand("YWJj"),
	}

	forbidden := []string{
		".git/info/exclude",
		":!.hatchery",
		"git rm -rf --cached",
		"/work/.hatchery",
		".hatchery/",
	}
	for name, cmd := range commands {
		for _, hack := range forbidden {
			if strings.Contains(cmd, hack) {
				t.Errorf("%s command still contains forbidden workaround %q:\n%s", name, hack, cmd)
			}
		}
	}

	for _, key := range []string{"agy-cmd", "opencode-plan-cmd"} {
		if !strings.Contains(commands[key], `${HATCHERY_SCRATCH_DIR:-${TMPDIR:-/tmp}}/hatchery-prompt.txt`) {
			t.Errorf("%s missing HATCHERY_SCRATCH_DIR prompt temp path:\n%s", key, commands[key])
		}
	}
	if !strings.Contains(commands["agy-cmd"], `${HATCHERY_SCRATCH_DIR:-${TMPDIR:-/tmp}}/hatchery-schema.json`) {
		t.Errorf("agy-cmd missing HATCHERY_SCRATCH_DIR schema temp path:\n%s", commands["agy-cmd"])
	}
	if !strings.Contains(commands["materialize-design"], ScratchShellPath(ScratchSubpathDesign, "approved")) {
		t.Errorf("materialize-design missing scratch target:\n%s", commands["materialize-design"])
	}
	if !strings.Contains(commands["materialize-linear"], ScratchShellPath(ScratchSubpathLinear)) {
		t.Errorf("materialize-linear missing scratch target:\n%s", commands["materialize-linear"])
	}
}

func TestBuildAgentCommands_ResolveScratchPathsForReadFile(t *testing.T) {
	t.Parallel()

	binDir := t.TempDir()
	// Stub agy captures the -p prompt argument into CAPTURED_PROMPT_FILE.
	agyStub := filepath.Join(binDir, "agy")
	if err := os.WriteFile(agyStub, []byte("#!/bin/sh\nset -eu\nwhile [ $# -gt 0 ]; do\n  if [ \"$1\" = \"-p\" ]; then\n    printf '%s' \"$2\" > \"$CAPTURED_PROMPT_FILE\"\n    exit 0\n  fi\n  shift\ndone\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("write agy stub: %v", err)
	}
	// Stub opencode captures the last positional argument (the prompt) into CAPTURED_PROMPT_FILE.
	ocStub := filepath.Join(binDir, "opencode")
	if err := os.WriteFile(ocStub, []byte("#!/bin/sh\nset -eu\nlast=\"\"\nfor arg in \"$@\"; do last=\"$arg\"; done\nprintf '%s' \"$last\" > \"$CAPTURED_PROMPT_FILE\"\n"), 0o755); err != nil {
		t.Fatalf("write opencode stub: %v", err)
	}

	links := FormatLinearRelatedLinks(linear.IssueContext{
		Epic: &linear.RelatedIssue{
			Identifier: "SAC-532",
			Title:      "Eliminate Repo Pollution",
			State:      linear.WorkflowState{Name: "In Progress"},
		},
	})
	promptWithScratch := strings.Join([]string{
		"Inspect `$HATCHERY_SCRATCH_DIR/demo/assets/` and `$HATCHERY_SCRATCH_DIR/design/approved/assets/*` via `read_file`.",
		"Replay script: `sh \"$HATCHERY_SCRATCH_DIR/demo/run.sh\"` and validate via `hatchery-mockup validate --dir \"$HATCHERY_SCRATCH_DIR/design/design\"`.",
		"Read `$HATCHERY_SCRATCH_DIR/design/proposal/walkthrough.md` and `$HATCHERY_SCRATCH_DIR/feedback/submission.json`.",
		"Keep files under `$HATCHERY_SCRATCH_DIR` out of git.",
		links,
	}, "\n")

	runCaptured := func(t *testing.T, shellCmd, scratchEnv string) string {
		t.Helper()
		captureFile := filepath.Join(t.TempDir(), "captured-prompt.txt")
		cmd := exec.Command("sh", "-c", shellCmd)
		cmd.Env = []string{
			"PATH=" + binDir + ":" + os.Getenv("PATH"),
			"TMPDIR=" + t.TempDir(),
			"CAPTURED_PROMPT_FILE=" + captureFile,
		}
		if scratchEnv != "" {
			cmd.Env = append(cmd.Env, EnvScratchDir+"="+scratchEnv)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("execute agent command failed: %v\noutput:\n%s", err, string(out))
		}
		raw, err := os.ReadFile(captureFile)
		if err != nil {
			t.Fatalf("read captured prompt: %v", err)
		}
		return string(raw)
	}

	macScratch := filepath.Join(t.TempDir(), "jobs", "ios-run-42", "scratch")
	agyDelivered := runCaptured(t, buildAgyCommand(promptWithScratch, AgyModePlan, ""), macScratch)
	for _, want := range []string{
		"Runtime scratch directory ($HATCHERY_SCRATCH_DIR): " + macScratch,
		"`" + macScratch + "/demo/assets/`",
		"`" + macScratch + "/design/approved/assets/*`",
		"`" + macScratch + "/design/proposal/walkthrough.md`",
		"`" + macScratch + "/feedback/submission.json`",
		"`" + macScratch + "/linear/SAC-532.md`",
		`sh "$HATCHERY_SCRATCH_DIR/demo/run.sh"`,
		`hatchery-mockup validate --dir "$HATCHERY_SCRATCH_DIR/design/design"`,
		"under `$HATCHERY_SCRATCH_DIR` out of git",
	} {
		if !strings.Contains(agyDelivered, want) {
			t.Errorf("agy delivered prompt missing %q:\n%s", want, agyDelivered)
		}
	}
	if strings.Contains(agyDelivered, "`$HATCHERY_SCRATCH_DIR/") {
		t.Errorf("agy delivered prompt still contains unexpanded backticked scratch path:\n%s", agyDelivered)
	}

	linuxScratch := filepath.Join(t.TempDir(), "work", "scratch")
	ocDelivered := runCaptured(t, BuildOpenCodeCommand(promptWithScratch, AgyModePlan, ""), linuxScratch+"/")
	for _, want := range []string{
		"Runtime scratch directory ($HATCHERY_SCRATCH_DIR): " + linuxScratch,
		"`" + linuxScratch + "/demo/assets/`",
		"`" + linuxScratch + "/design/approved/assets/*`",
		"`" + linuxScratch + "/linear/SAC-532.md`",
		`sh "$HATCHERY_SCRATCH_DIR/demo/run.sh"`,
	} {
		if !strings.Contains(ocDelivered, want) {
			t.Errorf("opencode delivered prompt missing %q:\n%s", want, ocDelivered)
		}
	}
	if strings.Contains(ocDelivered, linuxScratch+"//") {
		t.Errorf("opencode delivered prompt has double slash from trailing slash:\n%s", ocDelivered)
	}

	// Prompts without $HATCHERY_SCRATCH_DIR are delivered verbatim with no header.
	plainPrompt := "Review cmd/server/main.go for nil dereferences."
	plainDelivered := runCaptured(t, buildAgyCommand(plainPrompt, AgyModePlan, ""), linuxScratch)
	if plainDelivered != plainPrompt {
		t.Errorf("plain prompt unexpectedly modified:\ngot:  %q\nwant: %q", plainDelivered, plainPrompt)
	}
}

func TestPromptDataBuilders_PackContextCIModeAndUIDesign(t *testing.T) {
	store := flowtest.MustTestPrompts(t)
	state := DevFlowState{
		IssueID:           "SAC-551",
		Title:             "Pack prompt wiring",
		Repo:              "sachin/polestr",
		BaseBranch:        "main",
		Branch:            "hatchery/sac-551",
		Platform:          "ios",
		CodeRunner:        "macos",
		CIMode:            "forge",
		VerifyCommand:     "make check",
		FastVerifyCommand: "make check-fast",
		UIDesign: linear.UIDesignConfig{
			Enabled:          true,
			DesignSystemPath: "docs/design/design-system.md",
			ScreensPath:      "docs/design/ui-design-and-interactions.md",
		},
		ProjectDelta: packs.ProjectDelta{
			Agents: map[packs.Hat]string{
				packs.HatArchitect: "REPO_ARCH_DELTA",
				packs.HatBuilder:   "REPO_BUILDER_DELTA",
				packs.HatReviewer:  "REPO_REVIEWER_DELTA",
			},
		},
	}

	t.Run("SpecTasksPromptData and CodeReviewerPromptData populate CIMode, FastVerifyCommand, and PackContext", func(t *testing.T) {
		specData := state.SpecTasksPromptData("tighten specs")
		if specData.CIMode != "forge" || specData.FastVerifyCommand != "make check-fast" {
			t.Fatalf("SpecTasksData CI fields = (mode=%q, fast=%q), want (forge, make check-fast)", specData.CIMode, specData.FastVerifyCommand)
		}
		if !specData.UIDesignEnabled {
			t.Fatalf("SpecTasksData.UIDesignEnabled = %v, want true", specData.UIDesignEnabled)
		}
		if specData.Platform != "ios" || !strings.Contains(specData.PackGuidance, "iOS Platform Pack — Architect Guide") || specData.ProjectDelta != "REPO_ARCH_DELTA" {
			t.Fatalf("unexpected SpecTasksData.PackContext: %+v", specData.PackContext)
		}

		crData := state.CodeReviewerPromptData(2)
		if crData.CIMode != "forge" || crData.FastVerifyCommand != "make check-fast" {
			t.Fatalf("CodeReviewerData CI fields = (mode=%q, fast=%q), want (forge, make check-fast)", crData.CIMode, crData.FastVerifyCommand)
		}
		if crData.Platform != "ios" || !strings.Contains(crData.PackGuidance, "iOS Platform Pack — Reviewer Guide") || crData.ProjectDelta != "REPO_REVIEWER_DELTA" {
			t.Fatalf("unexpected CodeReviewerData.PackContext: %+v", crData.PackContext)
		}
	})

	t.Run("all DevFlowState prompt builders populate PackContext and UI design flags", func(t *testing.T) {
		prop := state.ProposerPromptData("")
		propRev := state.ProposalReviewerPromptData()
		des := state.DesignerPromptData("")
		desRev := state.DesignReviewerPromptData()
		specRev := state.SpecTasksReviewerPromptData()
		demoPlan := state.DemoPlannerPromptData("")
		demoVer := state.DemoVerifierPromptData(1)
		impl := state.ImplementerPromptData("")
		arch := state.ArchiverPromptData()
		ciFix := state.CIFixerPromptData("fail", "logs", "")
		prFB := state.PRFeedbackPromptData("fb", "", "")

		for name, pc := range map[string]prompts.PackContext{
			"proposer":            prop.PackContext,
			"proposal_reviewer":   propRev.PackContext,
			"designer":            des.PackContext,
			"design_reviewer":     desRev.PackContext,
			"spec_tasks_reviewer": specRev.PackContext,
			"demo_planner":        demoPlan.PackContext,
			"demo_verifier":       demoVer.PackContext,
			"implementer":         impl.PackContext,
			"ci_fixer":            ciFix.PackContext,
			"pr_feedback":         prFB.PackContext,
		} {
			if pc.Platform != "ios" || strings.TrimSpace(pc.PackGuidance) == "" || strings.TrimSpace(pc.ProjectDelta) == "" {
				t.Errorf("%s PackContext incomplete: %+v", name, pc)
			}
		}
		if arch.PackGuidance != "" || arch.ProjectDelta != "" {
			t.Errorf("archiver is hat-neutral, expected empty guidance/delta, got %+v", arch.PackContext)
		}
		for name, enabled := range map[string]bool{
			"proposer":            prop.UIDesignEnabled,
			"proposal_reviewer":   propRev.UIDesignEnabled,
			"designer":            des.UIDesignEnabled,
			"design_reviewer":     desRev.UIDesignEnabled,
			"spec_tasks_reviewer": specRev.UIDesignEnabled,
			"demo_planner":        demoPlan.UIDesignEnabled,
			"demo_verifier":       demoVer.UIDesignEnabled,
			"implementer":         impl.UIDesignEnabled,
			"pr_feedback":         prFB.UIDesignEnabled,
		} {
			if !enabled {
				t.Errorf("%s expected UIDesignEnabled true, got false", name)
			}
		}
	})

	t.Run("Runtime.RenderPrompt honors custom rt.Packs while preserving ProjectDelta", func(t *testing.T) {
		customDir := t.TempDir()
		writeCustomPackDir(t, customDir, "default", "firecracker", "local", "OVERRIDE_DEFAULT_ARCH")
		writeCustomPackDir(t, customDir, "ios", "macos", "forge", "OVERRIDE_IOS_ARCH")
		loader, err := packs.NewLoader(customDir)
		if err != nil {
			t.Fatalf("packs.NewLoader: %v", err)
		}

		rt := Runtime{Prompts: store, Packs: loader}
		rendered, err := rt.RenderPrompt(prompts.Proposer, state.ProposerPromptData(""))
		if err != nil {
			t.Fatalf("RenderPrompt(Proposer): %v", err)
		}
		if !strings.Contains(rendered, "OVERRIDE_IOS_ARCH") {
			t.Fatalf("expected custom rt.Packs guidance in RenderPrompt output:\n%s", rendered)
		}
		if !strings.Contains(rendered, "<project_delta>\nREPO_ARCH_DELTA\n</project_delta>") {
			t.Fatalf("expected ProjectDelta preserved in RenderPrompt output:\n%s", rendered)
		}

		rtPC := state.StagePackContextWithRuntime(rt, prompts.Proposer)
		if !strings.Contains(rtPC.PackGuidance, "OVERRIDE_IOS_ARCH") || rtPC.ProjectDelta != "REPO_ARCH_DELTA" {
			t.Fatalf("unexpected StagePackContextWithRuntime: %+v", rtPC)
		}
	})
}

func TestPrepareAgentStep_CodeGraphWiring(t *testing.T) {
	t.Run("disabled omits prep and prompt guidance", func(t *testing.T) {
		prep, err := PrepareAgentStep(Runtime{}, AgyStepSpec{
			Stage:           "design",
			Prompt:          "Design feature",
			EnableCodeGraph: false,
		})
		if err != nil {
			t.Fatalf("PrepareAgentStep: %v", err)
		}
		if strings.Contains(prep.Command, "hatchery:codegraph") || strings.Contains(prep.Command, "codegraph init") {
			t.Fatalf("unexpected codegraph prep in disabled command:\n%s", prep.Command)
		}
	})

	t.Run("enabled injects git exclude, index prep, and runner-specific prompt guidance", func(t *testing.T) {
		prepAgy, err := PrepareAgentStep(Runtime{}, AgyStepSpec{
			Stage:           "design",
			Prompt:          "Design feature",
			EnableCodeGraph: true,
		})
		if err != nil {
			t.Fatalf("PrepareAgentStep agy: %v", err)
		}
		if !strings.Contains(prepAgy.Command, "codegraph init --yes --local-only") ||
			!strings.Contains(prepAgy.Command, "info/exclude") ||
			!strings.Contains(prepAgy.Command, "[hatchery:codegraph]") {
			t.Fatalf("missing codegraph prep in agy command:\n%s", prepAgy.Command)
		}
		guidedAgy := appendCodeGraphPromptGuidance("Design feature", models.RunnerAgy)
		if !strings.Contains(guidedAgy, "`codegraph_explore`") {
			t.Fatalf("expected agy tool name in guidance: %s", guidedAgy)
		}
		guidedOC := appendCodeGraphPromptGuidance("Review diff", models.RunnerOpenCode)
		if !strings.Contains(guidedOC, "`codegraph_codegraph_explore`") {
			t.Fatalf("expected opencode tool name in guidance: %s", guidedOC)
		}
	})
}
