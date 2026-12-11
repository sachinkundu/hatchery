package main

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"hatchery/internal/linear"
	"hatchery/internal/microvm"
)

func iosMobbinDevFlowState() *devFlowState {
	return &devFlowState{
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
				sb := &fakeSandboxRunner{
					runFn: func(call recordedSandboxCall) (microvm.Result, error) {
						gotCreds = slices.Clone(call.req.Credentials)
						return microvm.Result{
							ID:     "job-" + stage,
							State:  "completed",
							Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "ok"}),
						}, nil
					},
				}
				rt := devFlowRuntime{sandbox: sb, prompts: mustTestPrompts(t)}
				st := iosMobbinDevFlowState()

				_, out, err := runAgyStepWithAuthEscalation(&fakeDurableContext{}, rt, devFlowInput{
					IssueID: "SAC-410",
				}, st, agyStepSpec{
					Stage:  stage,
					Cycle:  1,
					Model:  "ultra/gemini-4-neon-high",
					Mode:   agyModeAuto,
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
				sb := &fakeSandboxRunner{
					runFn: func(call recordedSandboxCall) (microvm.Result, error) {
						gotCreds = slices.Clone(call.req.Credentials)
						return microvm.Result{
							ID:     "job-" + stage,
							State:  "completed",
							Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "ok"}),
						}, nil
					},
				}
				rt := devFlowRuntime{sandbox: sb, prompts: mustTestPrompts(t)}
				st := iosMobbinDevFlowState()

				_, _, err := runAgyStepWithAuthEscalation(&fakeDurableContext{}, rt, devFlowInput{
					IssueID: "SAC-410",
				}, st, agyStepSpec{
					Stage:  stage,
					Cycle:  1,
					Model:  "ultra/gemini-4-neon-high",
					Mode:   agyModeAuto,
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
			state *devFlowState
			model string
		}{
			{
				name:  "nil state",
				state: nil,
				model: "ultra/gemini-4-neon-high",
			},
			{
				name:  "ui_design omitted",
				state: &devFlowState{IssueID: "SAC-410", Repo: "sachin/hatchery-test"},
				model: "ultra/gemini-4-neon-high",
			},
			{
				name: "ui_design disabled on ios",
				state: &devFlowState{
					IssueID:  "SAC-410",
					Repo:     "sachin/hatchery-ios-test",
					UIDesign: linear.UIDesignConfig{Enabled: false, Platform: linear.UIPlatformIOS, Provider: linear.UIProviderMobbin},
				},
				model: "ultra/gemini-4-neon-high",
			},
			{
				name: "ios with provider none",
				state: &devFlowState{
					IssueID:  "SAC-410",
					Repo:     "sachin/hatchery-ios-test",
					UIDesign: linear.UIDesignConfig{Enabled: true, Platform: linear.UIPlatformIOS, Provider: linear.UIProviderNone},
				},
				model: "ultra/gemini-4-neon-high",
			},
			{
				name: "non-ios platform",
				state: &devFlowState{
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
				sb := &fakeSandboxRunner{
					runFn: func(call recordedSandboxCall) (microvm.Result, error) {
						gotCreds = slices.Clone(call.req.Credentials)
						stdout := mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "ok"})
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
				rt := devFlowRuntime{sandbox: sb, prompts: mustTestPrompts(t)}

				_, _, err := runAgyStepWithAuthEscalation(&fakeDurableContext{}, rt, devFlowInput{
					IssueID: "SAC-410",
				}, tc.state, agyStepSpec{
					Stage:  "propose",
					Cycle:  1,
					Model:  tc.model,
					Mode:   agyModeAuto,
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

	mobbin412 := &sandboxHTTPError{
		StatusCode: http.StatusPreconditionFailed,
		Status:     "412 Precondition Failed",
		Message:    "requested sandbox credential is not configured: mobbin-oauth-token",
	}
	agy412 := &sandboxHTTPError{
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
		parsed agyJSONOutput
		runErr error
		want   bool
	}{
		{
			name:   "inactive without CredentialMobbin even when response mentions Mobbin MCP",
			creds:  agyOnlyCreds,
			parsed: agyJSONOutput{Status: "SUCCESS", Response: "Sorry, the Mobbin MCP isn't working right now."},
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
			parsed: agyJSONOutput{Status: "SUCCESS", Response: "Sorry, the Mobbin MCP isn't working right now. Please reconnect."},
			want:   true,
		},
		{
			name:   "SUCCESS response mentioning Mobbin MCP with curly apostrophe",
			creds:  mobbinCreds,
			parsed: agyJSONOutput{Status: "SUCCESS", Response: "The Mobbin MCP isn\u2019t connected in this workspace."},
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
			parsed: agyJSONOutput{Status: "ERROR", Error: "Invalid Refresh Token: Already Used"},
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
			parsed: agyJSONOutput{Status: "SUCCESS", Response: "Found iOS screens via Mobbin."},
			want:   false,
		},
		{
			name:   "unrelated 401 without api.mobbin.com/mcp is ignored",
			creds:  mobbinCreds,
			parsed: agyJSONOutput{Status: "SUCCESS", Response: "Designed a 401 Unauthorized error screen for login."},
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
		lin := &fakeLinearClient{}
		var attempts int
		var seenCreds [][]string
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				attempts++
				seenCreds = append(seenCreds, slices.Clone(call.req.Credentials))
				if attempts == 1 {
					return microvm.Result{}, &sandboxHTTPError{
						StatusCode: http.StatusPreconditionFailed,
						Status:     "412 Precondition Failed",
						Message:    "requested sandbox credential is not configured: mobbin-oauth-token",
					}
				}
				return microvm.Result{
					ID:     "job-propose-ok",
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "proposal written with Mobbin refs"}),
				}, nil
			},
		}
		rt := devFlowRuntime{sandbox: sb, linear: lin, prompts: mustTestPrompts(t)}
		gateCtx := &fakeDurableContext{
			waitResults: []humanGateResponse{{IssueID: "SAC-410", Gate: "auth", Action: "resume"}},
		}
		st := iosMobbinDevFlowState()

		res, out, err := runAgyStepWithAuthEscalation(gateCtx, rt, devFlowInput{
			IssueID:      "SAC-410",
			WaitForHuman: true,
		}, st, agyStepSpec{
			Stage:        "propose",
			Cycle:        1,
			Model:        "ultra/gemini-4-neon-high",
			Mode:         agyModeAuto,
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
		if len(lin.moves) < 2 || lin.moves[0].state != "Needs Human" || lin.moves[1].state != "Planning" {
			t.Fatalf("unexpected Linear moves: %+v", lin.moves)
		}
		body := lin.moves[0].comment.Body
		if !strings.Contains(body, "./deploy/sync-mobbin-oauth.sh") || !strings.Contains(body, "/resume auth") {
			t.Fatalf("expected Mobbin sync guidance in escalation comment:\n%s", body)
		}
		if strings.Contains(body, "sync-agy-oauth.sh") {
			t.Fatalf("Mobbin escalation comment must not reference agy sync script:\n%s", body)
		}
	})

	t.Run("HTTP 412 agy-oauth-token on iOS Mobbin stage still escalates with agy guidance", func(t *testing.T) {
		lin := &fakeLinearClient{}
		var attempts int
		sb := &fakeSandboxRunner{
			runFn: func(_ recordedSandboxCall) (microvm.Result, error) {
				attempts++
				if attempts == 1 {
					return microvm.Result{}, &sandboxHTTPError{
						StatusCode: http.StatusPreconditionFailed,
						Status:     "412 Precondition Failed",
						Message:    "requested sandbox credential is not configured: agy-oauth-token",
					}
				}
				return microvm.Result{
					ID:     "job-agy-ok",
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "ok"}),
				}, nil
			},
		}
		rt := devFlowRuntime{sandbox: sb, linear: lin, prompts: mustTestPrompts(t)}
		gateCtx := &fakeDurableContext{
			waitResults: []humanGateResponse{{IssueID: "SAC-410", Gate: "auth", Action: "resume"}},
		}
		st := iosMobbinDevFlowState()

		_, out, err := runAgyStepWithAuthEscalation(gateCtx, rt, devFlowInput{
			IssueID:      "SAC-410",
			WaitForHuman: true,
		}, st, agyStepSpec{
			Stage:        "design",
			Cycle:        1,
			Model:        "ultra/gemini-4-neon-high",
			Mode:         agyModeAuto,
			Prompt:       "design iOS UX",
			RestoreState: "Planning",
		})
		if err != nil || out.Status != "SUCCESS" {
			t.Fatalf("expected recovery after agy 412, got out=%+v err=%v", out, err)
		}
		if len(lin.moves) == 0 || !strings.Contains(lin.moves[0].comment.Body, "./deploy/sync-agy-oauth.sh") {
			t.Fatalf("expected agy OAuth escalation comment, got %+v", lin.moves)
		}
		if strings.Contains(lin.moves[0].comment.Body, "sync-mobbin-oauth.sh") {
			t.Fatalf("agy escalation comment must not mention Mobbin:\n%s", lin.moves[0].comment.Body)
		}
	})

	t.Run("status SUCCESS with Mobbin MCP isn't working escalates durably and fails fast when WaitForHuman=false", func(t *testing.T) {
		mobbinBrokenOut := mustJSON(t, agyJSONOutput{
			Status:   "SUCCESS",
			Response: "Sorry, the Mobbin MCP isn't working right now, so I could not inspect your Mobbin collections.",
		})
		var attempts int
		sb := &fakeSandboxRunner{
			runFn: func(_ recordedSandboxCall) (microvm.Result, error) {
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
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Completed Mobbin design exploration."}),
				}, nil
			},
		}
		lin := &fakeLinearClient{}
		rt := devFlowRuntime{sandbox: sb, linear: lin, prompts: mustTestPrompts(t)}
		st := iosMobbinDevFlowState()

		// WaitForHuman=false -> fails fast with actionable Mobbin error, no Linear escalation.
		_, _, err := runAgyStepWithAuthEscalation(&fakeDurableContext{}, rt, devFlowInput{
			IssueID:      "SAC-410",
			WaitForHuman: false,
		}, st, agyStepSpec{
			Stage:        "design",
			Cycle:        1,
			Model:        "ultra/gemini-4-neon-high",
			Mode:         agyModeAuto,
			Prompt:       "design iOS UX",
			RestoreState: "Planning",
		})
		if err == nil || !strings.Contains(err.Error(), "./deploy/sync-mobbin-oauth.sh") {
			t.Fatalf("expected fast Mobbin auth error, got %v", err)
		}
		if len(lin.moves) != 0 {
			t.Fatalf("expected no Linear moves when WaitForHuman=false, got %+v", lin.moves)
		}

		// WaitForHuman=true -> escalates to Needs Human with Mobbin instructions and retries cleanly on /resume auth.
		attempts = 0
		gateCtx := &fakeDurableContext{
			waitResults: []humanGateResponse{{IssueID: "SAC-410", Gate: "auth", Action: "resume"}},
		}
		res, out, err := runAgyStepWithAuthEscalation(gateCtx, rt, devFlowInput{
			IssueID:      "SAC-410",
			WaitForHuman: true,
		}, st, agyStepSpec{
			Stage:        "design",
			Cycle:        1,
			Model:        "ultra/gemini-4-neon-high",
			Mode:         agyModeAuto,
			Prompt:       "design iOS UX",
			RestoreState: "Planning",
		})
		if err != nil || res.ID != "job-mobbin-recovered" || out.Status != "SUCCESS" {
			t.Fatalf("expected recovery after soft Mobbin auth failure, got res=%+v out=%+v err=%v", res, out, err)
		}
		if len(lin.moves) < 2 || lin.moves[0].state != "Needs Human" || !strings.Contains(lin.moves[0].comment.Body, "./deploy/sync-mobbin-oauth.sh") {
			t.Fatalf("expected Mobbin escalation move, got %+v", lin.moves)
		}
	})

	t.Run("status SUCCESS with stderr refresh_token_already_used escalates on pr-feedback and supports abort", func(t *testing.T) {
		lin := &fakeLinearClient{}
		sb := &fakeSandboxRunner{
			runFn: func(_ recordedSandboxCall) (microvm.Result, error) {
				return microvm.Result{
					ID:     "job-pr-feedback-mobbin-err",
					State:  "completed",
					Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Done without Mobbin."}),
					Stderr: `mcp[mobbin] Post "https://api.mobbin.com/mcp": oauth2: cannot fetch token: refresh_token_already_used`,
				}, nil
			},
		}
		rt := devFlowRuntime{sandbox: sb, linear: lin, prompts: mustTestPrompts(t)}
		gateCtx := &fakeDurableContext{
			waitResults: []humanGateResponse{{IssueID: "SAC-410", Gate: "auth", Action: "abort", Feedback: "cancelled"}},
		}
		st := iosMobbinDevFlowState()

		_, _, err := runAgyStepWithAuthEscalation(gateCtx, rt, devFlowInput{
			IssueID:      "SAC-410",
			WaitForHuman: true,
		}, st, agyStepSpec{
			Stage:        "pr-feedback",
			Cycle:        1,
			Model:        "ultra/gemini-4-neon-high",
			Mode:         agyModeAuto,
			Prompt:       "address PR feedback",
			RestoreState: "In Progress",
		})
		if err == nil || !strings.Contains(err.Error(), "aborted at auth escalation") {
			t.Fatalf("expected abort error, got %v", err)
		}
		if len(lin.moves) != 1 || lin.moves[0].state != "Needs Human" || !strings.Contains(lin.moves[0].comment.Body, "./deploy/sync-mobbin-oauth.sh") {
			t.Fatalf("expected Needs Human move with Mobbin comment, got %+v", lin.moves)
		}
	})
}

func TestHatchetMacSandboxRunnerDesiredLabelsAndGitFallback(t *testing.T) {
	reg := newMacJobWorkerRegistry()
	runner := hatchetMacSandboxRunner{workers: reg}

	t.Run("fresh step prefers local tier with weight 100", func(t *testing.T) {
		labels := runner.desiredSandboxLabels("")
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
		labels := runner.desiredSandboxLabels("job-prev-1")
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
		if got := runner.desiredReadLogLabels("unknown-job"); got != nil {
			t.Fatalf("desiredReadLogLabels(unknown) = %+v, want nil", got)
		}
		labels := runner.desiredReadLogLabels("job-prev-1")
		if len(labels) != 1 {
			t.Fatalf("read-log labels len = %d, want 1 (%+v)", len(labels), labels)
		}
		wid := labels["worker_id"]
		if wid == nil || wid.Value != "cloud-nomac-abc123" || !wid.Required || wid.Weight != 100 {
			t.Fatalf("read-log worker_id = %+v, want {Value:cloud-nomac-abc123 Required:true Weight:100}", wid)
		}
	})

	t.Run("withCodeRunner wires Git fallback fields onto hatchetMacSandboxRunner", func(t *testing.T) {
		rt := devFlowRuntime{
			macosSandbox: hatchetMacSandboxRunner{workers: reg},
		}
		state := devFlowState{
			IssueID:      "SAC-451",
			Repo:         "sachin/hatchery-ios-test",
			CodeRunner:   "macos",
			DeveloperDir: "/Applications/Xcode.app/Contents/Developer",
			GitProvider:  "forgejo",
			GitRemote:    "https://homedesktop.tailde98db.ts.net/sachin/hatchery-ios-test.git",
			Branch:       "hatchery/sac-451",
			BaseBranch:   "main",
		}
		codeRT, err := rt.withCodeRunner(state)
		if err != nil {
			t.Fatalf("withCodeRunner error = %v", err)
		}
		mac, ok := codeRT.sandbox.(hatchetMacSandboxRunner)
		if !ok {
			t.Fatalf("codeRT.sandbox type = %T, want hatchetMacSandboxRunner", codeRT.sandbox)
		}
		if mac.gitRemote != state.GitRemote ||
			mac.gitBranch != state.Branch ||
			mac.gitBaseBranch != state.BaseBranch ||
			mac.gitCredential != microvm.CredentialForgejo ||
			mac.workers != reg {
			t.Fatalf("wired mac runner = %+v, want remote=%q branch=%q base=%q cred=%q shared registry",
				mac, state.GitRemote, state.Branch, state.BaseBranch, microvm.CredentialForgejo)
		}
	})
}
