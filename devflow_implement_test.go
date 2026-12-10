package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
)

func buildRawTarGzipB64(t *testing.T, writeFn func(tw *tar.Writer)) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	writeFn(tw)
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	run("init")
	run("config", "user.name", "Test Bot")
	run("config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-m", "initial commit")
	return dir
}

func TestMaterializeApprovedDesignBundle_MacOSAndFirecracker(t *testing.T) {
	approvedB64, err := packCleanVisualBundle(demoBundle{
		DemoMarkdown: "## Approved iOS Mockups\n\n![States](assets/states-grid.png)\n\n![Motion](assets/sheet-spring-motion.webp)",
		Assets: []forge.AttachmentInput{
			{Name: "states-grid.png", Data: []byte("png-states-bytes")},
			{Name: "sheet-spring-motion.webp", Data: []byte("webp-spring-bytes")},
		},
	}, designWalkthroughFile)
	if err != nil {
		t.Fatalf("packCleanVisualBundle: %v", err)
	}

	t.Run("code_runner=macos materializes after macos-checkout and before implement", func(t *testing.T) {
		var macCalls []recordedSandboxCall
		macSB := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				macCalls = append(macCalls, call)
				id := fmt.Sprintf("mac-%s-%d", call.stage, call.cycle)
				switch call.stage {
				case "macos-checkout":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=abc111\n"}, nil
				case "materialize-approved-design":
					return microvm.Result{ID: id, State: "completed"}, nil
				case "implement":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Implemented SwiftUI view"})}, nil
				case "push-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=abc222\n"}, nil
				default:
					t.Fatalf("unexpected macOS stage %q", call.stage)
					return microvm.Result{}, nil
				}
			},
		}
		linuxSB := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				t.Fatalf("linux sandbox should not run for code_runner=macos (got stage %q)", call.stage)
				return microvm.Result{}, nil
			},
		}

		rt := devFlowRuntime{
			sandbox:      linuxSB,
			macosSandbox: macSB,
			linear:       &fakeLinearClient{},
			prompts:      mustTestPrompts(t),
		}
		ctx := &fakeDurableContext{
			parentState: devFlowState{
				IssueID:                  "SAC-412",
				Title:                    "iOS habit card",
				Repo:                     "sachin/hatchery-ios-test",
				GitProvider:              "forgejo",
				GitRemote:                "https://forgejo.local/sachin/hatchery-ios-test.git",
				BaseBranch:               "main",
				Branch:                   "hatchery/sac-412",
				CodeRunner:               "macos",
				WorkspaceJobID:           "job-open-wip-pr-1",
				UIDesign:                 linear.UIDesignConfig{Enabled: true, Platform: "ios", Provider: "mobbin"},
				HasApprovedDesignMockups: true,
				ApprovedDesignBundleB64:  approvedB64,
				Trace:                    []string{"linear:In Progress"},
			},
		}

		state, err := handleApplyChange(ctx, devFlowInput{IssueID: "SAC-412"}, nil, rt)
		if err != nil {
			t.Fatalf("handleApplyChange(macos): %v", err)
		}

		var gotStages []string
		for _, c := range macCalls {
			gotStages = append(gotStages, c.stage)
		}
		wantStages := []string{"macos-checkout", "materialize-approved-design", "implement", "push-pr"}
		if !slices.Equal(gotStages, wantStages) {
			t.Fatalf("macOS stages = %v, want %v", gotStages, wantStages)
		}
		matCall := macCalls[1]
		if matCall.req.ResumeFrom != "mac-macos-checkout-1" {
			t.Fatalf("materialize ResumeFrom = %q, want mac-macos-checkout-1", matCall.req.ResumeFrom)
		}
		if matCall.req.Image != "" {
			t.Fatalf("macos materialize req.Image = %q, want empty", matCall.req.Image)
		}
		if macCalls[2].req.ResumeFrom != "mac-materialize-approved-design-1" {
			t.Fatalf("implement ResumeFrom = %q, want mac-materialize-approved-design-1", macCalls[2].req.ResumeFrom)
		}
		if !slices.Contains(state.Trace, "design:approved-materialized") {
			t.Fatalf("trace missing design:approved-materialized: %v", state.Trace)
		}
		if state.CodeWorkspaceJobID != "mac-push-pr-1" {
			t.Fatalf("CodeWorkspaceJobID = %q, want mac-push-pr-1", state.CodeWorkspaceJobID)
		}

		// Execute the exact generated shell command inside a real git repo and verify extracted files + clean git status.
		repoDir := initTestGitRepo(t)
		cmd := exec.Command("/bin/sh", "-c", matCall.req.Command)
		cmd.Dir = repoDir
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("materialize shell command failed: %v\n%s", runErr, string(out))
		}
		mdBytes, readErr := os.ReadFile(filepath.Join(repoDir, ".hatchery", "design", "approved", "walkthrough.md"))
		if readErr != nil || !strings.Contains(string(mdBytes), "## Approved iOS Mockups") {
			t.Fatalf("walkthrough.md read=(%q, %v)", string(mdBytes), readErr)
		}
		pngBytes, readErr := os.ReadFile(filepath.Join(repoDir, ".hatchery", "design", "approved", "assets", "states-grid.png"))
		if readErr != nil || string(pngBytes) != "png-states-bytes" {
			t.Fatalf("states-grid.png read=(%q, %v)", string(pngBytes), readErr)
		}
		webpBytes, readErr := os.ReadFile(filepath.Join(repoDir, ".hatchery", "design", "approved", "assets", "sheet-spring-motion.webp"))
		if readErr != nil || string(webpBytes) != "webp-spring-bytes" {
			t.Fatalf("sheet-spring-motion.webp read=(%q, %v)", string(webpBytes), readErr)
		}
		statusOut, statusErr := exec.Command("git", "-C", repoDir, "status", "--porcelain").CombinedOutput()
		if statusErr != nil || strings.TrimSpace(string(statusOut)) != "" {
			t.Fatalf("expected empty git status --porcelain, got err=%v out=%q", statusErr, string(statusOut))
		}
	})

	t.Run("code_runner=firecracker materializes with project rootfs image and is idempotent", func(t *testing.T) {
		var calls []recordedSandboxCall
		sb := &fakeSandboxRunner{
			runFn: func(call recordedSandboxCall) (microvm.Result, error) {
				calls = append(calls, call)
				id := fmt.Sprintf("fc-%s-%d", call.stage, call.cycle)
				switch call.stage {
				case "materialize-approved-design":
					return microvm.Result{ID: id, State: "completed"}, nil
				case "implement":
					return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "Implemented"})}, nil
				case "push-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=fc222\n"}, nil
				default:
					t.Fatalf("unexpected firecracker stage %q", call.stage)
					return microvm.Result{}, nil
				}
			},
		}

		rt := devFlowRuntime{
			sandbox: sb,
			linear:  &fakeLinearClient{},
			prompts: mustTestPrompts(t),
		}
		ctx := &fakeDurableContext{
			parentState: devFlowState{
				IssueID:                  "SAC-412",
				Title:                    "Firecracker handoff coverage",
				Repo:                     "sachin/hatchery-ios-test",
				GitProvider:              "forgejo",
				GitRemote:                "https://forgejo.local/sachin/hatchery-ios-test.git",
				BaseBranch:               "main",
				Branch:                   "hatchery/sac-412",
				CodeRunner:               "firecracker",
				RootfsImage:              "proj-ios-plan.ext4",
				WorkspaceJobID:           "job-open-wip-pr-1",
				UIDesign:                 linear.UIDesignConfig{Enabled: true, Platform: "ios", Provider: "mobbin"},
				HasApprovedDesignMockups: true,
				ApprovedDesignBundleB64:  approvedB64,
				Trace:                    []string{"linear:In Progress"},
			},
		}

		state, err := handleApplyChange(ctx, devFlowInput{IssueID: "SAC-412"}, nil, rt)
		if err != nil {
			t.Fatalf("handleApplyChange(firecracker): %v", err)
		}
		var gotStages []string
		for _, c := range calls {
			gotStages = append(gotStages, c.stage)
		}
		wantStages := []string{"materialize-approved-design", "implement", "push-pr"}
		if !slices.Equal(gotStages, wantStages) {
			t.Fatalf("firecracker stages = %v, want %v", gotStages, wantStages)
		}
		if calls[0].req.ResumeFrom != "job-open-wip-pr-1" || calls[0].req.Image != "proj-ios-plan.ext4" {
			t.Fatalf("materialize req = %+v", calls[0].req)
		}
		if calls[1].req.ResumeFrom != "fc-materialize-approved-design-1" {
			t.Fatalf("implement ResumeFrom = %q, want fc-materialize-approved-design-1", calls[1].req.ResumeFrom)
		}
		if !slices.Contains(state.Trace, "design:approved-materialized") {
			t.Fatalf("trace missing design:approved-materialized: %v", state.Trace)
		}

		// Calling materializeApprovedDesignBundle again after design:approved-materialized is a no-op.
		prevCalls := len(calls)
		if err := materializeApprovedDesignBundle(ctx, rt, &state); err != nil {
			t.Fatalf("second materializeApprovedDesignBundle: %v", err)
		}
		if len(calls) != prevCalls {
			t.Fatalf("expected idempotent no-op on second materialize call, got %d new calls", len(calls)-prevCalls)
		}
	})
}

func TestPackCleanVisualBundle_ValidationAndDeterminism(t *testing.T) {
	b1, err := packCleanVisualBundle(demoBundle{
		DemoMarkdown: "  ## Design  \n",
		Assets: []forge.AttachmentInput{
			{Name: "b-motion.webp", Data: []byte("webp")},
			{Name: "a-states.png", Data: []byte("png")},
		},
	}, designWalkthroughFile)
	if err != nil {
		t.Fatalf("packCleanVisualBundle(1): %v", err)
	}
	b2, err := packCleanVisualBundle(demoBundle{
		DemoMarkdown: "## Design",
		Assets: []forge.AttachmentInput{
			{Name: "a-states.png", Data: []byte("png")},
			{Name: "b-motion.webp", Data: []byte("webp")},
		},
	}, designWalkthroughFile)
	if err != nil {
		t.Fatalf("packCleanVisualBundle(2): %v", err)
	}
	if b1 != b2 {
		t.Fatal("packCleanVisualBundle output is not deterministic across asset ordering")
	}

	invalidCases := []struct {
		name    string
		mdFile  string
		bundle  demoBundle
		wantSub string
	}{
		{
			name:    "traversal markdown filename",
			mdFile:  "../walkthrough.md",
			bundle:  demoBundle{DemoMarkdown: "# ok"},
			wantSub: "invalid visual bundle markdown filename",
		},
		{
			name:    "empty markdown",
			mdFile:  designWalkthroughFile,
			bundle:  demoBundle{DemoMarkdown: "   "},
			wantSub: "missing non-empty",
		},
		{
			name:   "parent traversal asset",
			mdFile: designWalkthroughFile,
			bundle: demoBundle{
				DemoMarkdown: "# ok",
				Assets:       []forge.AttachmentInput{{Name: "../escape.png", Data: []byte("x")}},
			},
			wantSub: "invalid visual bundle asset filename",
		},
		{
			name:   "nested slash asset",
			mdFile: designWalkthroughFile,
			bundle: demoBundle{
				DemoMarkdown: "# ok",
				Assets:       []forge.AttachmentInput{{Name: "sub/card.png", Data: []byte("x")}},
			},
			wantSub: "invalid visual bundle asset filename",
		},
		{
			name:   "leading dot asset",
			mdFile: designWalkthroughFile,
			bundle: demoBundle{
				DemoMarkdown: "# ok",
				Assets:       []forge.AttachmentInput{{Name: ".hidden.png", Data: []byte("x")}},
			},
			wantSub: "invalid visual bundle asset filename",
		},
		{
			name:   "double dot inside filename",
			mdFile: designWalkthroughFile,
			bundle: demoBundle{
				DemoMarkdown: "# ok",
				Assets:       []forge.AttachmentInput{{Name: "a..b.png", Data: []byte("x")}},
			},
			wantSub: "invalid visual bundle asset filename",
		},
		{
			name:   "unsupported extension",
			mdFile: designWalkthroughFile,
			bundle: demoBundle{
				DemoMarkdown: "# ok",
				Assets:       []forge.AttachmentInput{{Name: "payload.sh", Data: []byte("echo hi")}},
			},
			wantSub: "unsupported visual bundle asset extension",
		},
		{
			name:   "duplicate asset name",
			mdFile: designWalkthroughFile,
			bundle: demoBundle{
				DemoMarkdown: "# ok",
				Assets: []forge.AttachmentInput{
					{Name: "dup.png", Data: []byte("1")},
					{Name: "dup.png", Data: []byte("2")},
				},
			},
			wantSub: "duplicate visual bundle asset",
		},
		{
			name:   "exceeds 8 MiB payload limit",
			mdFile: designWalkthroughFile,
			bundle: demoBundle{
				DemoMarkdown: "# ok",
				Assets:       []forge.AttachmentInput{{Name: "huge.png", Data: bytes.Repeat([]byte("a"), maxApprovedDesignBundleBytes+1)}},
			},
			wantSub: "exceeds",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := packCleanVisualBundle(tc.bundle, tc.mdFile)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("packCleanVisualBundle(%s) err = %v, want substring %q", tc.name, err, tc.wantSub)
			}
		})
	}
}

func TestMaterializeApprovedDesignBundle_RejectsTraversalSymlinksAndOversize(t *testing.T) {
	symlinkArchive := buildRawTarGzipB64(t, func(tw *tar.Writer) {
		md := []byte("# Design\n")
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "walkthrough.md", Mode: 0o644, Size: int64(len(md))})
		_, _ = tw.Write(md)
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: "assets/evil.png", Linkname: "/etc/passwd", Mode: 0o777})
	})

	hardlinkArchive := buildRawTarGzipB64(t, func(tw *tar.Writer) {
		md := []byte("# Design\n")
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "walkthrough.md", Mode: 0o644, Size: int64(len(md))})
		_, _ = tw.Write(md)
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeLink, Name: "assets/link.png", Linkname: "walkthrough.md", Mode: 0o644})
	})

	traversalArchive := buildRawTarGzipB64(t, func(tw *tar.Writer) {
		md := []byte("# Design\n")
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "walkthrough.md", Mode: 0o644, Size: int64(len(md))})
		_, _ = tw.Write(md)
		evil := []byte("owned")
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "../outside.png", Mode: 0o644, Size: int64(len(evil))})
		_, _ = tw.Write(evil)
	})

	nestedAssetArchive := buildRawTarGzipB64(t, func(tw *tar.Writer) {
		md := []byte("# Design\n")
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "walkthrough.md", Mode: 0o644, Size: int64(len(md))})
		_, _ = tw.Write(md)
		img := []byte("png")
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "assets/sub/card.png", Mode: 0o644, Size: int64(len(img))})
		_, _ = tw.Write(img)
	})

	oversizeRawB64 := base64.StdEncoding.EncodeToString(make([]byte, maxApprovedDesignBundleBytes+1))

	oversizeUncompressedArchive := buildRawTarGzipB64(t, func(tw *tar.Writer) {
		md := []byte("# Design\n")
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "walkthrough.md", Mode: 0o644, Size: int64(len(md))})
		_, _ = tw.Write(md)
		big := make([]byte, maxApprovedDesignBundleBytes+1)
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "assets/bomb.png", Mode: 0o644, Size: int64(len(big))})
		_, _ = tw.Write(big)
	})

	cases := []struct {
		name    string
		b64     string
		wantSub string
	}{
		{name: "symlink entry", b64: symlinkArchive, wantSub: "forbidden link entry"},
		{name: "hardlink entry", b64: hardlinkArchive, wantSub: "forbidden link entry"},
		{name: "path traversal entry", b64: traversalArchive, wantSub: "invalid path"},
		{name: "nested asset path", b64: nestedAssetArchive, wantSub: "invalid entry path"},
		{name: "raw archive exceeds 8 MiB", b64: oversizeRawB64, wantSub: "exceeds"},
		{name: "uncompressed archive exceeds 8 MiB", b64: oversizeUncompressedArchive, wantSub: "exceeds"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sb := &fakeSandboxRunner{
				runFn: func(call recordedSandboxCall) (microvm.Result, error) {
					t.Fatalf("sandbox must not execute on rejected bundle (%s), got stage %q", tc.name, call.stage)
					return microvm.Result{}, nil
				},
			}
			rt := devFlowRuntime{sandbox: sb}
			st := &devFlowState{
				WorkspaceJobID:           "job-1",
				HasApprovedDesignMockups: true,
				ApprovedDesignBundleB64:  tc.b64,
			}
			err := materializeApprovedDesignBundle(&fakeDurableContext{}, rt, st)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("materializeApprovedDesignBundle(%s) err = %v, want substring %q", tc.name, err, tc.wantSub)
			}
			if slices.Contains(st.Trace, "design:approved-materialized") {
				t.Fatalf("rejected bundle should not mark design:approved-materialized")
			}
		})
	}
}

func TestBuildMaterializeApprovedDesignCommand_GitStatusCleanCheck(t *testing.T) {
	b64, err := packCleanVisualBundle(demoBundle{
		DemoMarkdown: "# Approved\n",
		Assets:       []forge.AttachmentInput{{Name: "screen.png", Data: []byte("png")}},
	}, designWalkthroughFile)
	if err != nil {
		t.Fatalf("packCleanVisualBundle: %v", err)
	}

	script := buildMaterializeApprovedDesignCommand(b64)
	for _, want := range []string{
		"set -eu",
		excludeHatcheryDirLine(),
		`pre_status=$(git status --porcelain)`,
		`rm -rf '.hatchery/design/approved' && mkdir -p '.hatchery/design/approved'`,
		"base64 -d",
		`post_status=$(git status --porcelain)`,
		`if [ "$pre_status" != "$post_status" ]`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("materialize command missing %q:\n%s", want, script)
		}
	}

	// Prove the command fails if .hatchery/design/approved/walkthrough.md is already tracked in git and modified.
	repoDir := initTestGitRepo(t)
	trackedPath := filepath.Join(repoDir, ".hatchery", "design", "approved", "walkthrough.md")
	if err := os.MkdirAll(filepath.Dir(trackedPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trackedPath, []byte("# Old Tracked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "-f", ".hatchery/design/approved/walkthrough.md"},
		{"commit", "-m", "track hatchery file"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		if out, gitErr := cmd.CombinedOutput(); gitErr != nil {
			t.Fatalf("git %v failed: %v\n%s", args, gitErr, string(out))
		}
	}

	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Dir = repoDir
	out, runErr := cmd.CombinedOutput()
	if runErr == nil || !strings.Contains(string(out), "modified tracked git status") {
		t.Fatalf("expected failure when tracked .hatchery file is mutated, got err=%v out=%s", runErr, string(out))
	}
}

func TestHandleApplyChange_ZeroOverheadNoOpWithoutApprovedMockups(t *testing.T) {
	cases := []struct {
		name  string
		state devFlowState
	}{
		{
			name: "non-iOS project",
			state: devFlowState{
				IssueID:        "SAC-412",
				Title:          "Backend feature",
				Repo:           "sachin/hatchery-test",
				GitProvider:    "forgejo",
				GitRemote:      "https://forgejo.local/sachin/hatchery-test.git",
				BaseBranch:     "main",
				Branch:         "hatchery/sac-412",
				WorkspaceJobID: "job-open-wip-pr-1",
				Trace:          []string{"linear:In Progress"},
			},
		},
		{
			name: "iOS project without approved mockups (ui_impact=false)",
			state: devFlowState{
				IssueID:        "SAC-412",
				Title:          "Headless Swift model refactor",
				Repo:           "sachin/hatchery-ios-test",
				GitProvider:    "forgejo",
				GitRemote:      "https://forgejo.local/sachin/hatchery-ios-test.git",
				BaseBranch:     "main",
				Branch:         "hatchery/sac-412",
				CodeRunner:     "macos",
				UIDesign:       linear.UIDesignConfig{Enabled: true, Platform: "ios", Provider: "mobbin"},
				WorkspaceJobID: "job-open-wip-pr-1",
				Trace:          []string{"linear:In Progress"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stages []string
			sb := &fakeSandboxRunner{
				runFn: func(call recordedSandboxCall) (microvm.Result, error) {
					stages = append(stages, call.stage)
					id := fmt.Sprintf("job-%s-%d", call.stage, call.cycle)
					switch call.stage {
					case "macos-checkout":
						return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha1\n"}, nil
					case "implement":
						return microvm.Result{ID: id, State: "completed", Stdout: mustJSON(t, agyJSONOutput{Status: "SUCCESS", Response: "ok"})}, nil
					case "push-pr":
						return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha2\n"}, nil
					default:
						t.Fatalf("unexpected stage %q (expected zero-overhead no-op)", call.stage)
						return microvm.Result{}, nil
					}
				},
			}
			rt := devFlowRuntime{
				sandbox:      sb,
				macosSandbox: sb,
				linear:       &fakeLinearClient{},
				prompts:      mustTestPrompts(t),
			}
			ctx := &fakeDurableContext{parentState: tc.state}
			state, err := handleApplyChange(ctx, devFlowInput{IssueID: "SAC-412"}, nil, rt)
			if err != nil {
				t.Fatalf("handleApplyChange(%s): %v", tc.name, err)
			}
			if slices.Contains(stages, "materialize-approved-design") {
				t.Fatalf("materialize-approved-design should not run for %s: %v", tc.name, stages)
			}
			if slices.Contains(state.Trace, "design:approved-materialized") {
				t.Fatalf("trace should not contain design:approved-materialized for %s: %v", tc.name, state.Trace)
			}
		})
	}
}
