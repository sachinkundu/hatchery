package devflow

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/models"
	"hatchery/internal/prompts"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
)

func buildTestDemoBundleB64(t *testing.T, files map[string][]byte) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, data := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0644,
			Size: int64(len(data)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %s: %v", name, err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatalf("write tar body %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestDevFlowPlanDemoValidationRetryAndExhaustion(t *testing.T) {
	t.Run("retries validation failure and succeeds on cycle 2", func(t *testing.T) {
		var modelsUsed []string
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "plan-demo":
					modelsUsed = append(modelsUsed, call.Req.Model)
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Drafted demo-plan.md"})}, nil
				case "demo-plan-validate":
					if call.Cycle == 1 {
						return microvm.Result{ID: id, State: "failed", Stderr: "missing or empty openspec/changes/sac-400/demo-plan.md"}, errors.New("exit status 1")
					}
					return microvm.Result{ID: id, State: "completed"}, nil
				default:
					t.Fatalf("unexpected stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-400",
				Title:          "Demo plan retry",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				WorkspaceJobID: "job-specs-1",
			},
		}
		rt := workflowrt.Runtime{Sandbox: sb, Prompts: flowtest.MustTestPrompts(t)}
		in := workflowrt.DevFlowInput{IssueID: "SAC-400", MaxPlanCycles: 3}

		state, err := handlePlanDemo(ctx, in, nil, rt)
		if err != nil {
			t.Fatalf("handlePlanDemo: %v", err)
		}
		if state.DemoPlanCycles != 2 || !slices.Contains(state.Trace, "demo-plan-validate:1:revise") || !slices.Contains(state.Trace, "demo-plan-validate:2:pass") {
			t.Fatalf("unexpected plan-demo state: %+v", state)
		}
		if len(modelsUsed) != 2 || modelsUsed[0] != workflowrt.DefaultPlanReviewModel || modelsUsed[0] == workflowrt.DefaultImplModel {
			t.Fatalf("expected non-implementer model %q for plan-demo, got %v", workflowrt.DefaultPlanReviewModel, modelsUsed)
		}
	})

	t.Run("fails when demo-plan validation never passes", func(t *testing.T) {
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				if call.Stage == "demo-plan-validate" {
					return microvm.Result{ID: "job-val", State: "failed", Stderr: "modified file outside openspec/"}, errors.New("exit status 1")
				}
				return microvm.Result{ID: "job-plan", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "ok"})}, nil
			},
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{IssueID: "SAC-401", Repo: "sachin/hatchery-test", WorkspaceJobID: "job-specs-1"},
		}
		rt := workflowrt.Runtime{Sandbox: sb, Prompts: flowtest.MustTestPrompts(t)}
		if _, err := handlePlanDemo(ctx, workflowrt.DevFlowInput{IssueID: "SAC-401", MaxPlanCycles: 2}, nil, rt); err == nil || !strings.Contains(err.Error(), "demo plan validation failed") {
			t.Fatalf("expected validation failure after 2 cycles, got %v", err)
		}
	})
}

func TestDevFlowDemoVerificationLoopFailuresAndRecovery(t *testing.T) {
	var demoVerifyModels []string
	var implPrompts []string

	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "code-review":
				// Code review approves every cycle so we isolate demo-run and demo-verify loop gating.
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"code looks clean"}`}),
				}, nil
			case "demo-run":
				if call.Cycle == 1 {
					return microvm.Result{ID: id, State: "failed", Stderr: "missing or empty .hatchery/demo/run.sh"}, errors.New("exit status 1")
				}
				return microvm.Result{ID: id, State: "completed"}, nil
			case "demo-verify":
				demoVerifyModels = append(demoVerifyModels, call.Req.Model)
				if call.Cycle == 2 {
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"revise","summary":"demo.md brags about unit tests","feedback":"Remove go test counts and show visual CLI screenshot"}`}),
					}, nil
				}
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Visual demo satisfies demo-plan.md"}`}),
				}, nil
			case "implement":
				implPrompts = append(implPrompts, call.Req.Command)
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Updated demo"})}, nil
			case "push-pr":
				return microvm.Result{ID: id, State: "completed", Stdout: fmt.Sprintf("HEAD_SHA=sha%d\n", call.Cycle)}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	fg := &flowtest.FakeForgeProvider{}
	rt := workflowrt.Runtime{
		Sandbox: sb,
		Prompts: flowtest.MustTestPrompts(t),
		Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
	}
	ctx := &flowtest.FakeDurableContext{
		ParentState: workflowrt.DevFlowState{
			IssueID:        "SAC-402",
			Title:          "Demo verification loop",
			GitProvider:    "forgejo",
			GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
			Repo:           "sachin/hatchery-test",
			BaseBranch:     "main",
			Branch:         "hatchery/sac-402",
			PRNumber:       18,
			WorkspaceJobID: "job-push-pr-1",
			ImplCycles:     1,
		},
	}

	state, err := handleCodeReview(ctx, workflowrt.DevFlowInput{IssueID: "SAC-402", MaxImplCycles: 3}, nil, rt)
	if err != nil {
		t.Fatalf("handleCodeReview: %v", err)
	}
	if state.ImplCycles != 3 || state.ReviewVerdict != "approve" || state.DemoVerdict != "approve" {
		t.Fatalf("unexpected state after 3 cycles: %+v", state)
	}
	// Cycle 1 skipped demo-verify LLM call because demo-run failed; cycles 2 & 3 called demo-verify on non-implementer model.
	if len(demoVerifyModels) != 2 || demoVerifyModels[0] != workflowrt.DefaultPlanReviewModel || len(implPrompts) != 2 {
		t.Fatalf("demoVerifyModels=%v implPrompts=%d", demoVerifyModels, len(implPrompts))
	}
	if !slices.Contains(state.Trace, "demo-run:1:fail") || !slices.Contains(state.Trace, "demo-verify:2:revise") || !slices.Contains(state.Trace, "demo-verify:3:approve") {
		t.Fatalf("unexpected trace: %v", state.Trace)
	}
	if len(fg.SubmittedReviews) != 0 {
		t.Fatalf("expected zero automated PR review comments in dev-flow, got %d", len(fg.SubmittedReviews))
	}
}

func TestDevFlowPublishDemoToPRAndFeedbackRefresh(t *testing.T) {
	bundleV1 := buildTestDemoBundleB64(t, map[string][]byte{
		"demo.md":          []byte("## Visual Demo v1\n\n![CLI Output](assets/cli.png)\n\n![Walkthrough](assets/flow.mp4)\n"),
		"assets/cli.png":   []byte("png-v1-bytes"),
		"assets/flow.mp4":  []byte("mp4-v1-bytes"),
		"../escape.png":    []byte("ignored-traversal"),
		"assets/notes.txt": []byte("ignored-non-media"),
	})
	bundleV2 := buildTestDemoBundleB64(t, map[string][]byte{
		"demo.md":           []byte("## Visual Demo v2\n\n![Updated CLI](./assets/cli-v2.png)\n"),
		"assets/cli-v2.png": []byte("png-v2-bytes"),
	})

	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	fg := &flowtest.FakeForgeProvider{
		PRResp: forge.PullRequest{Number: 22, HTMLURL: "https://forgejo.local/sachin/hatchery-test/pulls/22", HeadSHA: "sha-init", State: "open"},
		ActivitySteps: []forge.PRActivity{
			{
				PR: forge.PullRequest{Number: 22, State: "open", HeadSHA: "sha-init"},
				Reviews: []forge.PRReview{
					{ID: 1, Author: "sachin", State: forge.ReviewStateRequestChanges, Body: "Make output prettier", SubmittedAt: t0},
				},
			},
			{
				PR: forge.PullRequest{Number: 22, State: "open", HeadSHA: "sha-fb-1"},
				Reviews: []forge.PRReview{
					{ID: 1, Author: "sachin", State: forge.ReviewStateRequestChanges, Body: "Make output prettier", SubmittedAt: t0},
					{ID: 2, Author: "sachin", State: forge.ReviewStateApproved, Body: "Awesome demo!", SubmittedAt: t0.Add(time.Minute)},
				},
			},
		},
	}

	bundleCalls := 0
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "demo-bundle":
				bundleCalls++
				if bundleCalls == 1 {
					return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_BUNDLE_B64=" + bundleV1 + "\n"}, nil
				}
				return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_BUNDLE_B64=" + bundleV2 + "\n"}, nil
			case "pr-feedback":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Updated formatting and refreshed demo."})}, nil
			case "code-review", "demo-verify":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"ok"}`})}, nil
			case "demo-run":
				return microvm.Result{ID: id, State: "completed"}, nil
			case "push-pr-feedback":
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha-fb-1\n"}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{
		Sandbox: sb,
		Linear:  &flowtest.FakeLinearClient{},
		Prompts: flowtest.MustTestPrompts(t),
		Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
	}
	ctx := &flowtest.FakeDurableContext{
		ParentState: workflowrt.DevFlowState{
			IssueID:        "SAC-403",
			IssueURL:       "https://linear.app/sachin/issue/SAC-403",
			Title:          "Visual PR demo",
			GitProvider:    "forgejo",
			GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
			Repo:           "sachin/hatchery-test",
			BaseBranch:     "main",
			Branch:         "hatchery/sac-403",
			ProposalPRURL:  "https://forgejo.local/sachin/hatchery-test/pulls/20",
			DesignPRURL:    "https://forgejo.local/sachin/hatchery-test/pulls/21",
			PRNumber:       22,
			PRURL:          "https://forgejo.local/sachin/hatchery-test/pulls/22",
			HeadSHA:        "sha-init",
			WorkspaceJobID: "job-ci-1",
		},
	}

	state, err := handlePRReview(ctx, workflowrt.DevFlowInput{IssueID: "SAC-403", BotUsername: "hatchery-bot", WaitForHuman: true}, nil, rt)
	if err != nil {
		t.Fatalf("handlePRReview: %v", err)
	}
	if !state.PRApproved || len(fg.UpdatedPRBodies) != 2 || len(fg.UploadedAttachments) != 2 {
		t.Fatalf("expected 2 PR body updates and 2 attachment replacements, got bodies=%d attachments=%d", len(fg.UpdatedPRBodies), len(fg.UploadedAttachments))
	}

	// Verify initial PR body has rewritten Forgejo attachment URLs (image inline, video link) + compact footer.
	body1 := fg.UpdatedPRBodies[0]
	for _, want := range []string{
		"## Visual Demo v1",
		"![CLI Output](https://forgejo.local/attachments/cli.png)",
		"[Walkthrough](https://forgejo.local/attachments/flow.mp4)",
		"[Linear SAC-403](https://linear.app/sachin/issue/SAC-403)",
		"[Proposal PR](https://forgejo.local/sachin/hatchery-test/pulls/20)",
		"[Design PR](https://forgejo.local/sachin/hatchery-test/pulls/21)",
	} {
		if !strings.Contains(body1, want) {
			t.Errorf("initial PR body missing %q:\n%s", want, body1)
		}
	}
	if len(fg.UploadedAttachments[0]) != 2 {
		t.Fatalf("expected traversal and non-media entries filtered out, got %d assets", len(fg.UploadedAttachments[0]))
	}

	// Verify refreshed PR body after human REQUEST_CHANGES round.
	body2 := fg.UpdatedPRBodies[1]
	if !strings.Contains(body2, "## Visual Demo v2") || !strings.Contains(body2, "![Updated CLI](https://forgejo.local/attachments/cli-v2.png)") {
		t.Fatalf("refreshed PR body missing v2 screenshot:\n%s", body2)
	}
	if len(fg.PRComments) != 1 || !strings.Contains(fg.PRComments[0], "visual demo in the PR description has been refreshed") {
		t.Fatalf("expected concise demo-refreshed PR reply, got: %+v", fg.PRComments)
	}
}

func TestDevFlowPublishDemo_UnsupportedAttachmentsAndGitExclusions(t *testing.T) {
	bundle := buildTestDemoBundleB64(t, map[string][]byte{
		"demo.md":         []byte("## Demo\n\n![Shot](.hatchery/demo/assets/shot.png)\n"),
		"assets/shot.png": []byte("png-data"),
	})
	fg := &flowtest.FakeForgeProvider{
		ReplaceAttachErr: forge.ErrAttachmentsUnsupported,
	}
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
			return microvm.Result{ID: "job-bundle-1", State: "completed", Stdout: "DEMO_BUNDLE_B64=" + bundle + "\n"}, nil
		},
	}
	ctx := &flowtest.FakeDurableContext{}
	state := workflowrt.DevFlowState{
		IssueID:        "SAC-404",
		GitProvider:    "github",
		Repo:           "acme/app",
		PRNumber:       9,
		WorkspaceJobID: "job-1",
	}
	published, err := publishDemoToPR(ctx, workflowrt.Runtime{Sandbox: sb}, fg, &state)
	if err != nil || !published || len(fg.UpdatedPRBodies) != 1 {
		t.Fatalf("publishDemoToPR(github) = (%v, %v), bodies=%d", published, err, len(fg.UpdatedPRBodies))
	}
	if strings.Contains(fg.UpdatedPRBodies[0], ".hatchery/demo/assets/shot.png") || !strings.Contains(fg.UpdatedPRBodies[0], "binary attachments unsupported") {
		t.Fatalf("expected stripped local media link fallback, got:\n%s", fg.UpdatedPRBodies[0])
	}

	// Verify repo-pollution workarounds (.git/info/exclude, :!.hatchery, git rm --cached) are removed from clone and every push helper.
	for name, cmd := range map[string]string{
		"clone":            workflowrt.BuildCloneCommand("https://git.local/r.git", "main", "hatchery/sac-1", "", ""),
		"code-checkout":    workflowrt.BuildCodeCheckoutCommand("https://git.local/r.git", "hatchery/sac-1", "", "", ""),
		"push-pr":          workflowrt.BuildPushPRCommand("hatchery/sac-1", "SAC-1", "Demo"),
		"push-ci-fix":      workflowrt.BuildPushCIFixCommand("hatchery/sac-1", "SAC-1", 1),
		"push-pr-feedback": workflowrt.BuildPushPRFeedbackCommand("hatchery/sac-1", "SAC-1", 1),
	} {
		for _, forbidden := range []string{".git/info/exclude", ":!.hatchery", "git rm -rf --cached", ".hatchery/"} {
			if strings.Contains(cmd, forbidden) {
				t.Errorf("%s command still contains forbidden repo-pollution hack %q:\n%s", name, forbidden, cmd)
			}
		}
		if strings.HasPrefix(name, "push-") && !strings.Contains(cmd, `"${HATCHERY_GIT_BIN:?HATCHERY_GIT_BIN must be set}" git 'commit-push'`) {
			t.Errorf("%s command missing typed gitctrl commit-push:\n%s", name, cmd)
		}
	}
}

func TestDevFlowDemoMacOSHygieneAndChunkedLogRead(t *testing.T) {
	bundleCmd := buildDemoBundleCommand()
	if !strings.Contains(bundleCmd, `COPYFILE_DISABLE=1 tar -czf "$tmp_tar"`) || !strings.Contains(bundleCmd, `set -- "$@" assets`) {
		t.Fatalf("buildDemoBundleCommand missing zsh-safe tar invocation:\n%s", bundleCmd)
	}
	if cmd := buildDemoReplayCommand(); !strings.Contains(cmd, "! -name '.*'") {
		t.Fatalf("buildDemoReplayCommand missing dotfile exclusion:\n%s", cmd)
	}

	// Execute buildDemoBundleCommand under both /bin/sh and /bin/zsh (when available)
	// to verify zsh's no-word-splitting default does not break tar argument passing.
	workDir := t.TempDir()
	scratchDir := t.TempDir()
	assetsDir := filepath.Join(scratchDir, "demo", "assets")
	if err := os.MkdirAll(assetsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratchDir, "demo", "demo.md"), []byte("## iOS Studio\n\n![Home](assets/studio-positive.png)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assetsDir, "studio-positive.png"), []byte("png-sim-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	shells := []struct {
		name string
		bin  string
		flag string
	}{
		{name: "sh", bin: "/bin/sh", flag: "-c"},
	}
	if _, err := os.Stat("/bin/zsh"); err == nil {
		shells = append(shells, struct {
			name string
			bin  string
			flag string
		}{name: "zsh", bin: "/bin/zsh", flag: "-lc"})
	}
	for _, sh := range shells {
		t.Run("bundle-exec-"+sh.name, func(t *testing.T) {
			cmd := exec.Command(sh.bin, sh.flag, bundleCmd)
			cmd.Dir = workDir
			cmd.Env = append(os.Environ(), microvm.EnvScratchDir+"="+scratchDir)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s failed: %v\noutput:\n%s", sh.name, err, string(out))
			}
			b64 := parsePrefixedMarker(string(out), "DEMO_BUNDLE_B64=")
			if b64 == "" {
				t.Fatalf("%s output missing DEMO_BUNDLE_B64:\n%s", sh.name, string(out))
			}
			gotBundle, err := unpackDemoBundle(b64)
			if err != nil {
				t.Fatalf("%s unpackDemoBundle: %v", sh.name, err)
			}
			if !strings.Contains(gotBundle.DemoMarkdown, "## iOS Studio") || len(gotBundle.Assets) != 1 || gotBundle.Assets[0].Name != "studio-positive.png" {
				t.Fatalf("%s unpacked unexpected bundle: %+v", sh.name, gotBundle)
			}
		})
	}

	// Verify AppleDouble ._*.png and .DS_Store files are skipped during unpack.
	bundleB64 := buildTestDemoBundleB64(t, map[string][]byte{
		"demo.md":           []byte("## iOS Demo\n\n![Home](assets/home.png)\n"),
		"assets/._home.png": []byte("appledouble-xattr"),
		"assets/.DS_Store":  []byte("finder-junk"),
		"assets/home.png":   []byte("real-png-bytes"),
	})
	bundle, err := unpackDemoBundle(bundleB64)
	if err != nil {
		t.Fatalf("unpackDemoBundle: %v", err)
	}
	if len(bundle.Assets) != 1 || bundle.Assets[0].Name != "home.png" {
		t.Fatalf("expected only home.png asset after skipping dotfiles, got: %+v", bundle.Assets)
	}

	// Verify non-empty DEMO_BUNDLE_B64 missing demo.md fails loudly instead of silently skipping PR body update.
	emptyDemoBundle := buildTestDemoBundleB64(t, map[string][]byte{
		"assets/home.png": []byte("png"),
	})
	sbEmpty := &flowtest.FakeSandboxRunner{
		RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
			return microvm.Result{ID: "job-bundle-empty-md", State: "completed", Stdout: "DEMO_BUNDLE_B64=" + emptyDemoBundle + "\n"}, nil
		},
	}
	if _, err := publishDemoToPR(&flowtest.FakeDurableContext{}, workflowrt.Runtime{Sandbox: sbEmpty}, &flowtest.FakeForgeProvider{}, &workflowrt.DevFlowState{
		IssueID:        "SAC-406",
		Repo:           "sachin/hatchery-ios-test",
		PRNumber:       11,
		WorkspaceJobID: "job-1",
	}); err == nil || !strings.Contains(err.Error(), "missing non-empty demo.md") {
		t.Fatalf("expected missing demo.md error, got: %v", err)
	}

	// Verify truncated demo-bundle output returns a clear diagnostic error.
	sbTrunc := &flowtest.FakeSandboxRunner{
		RunFn: func(_ flowtest.RecordedSandboxCall) (microvm.Result, error) {
			return microvm.Result{
				ID:              "job-bundle-trunc",
				State:           "completed",
				Stdout:          "DEMO_BUNDLE_B64=abc\n... [truncated] ...\nxyz",
				StdoutBytes:     10_000_000,
				OutputTruncated: true,
			}, nil
		},
	}
	_, err = publishDemoToPR(&flowtest.FakeDurableContext{}, workflowrt.Runtime{Sandbox: sbTrunc}, &flowtest.FakeForgeProvider{}, &workflowrt.DevFlowState{
		IssueID:        "SAC-405",
		Repo:           "sachin/hatchery-ios-test",
		PRNumber:       10,
		WorkspaceJobID: "job-1",
	})
	if err == nil || !strings.Contains(err.Error(), "demo-bundle output truncated") {
		t.Fatalf("expected truncated demo-bundle error, got: %v", err)
	}

	// Verify readChunkedMacLog reassembles multiple chunks cleanly.
	chunks := []microvm.LogReadResult{
		{Content: "part-1-", NextOffset: 7, EOF: false},
		{Content: "part-2-", NextOffset: 14, EOF: false},
		{Content: "part-3", NextOffset: 20, EOF: true},
	}
	var seenOffsets []int64
	got, err := workflowrt.ReadChunkedMacLog(t.Context(), func(_ context.Context, in microvm.LogReadInput) (microvm.LogReadResult, error) {
		seenOffsets = append(seenOffsets, in.Offset)
		if in.Limit != microvm.DefaultLogReadChunkBytes {
			t.Fatalf("chunk limit = %d, want %d", in.Limit, microvm.DefaultLogReadChunkBytes)
		}
		return chunks[len(seenOffsets)-1], nil
	}, "job-1", "stdout.log")
	if err != nil {
		t.Fatalf("readChunkedMacLog: %v", err)
	}
	if got != "part-1-part-2-part-3" || !slices.Equal(seenOffsets, []int64{0, 7, 14}) {
		t.Fatalf("readChunkedMacLog = (%q, offsets=%v)", got, seenOffsets)
	}
}

func TestDevFlowPlanDemoHotReloadsModels(t *testing.T) {
	modelsPath := filepath.Join(t.TempDir(), "models.json")
	cfg := models.DefaultConfig()
	cfg.Envs[models.EnvProd] = models.EnvRouting{ActiveProfile: models.ProfileMeliousReviews}
	saved := flowtest.SaveTestModelsConfig(t, modelsPath, cfg, 0)

	var seenModels []string
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "plan-demo":
				seenModels = append(seenModels, call.Req.Model)
				return microvm.Result{ID: "job-pd", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "ok"})}, nil
			case "demo-plan-validate":
				return microvm.Result{ID: "job-val", State: "completed"}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}
	rt := workflowrt.Runtime{
		Sandbox:    sb,
		Prompts:    flowtest.MustTestPrompts(t),
		ModelsFile: modelsPath,
		WorkerEnv:  models.EnvProd,
	}

	invoke := func() {
		t.Helper()
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
				IssueID:        "SAC-612",
				Title:          "Hot reload plan-demo",
				Repo:           "sachin/hatchery-test",
				BaseBranch:     "main",
				WorkspaceJobID: "job-specs",
			},
		}
		if _, err := handlePlanDemo(ctx, workflowrt.DevFlowInput{IssueID: "SAC-612", MaxPlanCycles: 1}, nil, rt); err != nil {
			t.Fatalf("handlePlanDemo: %v", err)
		}
	}

	invoke()
	cfg.Envs[models.EnvProd] = models.EnvRouting{
		ActiveProfile: models.ProfileAllUltra,
		RoleOverrides: map[string]string{models.RoleDemoPlanner: "ultra/gemini-4-carbon-high"},
	}
	flowtest.SaveTestModelsConfig(t, modelsPath, cfg, saved.Version)
	invoke()

	if !slices.Equal(seenModels, []string{"melious/glm-5.3", "gemini-4-carbon-high"}) {
		t.Fatalf("plan-demo seenModels = %v, want [melious/glm-5.3 gemini-4-carbon-high]", seenModels)
	}
}

func TestDemoVerifyMeliousFlashOpenCodeDispatch(t *testing.T) {
	modelsPath := filepath.Join(t.TempDir(), "models.json")
	cfg := models.DefaultConfig()
	cfg.Envs[models.EnvProd] = models.EnvRouting{ActiveProfile: models.ProfileMeliousReviews}
	flowtest.SaveTestModelsConfig(t, modelsPath, cfg, 0)

	var demoVerifyCall flowtest.RecordedSandboxCall
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			switch call.Stage {
			case "demo-run":
				return microvm.Result{ID: "job-demo-run-1", State: "completed"}, nil
			case "demo-verify":
				demoVerifyCall = call
				return microvm.Result{
					ID:    "job-demo-verify-1",
					State: "completed",
					Stdout: strings.Join([]string{
						`{"type":"step_start","timestamp":1710000000000,"sessionID":"ses_dv_1"}`,
						`{"type":"tool_use","timestamp":1710000000400,"sessionID":"ses_dv_1","part":{"id":"p1","type":"tool","callID":"c1","tool":"read","state":{"status":"completed","input":{"filePath":".hatchery/demo/demo.md"},"output":"# Demo","time":{"start":1710000000200,"end":1710000000400}}}}`,
						`{"type":"text","timestamp":1710000001000,"sessionID":"ses_dv_1","part":{"id":"p2","type":"text","text":"` + "```json\\n{\\\"verdict\\\":\\\"approve\\\",\\\"summary\\\":\\\"Screenshot matches demo-plan.md\\\"}\\n```" + `"}}`,
						`{"type":"step_finish","timestamp":1710000001500,"sessionID":"ses_dv_1","part":{"id":"p3","type":"step-finish","reason":"stop","tokens":{"input":800,"output":35}}}`,
					}, "\n"),
				}, nil
			default:
				t.Fatalf("unexpected stage %q", call.Stage)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{
		Sandbox:    sb,
		Prompts:    flowtest.MustTestPrompts(t),
		ModelsFile: modelsPath,
		WorkerEnv:  models.EnvProd,
	}
	resolvedIn, err := rt.ResolveDevFlowInput(workflowrt.DevFlowInput{IssueID: "SAC-442", Repo: "sachin/hatchery-test"}, "sachin/hatchery-test")
	if err != nil {
		t.Fatalf("resolveDevFlowInput: %v", err)
	}
	st := &workflowrt.DevFlowState{
		IssueID:        "SAC-442",
		Repo:           "sachin/hatchery-test",
		WorkspaceJobID: "job-impl-1",
	}
	verdict, err := runSandboxedDemoVerify(&flowtest.FakeDurableContext{}, rt, resolvedIn, st, 1, "In Progress")
	if err != nil {
		t.Fatalf("runSandboxedDemoVerify: %v", err)
	}
	if verdict.Verdict != "approve" || verdict.Summary != "Screenshot matches demo-plan.md" {
		t.Fatalf("unexpected demo-verify verdict: %+v", verdict)
	}
	if demoVerifyCall.Req.Model != "melious/glm-5.3-flash" {
		t.Fatalf("demo-verify req.Model = %q, want melious/glm-5.3-flash", demoVerifyCall.Req.Model)
	}
	if !slices.Equal(demoVerifyCall.Req.Credentials, []string{microvm.CredentialMelious}) {
		t.Fatalf("demo-verify req.Credentials = %v, want [%s]", demoVerifyCall.Req.Credentials, microvm.CredentialMelious)
	}
	if !strings.Contains(demoVerifyCall.Req.Command, "--agent reviewer") || !strings.Contains(demoVerifyCall.Req.Command, `opencode "$@"`) {
		t.Fatalf("demo-verify command should invoke opencode reviewer:\n%s", demoVerifyCall.Req.Command)
	}
	promptText := flowtest.DecodePromptFromCommand(t, demoVerifyCall.Req.Command)
	if !strings.Contains(promptText, "## Required JSON Output Contract") || !strings.Contains(promptText, workflowrt.ReviewVerdictSchema) {
		t.Fatalf("demo-verify prompt missing strict JSON schema contract:\n%s", promptText)
	}

	// Modality guardrail: text-only melious/glm-5.3 must fail closed on demo-verify.
	if _, _, err := workflowrt.RunAgyStepWithAuthEscalation(&flowtest.FakeDurableContext{}, rt, resolvedIn, st, workflowrt.AgyStepSpec{
		Stage:  "demo-verify",
		Cycle:  1,
		Model:  "melious/glm-5.3",
		Mode:   workflowrt.AgyModePlan,
		Prompt: "verify screenshot",
	}); err == nil || !strings.Contains(err.Error(), "image") {
		t.Fatalf("expected modality error for text-only model on demo-verify, got: %v", err)
	}
}

func TestVisualBundleParameterizedExtractionAndInlineWebP(t *testing.T) {
	if maxDemoAssets != 32 {
		t.Fatalf("maxDemoAssets = %d, want 32", maxDemoAssets)
	}

	// Verify prefix stripping for demo, proposal, design, and relative asset paths.
	cases := []struct {
		raw  string
		want string
		ok   bool
	}{
		{raw: "./assets/board.png", want: "board.png", ok: true},
		{raw: ".hatchery/demo/assets/cli.png", want: "cli.png", ok: true},
		{raw: ".hatchery/design/proposal/assets/explore-a.png", want: "explore-a.png", ok: true},
		{raw: ".hatchery/design/design/assets/sheet-motion.webp", want: "sheet-motion.webp", ok: true},
		{raw: "./.hatchery/design/design/assets/icon.svg", want: "icon.svg", ok: true},
		{raw: "assets/flow.mov", want: "flow.mov", ok: true},
		{raw: "https://mobbin.com/screens/123.png", want: "", ok: false},
		{raw: "http://example.com/a.webp", want: "", ok: false},
		{raw: "data:image/png;base64,abc", want: "", ok: false},
		{raw: "../escape.png", want: "", ok: false},
		{raw: "assets/nested/dir.png", want: "", ok: false},
		{raw: "assets/notes.txt", want: "", ok: false},
	}
	for _, tc := range cases {
		got, ok := extractLocalVisualAssetName(tc.raw)
		if got != tc.want || ok != tc.ok {
			t.Errorf("extractLocalVisualAssetName(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}

	// Verify buildVisualBundleCommand + real shell execution for proposal walkthrough.md + 7 assets.
	spec := designVisualBundleSpec("proposal")
	bundleCmd := buildVisualBundleCommand(spec)
	workDir := t.TempDir()
	scratchDir := t.TempDir()
	assetsDir := filepath.Join(scratchDir, "design", "proposal", "assets")
	if err := os.MkdirAll(assetsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	walkthrough := strings.Join([]string{
		"## Proposal Exploration",
		"![Option A]($HATCHERY_SCRATCH_DIR/design/proposal/assets/01-option-a.png)",
		"![Option B](assets/02-option-b.jpg)",
		"![Option C](./assets/03-option-c.jpeg)",
		"![Icons](assets/04-icons.svg)",
		"![State Loop](assets/05-state.gif)",
		"![Spring Motion]($HATCHERY_SCRATCH_DIR/design/proposal/assets/06-spring-motion.webp)",
		"![Reference](https://mobbin.com/screens/ios-home.png)",
	}, "\n\n")
	if err := os.WriteFile(filepath.Join(scratchDir, "design", "proposal", "walkthrough.md"), []byte(walkthrough), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"01-option-a.png",
		"02-option-b.jpg",
		"03-option-c.jpeg",
		"04-icons.svg",
		"05-state.gif",
		"06-spring-motion.webp",
		"07-overflow.png",
	} {
		if err := os.WriteFile(filepath.Join(assetsDir, name), []byte("bytes-"+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cmd := exec.Command("/bin/sh", "-c", bundleCmd)
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(), microvm.EnvScratchDir+"="+scratchDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sh buildVisualBundleCommand failed: %v\n%s", err, string(out))
	}
	b64 := parsePrefixedMarker(string(out), spec.MarkerPrefix)
	if b64 == "" {
		t.Fatalf("missing %s marker in output:\n%s", spec.MarkerPrefix, string(out))
	}
	bundle, err := unpackVisualBundle(b64, spec.MarkdownFile)
	if err != nil {
		t.Fatalf("unpackVisualBundle: %v", err)
	}
	if len(bundle.Assets) != 7 {
		t.Fatalf("expected all 7 assets unpacked without silent truncation, got %d: %+v", len(bundle.Assets), bundle.Assets)
	}

	// Verify exceeding maxDemoAssets returns an explicit error instead of silently dropping files.
	overflowFiles := map[string][]byte{
		"walkthrough.md": []byte("## Overflow\n"),
	}
	for i := 1; i <= maxDemoAssets+1; i++ {
		overflowFiles[fmt.Sprintf("assets/%02d-board.png", i)] = []byte("png")
	}
	if _, err := unpackVisualBundle(buildTestDemoBundleB64(t, overflowFiles), "walkthrough.md"); err == nil || !strings.Contains(err.Error(), "exceeds max") {
		t.Fatalf("expected explicit error when bundle exceeds maxDemoAssets, got: %v", err)
	}

	// Verify uploadAndRewriteVisualAssets keeps inline image syntax for .png/.jpg/.jpeg/.svg/.gif/.webp and converts videos.
	fg := &flowtest.FakeForgeProvider{}
	rewritten, err := uploadAndRewriteVisualAssets(&flowtest.FakeDurableContext{}, fg, "sachin/hatchery-ios-test", "forgejo", 33, demoBundle{
		DemoMarkdown: walkthrough + "\n\n![Video Clip](assets/clip.mp4)\n\n![WebM Clip](assets/clip.webm)\n\n![MOV Clip](assets/clip.mov)",
		Assets: []forge.AttachmentInput{
			{Name: "01-option-a.png", Data: []byte("1")},
			{Name: "02-option-b.jpg", Data: []byte("2")},
			{Name: "03-option-c.jpeg", Data: []byte("3")},
			{Name: "04-icons.svg", Data: []byte("4")},
			{Name: "05-state.gif", Data: []byte("5")},
			{Name: "06-spring-motion.webp", Data: []byte("6")},
			{Name: "clip.mp4", Data: []byte("7")},
			{Name: "clip.webm", Data: []byte("8")},
			{Name: "clip.mov", Data: []byte("9")},
		},
	})
	if err != nil {
		t.Fatalf("uploadAndRewriteVisualAssets: %v", err)
	}
	for _, want := range []string{
		"![Option A](https://forgejo.local/attachments/01-option-a.png)",
		"![Option B](https://forgejo.local/attachments/02-option-b.jpg)",
		"![Option C](https://forgejo.local/attachments/03-option-c.jpeg)",
		"![Icons](https://forgejo.local/attachments/04-icons.svg)",
		"![State Loop](https://forgejo.local/attachments/05-state.gif)",
		"![Spring Motion](https://forgejo.local/attachments/06-spring-motion.webp)",
		"![Reference](https://mobbin.com/screens/ios-home.png)",
		"[Video Clip](https://forgejo.local/attachments/clip.mp4)",
		"[WebM Clip](https://forgejo.local/attachments/clip.webm)",
		"[MOV Clip](https://forgejo.local/attachments/clip.mov)",
	} {
		if !strings.Contains(rewritten, want) {
			t.Errorf("rewritten markdown missing %q:\n%s", want, rewritten)
		}
	}
	for _, forbidden := range []string{"![Video Clip]", "![WebM Clip]", "![MOV Clip]"} {
		if strings.Contains(rewritten, forbidden) {
			t.Errorf("video asset should not remain inline image %q:\n%s", forbidden, rewritten)
		}
	}

	// Verify empty bundle directory emits VISUAL_BUNDLE_EMPTY=true.
	emptyCmd := exec.Command("/bin/sh", "-c", bundleCmd)
	emptyCmd.Dir = t.TempDir()
	emptyCmd.Env = append(os.Environ(), microvm.EnvScratchDir+"="+t.TempDir())
	emptyOut, err := emptyCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("empty visual bundle command failed: %v\n%s", err, string(emptyOut))
	}
	if !workflowrt.ParseBoolMarker(string(emptyOut), "VISUAL_BUNDLE_EMPTY=") {
		t.Fatalf("expected VISUAL_BUNDLE_EMPTY=true, got:\n%s", string(emptyOut))
	}
}

func TestDevFlowPromptDataPropagatesIOSUIDesignAndApprovedMockups(t *testing.T) {
	renderer := flowtest.MustTestPrompts(t)

	t.Run("iOS Mobbin enabled with approved design mockups", func(t *testing.T) {
		cols := []string{"Polestr UI & Motion References", "iOS Motion"}
		st := workflowrt.DevFlowState{
			IssueID:          "SAC-415",
			Title:            "Interactive Streak Sheet",
			IssueDescription: "Build streak sheet with SwiftUI spring and haptics",
			Repo:             "sachin/polestr",
			BaseBranch:       "main",
			Branch:           "hatchery/sac-415",
			PRURL:            "https://forgejo.local/sachin/polestr/pulls/42",
			CodeRunner:       "macos",
			VerifyCommand:    "swift test",
			UIDesign: linear.UIDesignConfig{
				Enabled:           true,
				Platform:          linear.UIPlatformIOS,
				Provider:          linear.UIProviderMobbin,
				DesignSystemPath:  "docs/design-system.md",
				MobbinCollections: cols,
			},
			HasApprovedDesignMockups: true,
		}

		dp := st.DemoPlannerPromptData("add dark mode state")
		impl := st.ImplementerPromptData("tighten spring bounce")
		fb := st.PRFeedbackPromptData("try segmented control", "fix spacing", "re-record clip")
		dv := st.DemoVerifierPromptData(2)

		// Mutate original state slice to confirm defensive slices.Clone isolation.
		st.UIDesign.MobbinCollections[0] = "MUTATED"
		wantCols := []string{"Polestr UI & Motion References", "iOS Motion"}

		if !dp.UIDesignEnabled || dp.DesignSystemPath != "docs/design-system.md" || !slices.Equal(dp.MobbinCollections, wantCols) || !dp.HasApprovedDesignMockups {
			t.Fatalf("unexpected DemoPlannerData UI design fields: %+v", dp)
		}
		if !impl.UIDesignEnabled || impl.DesignSystemPath != "docs/design-system.md" || !slices.Equal(impl.MobbinCollections, wantCols) || !impl.HasApprovedDesignMockups {
			t.Fatalf("unexpected ImplementerData UI design fields: %+v", impl)
		}
		if !fb.UIDesignEnabled || fb.DesignSystemPath != "docs/design-system.md" || !slices.Equal(fb.MobbinCollections, wantCols) || !fb.HasApprovedDesignMockups {
			t.Fatalf("unexpected PRFeedbackData UI design fields: %+v", fb)
		}
		if !dv.UIDesignEnabled || dv.DesignSystemPath != "docs/design-system.md" || !slices.Equal(dv.MobbinCollections, wantCols) || !dv.HasApprovedDesignMockups {
			t.Fatalf("unexpected DemoVerifierData UI design fields: %+v", dv)
		}
		if dp.Platform != "ios" || impl.Platform != "ios" || fb.Platform != "ios" || dv.Platform != "ios" {
			t.Fatalf("expected iOS PackContext platform across all 4 prompt structs: dp=%q impl=%q fb=%q dv=%q", dp.Platform, impl.Platform, fb.Platform, dv.Platform)
		}

		// Render all 4 templates end-to-end with populated workflowrt.DevFlowState data.
		dpOut, err := renderer.Render(prompts.DemoPlanner, dp)
		if err != nil || !strings.Contains(dpOut, "$HATCHERY_SCRATCH_DIR/demo/") || !strings.Contains(dpOut, "$HATCHERY_SCRATCH_DIR/design/approved/") || !strings.Contains(dpOut, "## Platform Pack Guidance (platform: ios)") {
			t.Fatalf("Render(DemoPlanner) = (%q, %v)", dpOut, err)
		}
		implOut, err := renderer.Render(prompts.Implementer, impl)
		if err != nil || !strings.Contains(implOut, "$HATCHERY_SCRATCH_DIR/design/approved/walkthrough.md") || !strings.Contains(implOut, "`docs/design-system.md`") || !strings.Contains(implOut, "## Platform Pack Guidance (platform: ios)") {
			t.Fatalf("Render(Implementer) = (%q, %v)", implOut, err)
		}
		fbOut, err := renderer.Render(prompts.PRFeedback, fb)
		if err != nil || !strings.Contains(fbOut, "$HATCHERY_SCRATCH_DIR/design/approved/walkthrough.md") || !strings.Contains(fbOut, "Polestr UI & Motion References") || !strings.Contains(fbOut, "## Platform Pack Guidance (platform: ios)") {
			t.Fatalf("Render(PRFeedback) = (%q, %v)", fbOut, err)
		}
		dvOut, err := renderer.Render(prompts.DemoVerifier, dv)
		if err != nil || !strings.Contains(dvOut, "Criterion 5 — Design Fidelity, Motion Smoothness & Craft") || !strings.Contains(dvOut, "$HATCHERY_SCRATCH_DIR/design/approved/assets/*") || !strings.Contains(dvOut, "## Platform Pack Guidance (platform: ios)") {
			t.Fatalf("Render(DemoVerifier) = (%q, %v)", dvOut, err)
		}
	})

	t.Run("iOS Mobbin enabled with ui_impact false (no approved mockups)", func(t *testing.T) {
		st := workflowrt.DevFlowState{
			IssueID:    "SAC-415",
			Title:      "Headless SwiftData migration",
			Repo:       "sachin/polestr",
			BaseBranch: "main",
			Branch:     "hatchery/sac-415",
			CodeRunner: "macos",
			UIDesign: linear.UIDesignConfig{
				Enabled:          true,
				Platform:         linear.UIPlatformIOS,
				Provider:         linear.UIProviderMobbin,
				DesignSystemPath: "docs/design-system.md",
			},
			HasApprovedDesignMockups: false,
		}

		dp := st.DemoPlannerPromptData("")
		impl := st.ImplementerPromptData("")
		fb := st.PRFeedbackPromptData("looks good", "", "")
		dv := st.DemoVerifierPromptData(1)

		if !dp.UIDesignEnabled || dp.HasApprovedDesignMockups ||
			!impl.UIDesignEnabled || impl.HasApprovedDesignMockups ||
			!fb.UIDesignEnabled || fb.HasApprovedDesignMockups ||
			!dv.UIDesignEnabled || dv.HasApprovedDesignMockups {
			t.Fatalf("expected UIDesignEnabled=true and HasApprovedDesignMockups=false across all 4 prompt structs")
		}

		dvOut, err := renderer.Render(prompts.DemoVerifier, dv)
		if err != nil {
			t.Fatalf("Render(DemoVerifier ui_impact=false) error: %v", err)
		}
		contractPart, packPart, hasPack := strings.Cut(dvOut, "\n\n---\n## Platform Pack Guidance")
		if !hasPack || !strings.Contains(packPart, "(platform: ios)") {
			t.Fatalf("expected iOS Platform Pack Guidance section in DemoVerifier output:\n%s", dvOut)
		}
		if strings.Contains(contractPart, "Criterion 5") || strings.Contains(contractPart, ".hatchery/design/approved") || strings.Contains(contractPart, "$HATCHERY_SCRATCH_DIR/design/approved") {
			t.Fatalf("ui_impact=false DemoVerifier factory contract should omit Criterion 5 and approved mockups:\n%s", contractPart)
		}
	})

	t.Run("non-iOS disabled leaves UIDesignEnabled and HasApprovedDesignMockups false", func(t *testing.T) {
		st := workflowrt.DevFlowState{
			IssueID:    "SAC-415",
			Title:      "Backend queue worker",
			Repo:       "sachin/hatchery-test",
			BaseBranch: "main",
			Branch:     "hatchery/sac-415",
			CodeRunner: "firecracker",
			UIDesign: linear.UIDesignConfig{
				Enabled:           false,
				Platform:          "web",
				Provider:          linear.UIProviderNone,
				DesignSystemPath:  "docs/design-system.md",
				MobbinCollections: []string{"Should Not Appear"},
			},
			HasApprovedDesignMockups: false,
		}

		dp := st.DemoPlannerPromptData("")
		impl := st.ImplementerPromptData("")
		fb := st.PRFeedbackPromptData("rename flag", "", "")
		dv := st.DemoVerifierPromptData(1)

		if dp.UIDesignEnabled || dp.HasApprovedDesignMockups ||
			impl.UIDesignEnabled || impl.HasApprovedDesignMockups ||
			fb.UIDesignEnabled || fb.HasApprovedDesignMockups ||
			dv.UIDesignEnabled || dv.HasApprovedDesignMockups {
			t.Fatalf("expected non-iOS prompt structs to have UIDesignEnabled=false and HasApprovedDesignMockups=false")
		}

		for _, tc := range []struct {
			name prompts.Name
			data any
		}{
			{prompts.DemoPlanner, dp},
			{prompts.Implementer, impl},
			{prompts.PRFeedback, fb},
			{prompts.DemoVerifier, dv},
		} {
			out, err := renderer.Render(tc.name, tc.data)
			if err != nil {
				t.Fatalf("Render(%s non-iOS): %v", tc.name, err)
			}
			if !strings.Contains(out, "## Platform Pack Guidance (platform: default)") {
				t.Errorf("non-iOS %s missing default platform pack guidance:\n%s", tc.name, out)
			}
			for _, forbidden := range []string{"/usr/bin/lockf", "recordVideo", "libwebp", ".hatchery/design/approved", "Criterion 5", "Should Not Appear", "Mobbin"} {
				if strings.Contains(out, forbidden) {
					t.Errorf("non-iOS %s unexpectedly contained %q:\n%s", tc.name, forbidden, out)
				}
			}
		}
	})
}

func TestCodeReviewLoop_DemoOnlyRetrySkipsCodeReviewAndPreservesAssets(t *testing.T) {
	t.Parallel()

	var (
		codeReviewCalls int
		demoRunCmds     []string
		demoVerifyCalls int
	)
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "code-review":
				codeReviewCalls++
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Code is clean"}`})}, nil
			case "demo-run":
				demoRunCmds = append(demoRunCmds, call.Req.Command)
				if call.Cycle == 1 {
					return microvm.Result{ID: id, State: "failed", Stderr: "demo script did not generate non-empty .hatchery/demo/demo.md"}, errors.New("exit 1")
				}
				return microvm.Result{ID: id, State: "completed"}, nil
			case "demo-verify":
				demoVerifyCalls++
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Demo verified"}`})}, nil
			case "implement":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Fixed demo.md"})}, nil
			case "push-pr":
				// Unchanged tracked HeadSHA -> demo-only revision!
				return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=abc1234\n"}, nil
			default:
				t.Fatalf("unexpected sandbox stage %s-%d", call.Stage, call.Cycle)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{
		Sandbox: sb,
		Prompts: flowtest.MustTestPrompts(t),
		Forge:   func(_, _ string) (forge.Provider, error) { return &flowtest.FakeForgeProvider{}, nil },
	}
	in := workflowrt.DevFlowInput{
		IssueID:       "SAC-351",
		MaxImplCycles: 3,
	}.WithDefaults()
	state := &workflowrt.DevFlowState{
		IssueID:        "SAC-351",
		Title:          "Slice 2.3",
		Repo:           "sachin/polestr",
		BaseBranch:     "main",
		Branch:         "hatchery/sac-351",
		HeadSHA:        "abc1234",
		WorkspaceJobID: "job-apply-1",
		ImplCycles:     1,
	}

	if err := runCodeReviewAndReviseLoop(&flowtest.FakeDurableContext{}, rt, in, state); err != nil {
		t.Fatalf("runCodeReviewAndReviseLoop: %v", err)
	}
	if codeReviewCalls != 1 {
		t.Fatalf("codeReviewCalls = %d, want 1 (cycle 2 must skip approved unchanged code)", codeReviewCalls)
	}
	if demoVerifyCalls != 1 {
		t.Fatalf("demoVerifyCalls = %d, want 1", demoVerifyCalls)
	}
	if len(demoRunCmds) != 2 {
		t.Fatalf("len(demoRunCmds) = %d, want 2", len(demoRunCmds))
	}
	if !strings.Contains(demoRunCmds[0], "rm -rf") {
		t.Errorf("cycle 1 demo-run should be clean-slate rm -rf, got:\n%s", demoRunCmds[0])
	}
	if strings.Contains(demoRunCmds[1], "rm -rf") {
		t.Errorf("cycle 2 demo-only retry MUST NOT wipe existing assets with rm -rf, got:\n%s", demoRunCmds[1])
	}
	if !strings.Contains(demoRunCmds[1], "HATCHERY_DEMO_INCREMENTAL=1") {
		t.Errorf("cycle 2 demo-only retry should use incremental mode fallback, got:\n%s", demoRunCmds[1])
	}
	if !slices.Contains(state.Trace, "code-review:2:skip-approved") {
		t.Errorf("expected code-review:2:skip-approved trace marker, got %v", state.Trace)
	}
}

func TestBuildIncrementalDemoReplayCommand_PreservesExistingAssets(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "README.md"}, {"commit", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	scratchDir := t.TempDir()
	assetsDir := filepath.Join(scratchDir, "demo", "assets")
	if err := os.MkdirAll(assetsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	// Script that fails if re-executed, proving incremental mode skips re-running when demo.md + assets already exist.
	if err := os.WriteFile(filepath.Join(scratchDir, "demo", "run.sh"), []byte("#!/bin/sh\necho SHOULD_NOT_RUN >&2; exit 99\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratchDir, "demo", "demo.md"), []byte("# Demo\n![Shot](assets/01.png)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assetsDir, "01.png"), []byte("png-data"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("sh", "-c", buildIncrementalDemoReplayCommand())
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), microvm.EnvScratchDir+"="+scratchDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("incremental demo replay failed unexpectedly: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(assetsDir, "01.png")); err != nil {
		t.Fatalf("expected existing asset 01.png to be preserved: %v", err)
	}
}

func TestCodeReviewLoop_DemoRunsOnlyAfterCodeReviewApproves(t *testing.T) {
	t.Parallel()

	var stages []string
	var demoRunCmds []string
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			stages = append(stages, fmt.Sprintf("%s:%d", call.Stage, call.Cycle))
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "code-review":
				if call.Cycle < 3 {
					return microvm.Result{
						ID:     id,
						State:  "completed",
						Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: fmt.Sprintf(`{"verdict":"revise","summary":"Code needs work (cycle %d)","feedback":"Fix bug %d"}`, call.Cycle, call.Cycle)}),
					}, nil
				}
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Code is clean"}`}),
				}, nil
			case "implement":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Fixed code"})}, nil
			case "push-pr":
				return microvm.Result{ID: id, State: "completed", Stdout: fmt.Sprintf("HEAD_SHA=sha%d\n", call.Cycle)}, nil
			case "demo-run":
				demoRunCmds = append(demoRunCmds, call.Req.Command)
				return microvm.Result{ID: id, State: "completed"}, nil
			case "demo-verify":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Demo verified"}`}),
				}, nil
			default:
				t.Fatalf("unexpected stage %s-%d", call.Stage, call.Cycle)
				return microvm.Result{}, nil
			}
		},
	}

	rt := workflowrt.Runtime{
		Sandbox: sb,
		Prompts: flowtest.MustTestPrompts(t),
		Forge:   func(_, _ string) (forge.Provider, error) { return &flowtest.FakeForgeProvider{}, nil },
	}
	in := workflowrt.DevFlowInput{IssueID: "SAC-601", MaxImplCycles: 4}.WithDefaults()
	state := &workflowrt.DevFlowState{
		IssueID:        "SAC-601",
		Title:          "Demo last ordering",
		Repo:           "sachin/hatchery-test",
		BaseBranch:     "main",
		Branch:         "hatchery/sac-601",
		HeadSHA:        "sha1",
		WorkspaceJobID: "job-apply-1",
		ImplCycles:     1,
	}

	if err := runCodeReviewAndReviseLoop(&flowtest.FakeDurableContext{}, rt, in, state); err != nil {
		t.Fatalf("runCodeReviewAndReviseLoop: %v", err)
	}
	wantStages := []string{
		"code-review:1", "implement:2", "push-pr:2",
		"code-review:2", "implement:3", "push-pr:3",
		"code-review:3", "demo-run:3", "demo-verify:3",
	}
	if !slices.Equal(stages, wantStages) {
		t.Fatalf("stages = %v, want %v", stages, wantStages)
	}
	if len(demoRunCmds) != 1 || !strings.Contains(demoRunCmds[0], "rm -rf") {
		t.Fatalf("expected single clean-slate demo-run after code review approval, got %d cmds", len(demoRunCmds))
	}
}

func TestDemoVerify_NonBlockingFindingsSurfaceToPRWithoutFixLoop(t *testing.T) {
	t.Parallel()

	t.Run("approve with notes warnings and minor findings skips fix loop and publishes to PR", func(t *testing.T) {
		t.Parallel()

		bundle := buildTestDemoBundleB64(t, map[string][]byte{
			"demo.md":           []byte("## Visual Demo\n\n![Screen](assets/screen.png)\n"),
			"assets/screen.png": []byte("png-bytes"),
		})
		var stages []string
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				stages = append(stages, call.Stage)
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "code-review":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Clean"}`})}, nil
				case "demo-run":
					return microvm.Result{ID: id, State: "completed"}, nil
				case "demo-verify":
					resp := flowtest.MustJSON(t, workflowrt.ReviewVerdict{
						Verdict:  "approve",
						Summary:  "Core flows work; minor visual polish notes attached",
						Notes:    []string{"Footer padding is 2pt tighter than mockup"},
						Warnings: []string{"Dark mode contrast on secondary label is slightly low"},
						Findings: []workflowrt.ReviewFinding{
							{Category: "polish", Severity: "minor", Title: "Icon alignment", Message: "Badge icon is 1px off-center"},
						},
					})
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: resp})}, nil
				case "demo-bundle":
					return microvm.Result{ID: id, State: "completed", Stdout: "DEMO_BUNDLE_B64=" + bundle + "\n"}, nil
				default:
					t.Fatalf("unexpected stage %q (expected no automated fix loop)", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}

		fg := &flowtest.FakeForgeProvider{}
		rt := workflowrt.Runtime{
			Sandbox: sb,
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
		}
		in := workflowrt.DevFlowInput{IssueID: "SAC-602", MaxImplCycles: 3}.WithDefaults()
		state := &workflowrt.DevFlowState{
			IssueID:        "SAC-602",
			Title:          "Non-blocking demo notes",
			GitProvider:    "forgejo",
			GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
			Repo:           "sachin/hatchery-test",
			BaseBranch:     "main",
			Branch:         "hatchery/sac-602",
			PRNumber:       42,
			HeadSHA:        "sha1",
			WorkspaceJobID: "job-apply-1",
			ImplCycles:     1,
		}

		if err := runCodeReviewAndReviseLoop(&flowtest.FakeDurableContext{}, rt, in, state); err != nil {
			t.Fatalf("runCodeReviewAndReviseLoop: %v", err)
		}
		if !slices.Equal(stages, []string{"code-review", "demo-run", "demo-verify"}) {
			t.Fatalf("stages = %v, want [code-review demo-run demo-verify]", stages)
		}
		if state.DemoVerdict != "approve" {
			t.Fatalf("DemoVerdict = %q, want approve", state.DemoVerdict)
		}
		if len(state.DemoNotes) != 3 {
			t.Fatalf("DemoNotes = %v, want 3 entries", state.DemoNotes)
		}

		published, err := publishDemoToPR(&flowtest.FakeDurableContext{}, rt, fg, state)
		if err != nil || !published || len(fg.UpdatedPRBodies) != 1 {
			t.Fatalf("publishDemoToPR = (%v, %v), bodies=%d", published, err, len(fg.UpdatedPRBodies))
		}
		prBody := fg.UpdatedPRBodies[0]
		for _, want := range []string{
			"### Demo Verification Notes (Non-Blocking)",
			"Footer padding is 2pt tighter than mockup",
			"Warning: Dark mode contrast on secondary label is slightly low",
			"**[polish/minor]** **Icon alignment**: Badge icon is 1px off-center",
		} {
			if !strings.Contains(prBody, want) {
				t.Errorf("PR body missing %q\ngot:\n%s", want, prBody)
			}
		}
	})

	t.Run("revise with only minor findings auto-approves without fix loop", func(t *testing.T) {
		t.Parallel()

		var stages []string
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				stages = append(stages, call.Stage)
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "code-review":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Clean"}`})}, nil
				case "demo-run":
					return microvm.Result{ID: id, State: "completed"}, nil
				case "demo-verify":
					resp := flowtest.MustJSON(t, workflowrt.ReviewVerdict{
						Verdict: "revise",
						Summary: "Minor caption nit",
						Findings: []workflowrt.ReviewFinding{
							{Category: "copy", Severity: "nit", Message: "Caption could be one sentence shorter"},
						},
					})
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: resp})}, nil
				default:
					t.Fatalf("unexpected stage %q (minor-only demo findings must not trigger fix loop)", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}

		rt := workflowrt.Runtime{Sandbox: sb, Prompts: flowtest.MustTestPrompts(t)}
		in := workflowrt.DevFlowInput{IssueID: "SAC-603", MaxImplCycles: 3}.WithDefaults()
		state := &workflowrt.DevFlowState{
			IssueID:        "SAC-603",
			Repo:           "sachin/hatchery-test",
			BaseBranch:     "main",
			Branch:         "hatchery/sac-603",
			HeadSHA:        "sha1",
			WorkspaceJobID: "job-apply-1",
			ImplCycles:     1,
		}

		if err := runCodeReviewAndReviseLoop(&flowtest.FakeDurableContext{}, rt, in, state); err != nil {
			t.Fatalf("runCodeReviewAndReviseLoop: %v", err)
		}
		if !slices.Equal(stages, []string{"code-review", "demo-run", "demo-verify"}) {
			t.Fatalf("stages = %v, want [code-review demo-run demo-verify]", stages)
		}
		if state.DemoVerdict != "approve" {
			t.Fatalf("DemoVerdict = %q, want approve", state.DemoVerdict)
		}
		if !slices.Contains(state.Trace, "demo-verify:1:non-blocking-approved") {
			t.Fatalf("expected non-blocking-approved trace marker, got %v", state.Trace)
		}
		if len(state.DemoNotes) != 1 || !strings.Contains(state.DemoNotes[0], "Caption could be one sentence shorter") {
			t.Fatalf("DemoNotes = %v, want caption nit note", state.DemoNotes)
		}
	})

	t.Run("blocking demo failure still triggers automated remediation", func(t *testing.T) {
		t.Parallel()

		var stages []string
		var implPrompts []string
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				stages = append(stages, fmt.Sprintf("%s:%d", call.Stage, call.Cycle))
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "code-review":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Clean"}`})}, nil
				case "demo-run":
					return microvm.Result{ID: id, State: "completed"}, nil
				case "demo-verify":
					if call.Cycle == 1 {
						resp := flowtest.MustJSON(t, workflowrt.ReviewVerdict{
							Verdict: "revise",
							Summary: "App crashed on primary action",
							Findings: []workflowrt.ReviewFinding{
								{Category: "crash", Severity: "critical", Message: "App crashes with SIGABRT when tapping Save"},
								{Category: "polish", Severity: "minor", Message: "Minor spacing nit"},
							},
						})
						return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: resp})}, nil
					}
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Crash fixed"}`})}, nil
				case "implement":
					implPrompts = append(implPrompts, flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command))
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Fixed crash"})}, nil
				case "push-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha2\n"}, nil
				default:
					t.Fatalf("unexpected stage %s-%d", call.Stage, call.Cycle)
					return microvm.Result{}, nil
				}
			},
		}

		rt := workflowrt.Runtime{
			Sandbox: sb,
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return &flowtest.FakeForgeProvider{}, nil },
		}
		in := workflowrt.DevFlowInput{IssueID: "SAC-604", MaxImplCycles: 3}.WithDefaults()
		state := &workflowrt.DevFlowState{
			IssueID:        "SAC-604",
			Repo:           "sachin/hatchery-test",
			BaseBranch:     "main",
			Branch:         "hatchery/sac-604",
			HeadSHA:        "sha1",
			WorkspaceJobID: "job-apply-1",
			ImplCycles:     1,
		}

		if err := runCodeReviewAndReviseLoop(&flowtest.FakeDurableContext{}, rt, in, state); err != nil {
			t.Fatalf("runCodeReviewAndReviseLoop: %v", err)
		}
		wantStages := []string{
			"code-review:1", "demo-run:1", "demo-verify:1",
			"implement:2", "push-pr:2",
			"code-review:2", "demo-run:2", "demo-verify:2",
		}
		if !slices.Equal(stages, wantStages) {
			t.Fatalf("stages = %v, want %v", stages, wantStages)
		}
		if len(implPrompts) != 1 || !strings.Contains(implPrompts[0], "App crashes with SIGABRT when tapping Save") {
			t.Fatalf("expected blocking crash finding in implement prompt, got %v", implPrompts)
		}
	})
}

func TestCodeReviewCycleTracker_TestOnlyCommitDoesNotMarkDemoDirty(t *testing.T) {
	t.Parallel()

	var tracker codeReviewCycleTracker
	tracker.lastCodeVerdict = workflowrt.ReviewVerdict{Verdict: "approve"}
	tracker.lastDemoVerdict = workflowrt.ReviewVerdict{Verdict: "approve"}
	tracker.recordRevision("abc1234", "def5678", []string{"Tests/PolestrUITests/PolestrMovePickerUITests.swift"})

	if tracker.pendingDemoDirty || tracker.pendingCleanSlate {
		t.Fatalf("test-only commit must not dirty demo or require clean-slate: demoDirty=%v cleanSlate=%v", tracker.pendingDemoDirty, tracker.pendingCleanSlate)
	}
	if !tracker.pendingCodeDirty {
		t.Fatal("test-only commit should mark codeDirty so code-review inspects test changes")
	}
	if tracker.needsCleanSlateDemo(2, "def5678") {
		t.Fatal("test-only commit must not trigger clean-slate demo-run")
	}

	var codeReviewCalls int
	rt := workflowrt.Runtime{
		Sandbox: &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				if call.Stage == "code-review" {
					codeReviewCalls++
					return microvm.Result{ID: "job-cr-2", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","feedback":"ok"}`})}, nil
				}
				return microvm.Result{}, fmt.Errorf("unexpected stage %s (demo must be skipped)", call.Stage)
			},
		},
		Prompts: flowtest.MustTestPrompts(t),
	}
	st := &workflowrt.DevFlowState{IssueID: "SAC-493", HeadSHA: "def5678"}
	verdict, err := tracker.evaluateDemoVerify(&flowtest.FakeDurableContext{}, rt, workflowrt.DevFlowInput{}.WithDefaults(), st, 2)
	if err != nil {
		t.Fatalf("evaluateDemoVerify: %v", err)
	}
	if verdict.Verdict != "approve" || !slices.Contains(st.Trace, "demo-verify:2:skip-approved") {
		t.Fatalf("expected approved demo skip, got verdict=%+v trace=%v", verdict, st.Trace)
	}
	if codeReviewCalls != 0 {
		t.Fatalf("expected 0 code-review calls in evaluateDemoVerify, got %d", codeReviewCalls)
	}
}

func TestRunCodeReviewAndReviseLoop_SkipsCodeReviewOnDemoOnlyCommit(t *testing.T) {
	var codeReviewCalls, demoVerifyCalls int
	var demoRunCmds []string
	sb := &flowtest.FakeSandboxRunner{
		RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
			id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
			switch call.Stage {
			case "code-review":
				codeReviewCalls++
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","feedback":"clean"}`}),
				}, nil
			case "demo-run":
				demoRunCmds = append(demoRunCmds, call.Req.Command)
				return microvm.Result{ID: id, State: "completed"}, nil
			case "demo-verify":
				demoVerifyCalls++
				verdict := "revise"
				if demoVerifyCalls > 1 {
					verdict = "approve"
				}
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: fmt.Sprintf(`{"verdict":"%s","feedback":"fix demo"}`, verdict)}),
				}, nil
			case "implement":
				return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Updated demo-plan.md"})}, nil
			case "push-pr":
				return microvm.Result{
					ID:     id,
					State:  "completed",
					Stdout: "HEAD_SHA=demo999\nCHANGED_FILES=openspec/changes/sac-493/demo-plan.md,\n",
				}, nil
			case "verify-ci":
				return microvm.Result{ID: id, State: "completed"}, nil
			default:
				return microvm.Result{}, fmt.Errorf("unexpected sandbox stage %s", call.Stage)
			}
		},
	}

	fg := &flowtest.FakeForgeProvider{}
	rt := workflowrt.Runtime{
		Sandbox: sb,
		Prompts: flowtest.MustTestPrompts(t),
		Forge:   func(_, _ string) (forge.Provider, error) { return fg, nil },
	}
	in := workflowrt.DevFlowInput{
		IssueID:       "SAC-493",
		MaxImplCycles: 3,
		CIMode:        "local",
	}.WithDefaults()
	state := &workflowrt.DevFlowState{
		IssueID:        "SAC-493",
		Title:          "Demo-only commit",
		Repo:           "sachin/polestr",
		BaseBranch:     "main",
		Branch:         "hatchery/sac-493",
		HeadSHA:        "abc1234",
		CIMode:         "local",
		VerifyCommand:  "true",
		WorkspaceJobID: "job-apply-1",
		ImplCycles:     1,
	}

	if err := runCodeReviewAndReviseLoop(&flowtest.FakeDurableContext{}, rt, in, state); err != nil {
		t.Fatalf("runCodeReviewAndReviseLoop: %v", err)
	}
	if codeReviewCalls != 1 {
		t.Fatalf("codeReviewCalls = %d, want 1 (demo-only commit must skip already-approved code-review)", codeReviewCalls)
	}
	if len(demoRunCmds) != 2 || strings.Contains(demoRunCmds[1], "rm -rf") {
		t.Fatalf("expected cycle 2 incremental demo-run without rm -rf, got %v", demoRunCmds)
	}
	if !slices.Contains(state.Trace, "code-review:2:skip-approved") {
		t.Errorf("expected code-review:2:skip-approved trace marker, got %v", state.Trace)
	}
}

func initDemoTestGitRepo(t *testing.T) (dir, headSHA string) {
	t.Helper()
	dir = t.TempDir()
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "README.md"}, {"commit", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse HEAD: %v\n%s", err, out)
	}
	return dir, strings.TrimSpace(string(out))
}

func TestBuildDemoReplayCommand_ValidatesWithShellCheckBeforeExecuting(t *testing.T) {
	t.Parallel()

	replayCmd := buildDemoReplayCommand()
	scIdx := strings.Index(replayCmd, "shellcheck -S warning")
	execIdx := strings.Index(replayCmd, "sh "+workflowrt.ScratchShellPath(demoScriptSubpath))
	if scIdx < 0 || execIdx < 0 || scIdx >= execIdx {
		t.Fatalf("expected shellcheck validation before executing run.sh:\n%s", replayCmd)
	}

	repoDir, _ := initDemoTestGitRepo(t)
	scratchDir := t.TempDir()
	demoDir := filepath.Join(scratchDir, "demo")
	if err := os.MkdirAll(demoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(scratchDir, "executed.sentinel")
	runSh := filepath.Join(demoDir, "run.sh")
	scriptBody := fmt.Sprintf("#!/bin/sh\nset -eu\nprintf 'ran\\n' > %s\nmkdir -p \"$HATCHERY_SCRATCH_DIR/demo/assets\"\nprintf 'png' > \"$HATCHERY_SCRATCH_DIR/demo/assets/shot.png\"\nprintf '# Demo\\n![Shot](assets/shot.png)\\n' > \"$HATCHERY_SCRATCH_DIR/demo/demo.md\"\n", workflowrt.ShellQuote(sentinel))
	if err := os.WriteFile(runSh, []byte(scriptBody), 0o700); err != nil {
		t.Fatal(err)
	}

	// Failing stub shellcheck MUST abort BEFORE run.sh executes.
	failStubDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(failStubDir, "shellcheck"), []byte("#!/bin/sh\nprintf 'SC2086: quote var\\n'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	failCmd := exec.Command("/bin/sh", "-c", replayCmd)
	failCmd.Dir = repoDir
	failCmd.Env = []string{
		"PATH=" + failStubDir + string(os.PathListSeparator) + "/usr/bin:/bin",
		microvm.EnvScratchDir + "=" + scratchDir,
	}
	out, err := failCmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected demo-run to fail when shellcheck fails, got success:\n%s", out)
	}
	if !strings.Contains(string(out), "SC2086: quote var") {
		t.Fatalf("expected shellcheck diagnostic in output, got:\n%s", out)
	}
	if _, statErr := os.Stat(sentinel); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("run.sh executed despite shellcheck failure (sentinel stat err=%v)", statErr)
	}

	// Passing stub shellcheck validates $HATCHERY_SCRATCH_DIR/demo/run.sh and then executes it cleanly.
	passStubDir := t.TempDir()
	argsFile := filepath.Join(scratchDir, "sc-args.txt")
	passStub := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + workflowrt.ShellQuote(argsFile) + "\nexit 0\n"
	if err := os.WriteFile(filepath.Join(passStubDir, "shellcheck"), []byte(passStub), 0o755); err != nil {
		t.Fatal(err)
	}
	passCmd := exec.Command("/bin/sh", "-c", replayCmd)
	passCmd.Dir = repoDir
	passCmd.Env = []string{
		"PATH=" + passStubDir + string(os.PathListSeparator) + "/usr/bin:/bin",
		microvm.EnvScratchDir + "=" + scratchDir,
	}
	if out, err := passCmd.CombinedOutput(); err != nil {
		t.Fatalf("expected demo-run to pass when shellcheck passes: %v\n%s", err, out)
	}
	if _, statErr := os.Stat(sentinel); statErr != nil {
		t.Fatalf("expected run.sh to execute after shellcheck passed: %v", statErr)
	}
	gotArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read shellcheck args: %v", err)
	}
	wantArgs := strings.Join([]string{"-S", "warning", "--", runSh}, "\n")
	if strings.TrimSpace(string(gotArgs)) != wantArgs {
		t.Fatalf("shellcheck args = %q, want %q", strings.TrimSpace(string(gotArgs)), wantArgs)
	}
}

func TestCodeReviewLoop_DemoOnlySalvagePass(t *testing.T) {
	t.Parallel()

	t.Run("grants 1-shot demo-only salvage when code-review approves on final cycle and demo fails", func(t *testing.T) {
		t.Parallel()
		var stages []string
		var salvagePrompt string
		var guardCmd string
		demoVerifyCalls := 0
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				stages = append(stages, fmt.Sprintf("%s:%d", call.Stage, call.Cycle))
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "code-review":
					if call.Cycle == 1 {
						return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"revise","summary":"Fix bug","findings":[{"severity":"major","message":"Fix nil deref"}]}`})}, nil
					}
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Code approved"}`})}, nil
				case "implement":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Fixed bug"})}, nil
				case "push-pr":
					if call.Cycle > 2 {
						t.Fatalf("salvage pass must NOT push commits (got push-pr:%d)", call.Cycle)
					}
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha2\n"}, nil
				case "verify-ci":
					if call.Cycle > 1 {
						t.Fatalf("salvage pass must NOT re-run CI (got verify-ci:%d)", call.Cycle)
					}
					return microvm.Result{ID: id, State: "completed"}, nil
				case "demo-run":
					if call.Cycle == 2 {
						return microvm.Result{ID: id, State: "failed", Stderr: "SC2086 warning in run.sh"}, errors.New("exit 1")
					}
					return microvm.Result{ID: id, State: "completed"}, nil
				case "demo-salvage":
					salvagePrompt = flowtest.ExtractDecodedPromptFromAgyCmd(t, call.Req.Command)
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Fixed $HATCHERY_SCRATCH_DIR/demo/run.sh"})}, nil
				case "demo-salvage-guard":
					guardCmd = call.Req.Command
					return microvm.Result{ID: id, State: "completed"}, nil
				case "demo-verify":
					demoVerifyCalls++
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Demo salvaged and verified"}`})}, nil
				default:
					t.Fatalf("unexpected stage %s:%d", call.Stage, call.Cycle)
					return microvm.Result{}, nil
				}
			},
		}

		rt := workflowrt.Runtime{
			Sandbox: sb,
			Prompts: flowtest.MustTestPrompts(t),
			Forge:   func(_, _ string) (forge.Provider, error) { return &flowtest.FakeForgeProvider{}, nil },
		}
		in := workflowrt.DevFlowInput{
			IssueID:       "SAC-537",
			MaxImplCycles: 2,
			CIMode:        "local",
			VerifyCommand: "go test ./...",
		}.WithDefaults()
		state := &workflowrt.DevFlowState{
			IssueID:        "SAC-537",
			Title:          "Demo salvage success",
			Repo:           "sachin/hatchery-test",
			BaseBranch:     "main",
			Branch:         "hatchery/sac-537",
			ChangeDir:      "openspec/changes/sac-537",
			HeadSHA:        "sha1",
			CIMode:         "local",
			VerifyCommand:  "go test ./...",
			WorkspaceJobID: "job-apply-1",
			ImplCycles:     1,
		}

		if err := runCodeReviewAndReviseLoop(&flowtest.FakeDurableContext{}, rt, in, state); err != nil {
			t.Fatalf("runCodeReviewAndReviseLoop: %v", err)
		}
		wantStages := []string{
			"code-review:1", "implement:2", "push-pr:2", "verify-ci:1",
			"code-review:2", "demo-run:2",
			"demo-salvage:2", "demo-salvage-guard:2", "demo-run:3", "demo-verify:3",
		}
		if !slices.Equal(stages, wantStages) {
			t.Fatalf("stages = %v, want %v", stages, wantStages)
		}
		if !state.DemoSalvageUsed || state.MaxImplCyclesReached || state.DemoFailureReason != "" {
			t.Fatalf("unexpected salvage state: used=%v maxReached=%v reason=%q", state.DemoSalvageUsed, state.MaxImplCyclesReached, state.DemoFailureReason)
		}
		if state.ImplCycles != 2 || state.DemoVerdict != "approve" || demoVerifyCalls != 1 {
			t.Fatalf("unexpected post-salvage state: implCycles=%d demoVerdict=%q demoVerifyCalls=%d", state.ImplCycles, state.DemoVerdict, demoVerifyCalls)
		}
		if !strings.Contains(salvagePrompt, "$HATCHERY_SCRATCH_DIR/demo/run.sh") || !strings.Contains(salvagePrompt, "ZERO edits") {
			t.Fatalf("salvage prompt missing strict demo-only scope:\n%s", salvagePrompt)
		}
		if !strings.Contains(guardCmd, "git status --porcelain") || !strings.Contains(guardCmd, "sha2") {
			t.Fatalf("salvage guard missing git status / HEAD check:\n%s", guardCmd)
		}
		if !slices.Contains(state.Trace, "demo-salvage:2:pass") {
			t.Fatalf("trace missing demo-salvage:2:pass: %v", state.Trace)
		}
	})

	t.Run("stops after 1 salvage attempt when salvaged demo still fails", func(t *testing.T) {
		t.Parallel()
		var stages []string
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				stages = append(stages, fmt.Sprintf("%s:%d", call.Stage, call.Cycle))
				id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "code-review":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Code looks solid"}`})}, nil
				case "demo-run":
					return microvm.Result{ID: id, State: "completed"}, nil
				case "demo-verify":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"revise","summary":"Screenshot is blank white","feedback":"Capture failed to render main view"}`})}, nil
				case "demo-salvage":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Retried capture timing"})}, nil
				case "demo-salvage-guard":
					return microvm.Result{ID: id, State: "completed"}, nil
				default:
					t.Fatalf("unexpected stage %s:%d (expected at most 1 salvage pass)", call.Stage, call.Cycle)
					return microvm.Result{}, nil
				}
			},
		}

		rt := workflowrt.Runtime{Sandbox: sb, Prompts: flowtest.MustTestPrompts(t)}
		in := workflowrt.DevFlowInput{IssueID: "SAC-537", MaxImplCycles: 1}.WithDefaults()
		state := &workflowrt.DevFlowState{
			IssueID:        "SAC-537",
			Title:          "Demo salvage exhausted",
			Repo:           "sachin/hatchery-test",
			HeadSHA:        "sha1",
			WorkspaceJobID: "job-apply-1",
			ImplCycles:     1,
		}

		if err := runCodeReviewAndReviseLoop(&flowtest.FakeDurableContext{}, rt, in, state); err != nil {
			t.Fatalf("runCodeReviewAndReviseLoop: %v", err)
		}
		wantStages := []string{
			"code-review:1", "demo-run:1", "demo-verify:1",
			"demo-salvage:1", "demo-salvage-guard:1", "demo-run:2", "demo-verify:2",
		}
		if !slices.Equal(stages, wantStages) {
			t.Fatalf("stages = %v, want %v", stages, wantStages)
		}
		if !state.DemoSalvageUsed || !state.MaxImplCyclesReached || state.DemoVerdict != "revise" {
			t.Fatalf("unexpected failed-salvage state: used=%v maxReached=%v demoVerdict=%q", state.DemoSalvageUsed, state.MaxImplCyclesReached, state.DemoVerdict)
		}
		if !strings.Contains(state.DemoFailureReason, "1-shot demo-only salvage pass") || !strings.Contains(state.DemoFailureReason, "Screenshot is blank white") {
			t.Fatalf("unexpected DemoFailureReason: %q", state.DemoFailureReason)
		}
		if !slices.Contains(state.Trace, "demo-salvage:1:fail") || !slices.Contains(state.Trace, "code-review:1:max-cycles-exhausted") {
			t.Fatalf("unexpected trace: %v", state.Trace)
		}
	})

	t.Run("never grants a second salvage pass when DemoSalvageUsed is already true", func(t *testing.T) {
		t.Parallel()
		var stages []string
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				stages = append(stages, call.Stage)
				switch call.Stage {
				case "code-review":
					return microvm.Result{ID: "cr-1", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Clean"}`})}, nil
				case "demo-run":
					return microvm.Result{ID: "dr-1", State: "failed", Stderr: "demo crashed"}, errors.New("exit 1")
				default:
					t.Fatalf("unexpected stage %q (must not run demo-salvage twice)", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}

		rt := workflowrt.Runtime{Sandbox: sb, Prompts: flowtest.MustTestPrompts(t)}
		in := workflowrt.DevFlowInput{IssueID: "SAC-537", MaxImplCycles: 1}.WithDefaults()
		state := &workflowrt.DevFlowState{
			IssueID:         "SAC-537",
			Repo:            "sachin/hatchery-test",
			HeadSHA:         "sha1",
			WorkspaceJobID:  "job-apply-1",
			ImplCycles:      1,
			DemoSalvageUsed: true,
		}
		if err := runCodeReviewAndReviseLoop(&flowtest.FakeDurableContext{}, rt, in, state); err != nil {
			t.Fatalf("runCodeReviewAndReviseLoop: %v", err)
		}
		if !slices.Equal(stages, []string{"code-review", "demo-run"}) || !state.MaxImplCyclesReached {
			t.Fatalf("stages=%v maxReached=%v", stages, state.MaxImplCyclesReached)
		}
	})

	t.Run("rejects salvage and restores workspace when agent edits repo files", func(t *testing.T) {
		t.Parallel()
		var stages []string
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				stages = append(stages, call.Stage)
				switch call.Stage {
				case "code-review":
					return microvm.Result{ID: "job-cr-1", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: `{"verdict":"approve","summary":"Clean"}`})}, nil
				case "demo-run":
					return microvm.Result{ID: "job-dr-1", State: "failed", Stderr: "missing screenshot"}, errors.New("exit 1")
				case "demo-salvage":
					return microvm.Result{ID: "job-dirty-salvage", State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Edited app.go too"})}, nil
				case "demo-salvage-guard":
					return microvm.Result{ID: "job-guard-1", State: "failed", Stderr: "demo-salvage modified repository files (forbidden):\n M app.go"}, errors.New("exit 1")
				default:
					t.Fatalf("unexpected stage %q (dirty salvage must not run demo-run, push, or CI)", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}

		rt := workflowrt.Runtime{Sandbox: sb, Prompts: flowtest.MustTestPrompts(t)}
		in := workflowrt.DevFlowInput{IssueID: "SAC-537", MaxImplCycles: 1}.WithDefaults()
		state := &workflowrt.DevFlowState{
			IssueID:        "SAC-537",
			Repo:           "sachin/hatchery-test",
			HeadSHA:        "sha1",
			WorkspaceJobID: "job-apply-1",
			ImplCycles:     1,
		}
		if err := runCodeReviewAndReviseLoop(&flowtest.FakeDurableContext{}, rt, in, state); err != nil {
			t.Fatalf("runCodeReviewAndReviseLoop: %v", err)
		}
		wantStages := []string{"code-review", "demo-run", "demo-salvage", "demo-salvage-guard"}
		if !slices.Equal(stages, wantStages) {
			t.Fatalf("stages = %v, want %v", stages, wantStages)
		}
		if state.WorkspaceJobID != "job-dr-1" {
			t.Fatalf("WorkspaceJobID = %q, want pre-salvage job-dr-1", state.WorkspaceJobID)
		}
		if !state.DemoSalvageUsed || !state.MaxImplCyclesReached || !slices.Contains(state.Trace, "demo-salvage:1:repo-dirty") {
			t.Fatalf("unexpected dirty-salvage state: used=%v maxReached=%v trace=%v", state.DemoSalvageUsed, state.MaxImplCyclesReached, state.Trace)
		}
		if !strings.Contains(state.DemoFailureReason, "repository files were modified") {
			t.Fatalf("expected repo-modified failure reason, got %q", state.DemoFailureReason)
		}
	})

	t.Run("zero-repo-edits guard shell command passes clean repo and fails+reverts dirty repo", func(t *testing.T) {
		t.Parallel()
		repoDir, headSHA := initDemoTestGitRepo(t)
		guardCmd := buildDemoSalvageZeroRepoEditsGuardCommand(headSHA)

		// Clean repo passes even if scratch demo/run.sh changes outside the repo.
		cmd := exec.Command("/bin/sh", "-c", guardCmd)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("expected clean repo to pass guard: %v\n%s", err, out)
		}

		// Modified tracked file + untracked file fails and cleans working tree.
		if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("mutated\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "rogue.txt"), []byte("untracked\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		dirtyCmd := exec.Command("/bin/sh", "-c", guardCmd)
		dirtyCmd.Dir = repoDir
		out, err := dirtyCmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "modified repository files (forbidden)") {
			t.Fatalf("expected guard failure on dirty repo, got err=%v out=%s", err, out)
		}
		statusOut, err := exec.Command("git", "-C", repoDir, "status", "--porcelain").CombinedOutput()
		if err != nil || strings.TrimSpace(string(statusOut)) != "" {
			t.Fatalf("expected guard to revert dirty repo files, got status=%q err=%v", string(statusOut), err)
		}

		// Unauthorized git commit fails and resets HEAD back to expectedHeadSHA.
		if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("committed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", "README.md"}, {"commit", "-m", "unauthorized"}} {
			c := exec.Command("git", args...)
			c.Dir = repoDir
			if out, err := c.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		headCmd := exec.Command("/bin/sh", "-c", guardCmd)
		headCmd.Dir = repoDir
		out, err = headCmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "changed git HEAD") {
			t.Fatalf("expected guard failure on changed HEAD, got err=%v out=%s", err, out)
		}
		gotHead, err := exec.Command("git", "-C", repoDir, "rev-parse", "HEAD").CombinedOutput()
		if err != nil || strings.TrimSpace(string(gotHead)) != headSHA {
			t.Fatalf("expected HEAD reset to %s, got %q (err=%v)", headSHA, strings.TrimSpace(string(gotHead)), err)
		}
	})
}
