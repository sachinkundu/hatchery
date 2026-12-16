package devflow

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"hatchery/internal/forge"
	"hatchery/internal/linear"
	"hatchery/internal/microvm"
	"hatchery/internal/workflowrt"
	"hatchery/internal/workflowrt/flowtest"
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
	}, microvm.StreamBundleDesignWalkthroughFile)
	if err != nil {
		t.Fatalf("packCleanVisualBundle: %v", err)
	}

	t.Run("code_runner=macos materializes after macos-checkout and before implement", func(t *testing.T) {
		var macCalls []flowtest.RecordedSandboxCall
		macSB := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				macCalls = append(macCalls, call)
				id := fmt.Sprintf("mac-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "macos-checkout":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=abc111\n"}, nil
				case "materialize-approved-design":
					return microvm.Result{ID: id, State: "completed"}, nil
				case "implement":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Implemented SwiftUI view"})}, nil
				case "push-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=abc222\n"}, nil
				default:
					t.Fatalf("unexpected macOS stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}
		linuxSB := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				t.Fatalf("linux sandbox should not run for code_runner=macos (got stage %q)", call.Stage)
				return microvm.Result{}, nil
			},
		}

		rt := workflowrt.Runtime{
			Sandbox:      linuxSB,
			MacOSSandbox: macSB,
			Linear:       &flowtest.FakeLinearClient{},
			Prompts:      flowtest.MustTestPrompts(t),
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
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

		state, err := handleApplyChange(ctx, workflowrt.DevFlowInput{IssueID: "SAC-412"}, nil, rt)
		if err != nil {
			t.Fatalf("handleApplyChange(macos): %v", err)
		}

		var gotStages []string
		for _, c := range macCalls {
			gotStages = append(gotStages, c.Stage)
		}
		wantStages := []string{"macos-checkout", "materialize-approved-design", "implement", "push-pr"}
		if !slices.Equal(gotStages, wantStages) {
			t.Fatalf("macOS stages = %v, want %v", gotStages, wantStages)
		}
		matCall := macCalls[1]
		if matCall.Req.ResumeFrom != "mac-macos-checkout-1" {
			t.Fatalf("materialize ResumeFrom = %q, want mac-macos-checkout-1", matCall.Req.ResumeFrom)
		}
		if matCall.Req.Image != "" {
			t.Fatalf("macos materialize req.Image = %q, want empty", matCall.Req.Image)
		}
		if macCalls[2].Req.ResumeFrom != "mac-materialize-approved-design-1" {
			t.Fatalf("implement ResumeFrom = %q, want mac-materialize-approved-design-1", macCalls[2].Req.ResumeFrom)
		}
		if !slices.Contains(state.Trace, "design:approved-materialized") {
			t.Fatalf("trace missing design:approved-materialized: %v", state.Trace)
		}
		if state.CodeWorkspaceJobID != "mac-push-pr-1" {
			t.Fatalf("CodeWorkspaceJobID = %q, want mac-push-pr-1", state.CodeWorkspaceJobID)
		}

		// Execute the exact generated shell command inside a real git repo with sibling scratch dir and verify extracted files + clean git status.
		repoDir := initTestGitRepo(t)
		scratchDir := t.TempDir()
		cmd := exec.Command("/bin/sh", "-c", matCall.Req.Command)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(), microvm.EnvScratchDir+"="+scratchDir)
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("materialize shell command failed: %v\n%s", runErr, string(out))
		}
		mdBytes, readErr := os.ReadFile(filepath.Join(scratchDir, "design", "approved", "walkthrough.md"))
		if readErr != nil || !strings.Contains(string(mdBytes), "## Approved iOS Mockups") {
			t.Fatalf("walkthrough.md read=(%q, %v)", string(mdBytes), readErr)
		}
		pngBytes, readErr := os.ReadFile(filepath.Join(scratchDir, "design", "approved", "assets", "states-grid.png"))
		if readErr != nil || string(pngBytes) != "png-states-bytes" {
			t.Fatalf("states-grid.png read=(%q, %v)", string(pngBytes), readErr)
		}
		webpBytes, readErr := os.ReadFile(filepath.Join(scratchDir, "design", "approved", "assets", "sheet-spring-motion.webp"))
		if readErr != nil || string(webpBytes) != "webp-spring-bytes" {
			t.Fatalf("sheet-spring-motion.webp read=(%q, %v)", string(webpBytes), readErr)
		}
		if _, statErr := os.Stat(filepath.Join(repoDir, ".hatchery")); !os.IsNotExist(statErr) {
			t.Fatalf("expected zero .hatchery dir in git repo, got err=%v", statErr)
		}
		statusOut, statusErr := exec.Command("git", "-C", repoDir, "status", "--porcelain").CombinedOutput()
		if statusErr != nil || strings.TrimSpace(string(statusOut)) != "" {
			t.Fatalf("expected empty git status --porcelain, got err=%v out=%q", statusErr, string(statusOut))
		}
	})

	t.Run("code_runner=firecracker materializes with project rootfs image and is idempotent", func(t *testing.T) {
		var calls []flowtest.RecordedSandboxCall
		sb := &flowtest.FakeSandboxRunner{
			RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
				calls = append(calls, call)
				id := fmt.Sprintf("fc-%s-%d", call.Stage, call.Cycle)
				switch call.Stage {
				case "materialize-approved-design":
					return microvm.Result{ID: id, State: "completed"}, nil
				case "implement":
					return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "Implemented"})}, nil
				case "push-pr":
					return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=fc222\n"}, nil
				default:
					t.Fatalf("unexpected firecracker stage %q", call.Stage)
					return microvm.Result{}, nil
				}
			},
		}

		rt := workflowrt.Runtime{
			Sandbox: sb,
			Linear:  &flowtest.FakeLinearClient{},
			Prompts: flowtest.MustTestPrompts(t),
		}
		ctx := &flowtest.FakeDurableContext{
			ParentState: workflowrt.DevFlowState{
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

		state, err := handleApplyChange(ctx, workflowrt.DevFlowInput{IssueID: "SAC-412"}, nil, rt)
		if err != nil {
			t.Fatalf("handleApplyChange(firecracker): %v", err)
		}
		var gotStages []string
		for _, c := range calls {
			gotStages = append(gotStages, c.Stage)
		}
		wantStages := []string{"materialize-approved-design", "implement", "push-pr"}
		if !slices.Equal(gotStages, wantStages) {
			t.Fatalf("firecracker stages = %v, want %v", gotStages, wantStages)
		}
		if calls[0].Req.ResumeFrom != "job-open-wip-pr-1" || calls[0].Req.Image != "proj-ios-plan.ext4" {
			t.Fatalf("materialize req = %+v", calls[0].Req)
		}
		if calls[1].Req.ResumeFrom != "fc-materialize-approved-design-1" {
			t.Fatalf("implement ResumeFrom = %q, want fc-materialize-approved-design-1", calls[1].Req.ResumeFrom)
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
	}, microvm.StreamBundleDesignWalkthroughFile)
	if err != nil {
		t.Fatalf("packCleanVisualBundle(1): %v", err)
	}
	b2, err := packCleanVisualBundle(demoBundle{
		DemoMarkdown: "## Design",
		Assets: []forge.AttachmentInput{
			{Name: "a-states.png", Data: []byte("png")},
			{Name: "b-motion.webp", Data: []byte("webp")},
		},
	}, microvm.StreamBundleDesignWalkthroughFile)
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
			mdFile:  microvm.StreamBundleDesignWalkthroughFile,
			bundle:  demoBundle{DemoMarkdown: "   "},
			wantSub: "missing non-empty",
		},
		{
			name:   "parent traversal asset",
			mdFile: microvm.StreamBundleDesignWalkthroughFile,
			bundle: demoBundle{
				DemoMarkdown: "# ok",
				Assets:       []forge.AttachmentInput{{Name: "../escape.png", Data: []byte("x")}},
			},
			wantSub: "invalid visual bundle asset filename",
		},
		{
			name:   "nested slash asset",
			mdFile: microvm.StreamBundleDesignWalkthroughFile,
			bundle: demoBundle{
				DemoMarkdown: "# ok",
				Assets:       []forge.AttachmentInput{{Name: "sub/card.png", Data: []byte("x")}},
			},
			wantSub: "invalid visual bundle asset filename",
		},
		{
			name:   "leading dot asset",
			mdFile: microvm.StreamBundleDesignWalkthroughFile,
			bundle: demoBundle{
				DemoMarkdown: "# ok",
				Assets:       []forge.AttachmentInput{{Name: ".hidden.png", Data: []byte("x")}},
			},
			wantSub: "invalid visual bundle asset filename",
		},
		{
			name:   "double dot inside filename",
			mdFile: microvm.StreamBundleDesignWalkthroughFile,
			bundle: demoBundle{
				DemoMarkdown: "# ok",
				Assets:       []forge.AttachmentInput{{Name: "a..b.png", Data: []byte("x")}},
			},
			wantSub: "invalid visual bundle asset filename",
		},
		{
			name:   "unsupported extension",
			mdFile: microvm.StreamBundleDesignWalkthroughFile,
			bundle: demoBundle{
				DemoMarkdown: "# ok",
				Assets:       []forge.AttachmentInput{{Name: "payload.sh", Data: []byte("echo hi")}},
			},
			wantSub: "unsupported visual bundle asset extension",
		},
		{
			name:   "duplicate asset name",
			mdFile: microvm.StreamBundleDesignWalkthroughFile,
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
			mdFile: microvm.StreamBundleDesignWalkthroughFile,
			bundle: demoBundle{
				DemoMarkdown: "# ok",
				Assets:       []forge.AttachmentInput{{Name: "huge.png", Data: bytes.Repeat([]byte("a"), workflowrt.MaxApprovedDesignBundleBytes+1)}},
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

	oversizeRawB64 := base64.StdEncoding.EncodeToString(make([]byte, workflowrt.MaxApprovedDesignBundleBytes+1))

	oversizeUncompressedArchive := buildRawTarGzipB64(t, func(tw *tar.Writer) {
		md := []byte("# Design\n")
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "walkthrough.md", Mode: 0o644, Size: int64(len(md))})
		_, _ = tw.Write(md)
		big := make([]byte, workflowrt.MaxApprovedDesignBundleBytes+1)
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
			sb := &flowtest.FakeSandboxRunner{
				RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
					t.Fatalf("sandbox must not execute on rejected bundle (%s), got stage %q", tc.name, call.Stage)
					return microvm.Result{}, nil
				},
			}
			rt := workflowrt.Runtime{Sandbox: sb}
			st := &workflowrt.DevFlowState{
				WorkspaceJobID:           "job-1",
				HasApprovedDesignMockups: true,
				ApprovedDesignBundleB64:  tc.b64,
			}
			err := materializeApprovedDesignBundle(&flowtest.FakeDurableContext{}, rt, st)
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
	}, microvm.StreamBundleDesignWalkthroughFile)
	if err != nil {
		t.Fatalf("packCleanVisualBundle: %v", err)
	}

	script := workflowrt.BuildMaterializeApprovedDesignCommand(b64)
	approvedDirShell := workflowrt.ScratchShellPath(workflowrt.ScratchSubpathDesign, "approved")
	for _, want := range []string{
		"set -eu",
		`pre_status=$(git status --porcelain)`,
		fmt.Sprintf(`rm -rf %s && mkdir -p %s`, approvedDirShell, approvedDirShell),
		"base64 -d",
		`post_status=$(git status --porcelain)`,
		`if [ "$pre_status" != "$post_status" ]`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("materialize command missing %q:\n%s", want, script)
		}
	}
	for _, forbidden := range []string{".git/info/exclude", ".hatchery/"} {
		if strings.Contains(script, forbidden) {
			t.Errorf("materialize command contains forbidden %q:\n%s", forbidden, script)
		}
	}

	// Prove the command fails closed when HATCHERY_SCRATCH_DIR is unset.
	repoDir := initTestGitRepo(t)
	unsetCmd := exec.Command("/bin/sh", "-c", script)
	unsetCmd.Dir = repoDir
	unsetCmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	if out, runErr := unsetCmd.CombinedOutput(); runErr == nil || !strings.Contains(string(out), microvm.EnvScratchDir) {
		t.Fatalf("expected failure when %s unset, got err=%v out=%s", microvm.EnvScratchDir, runErr, string(out))
	}

	// Prove the command fails if scratch accidentally points inside a tracked git repo and mutates a tracked file.
	trackedPath := filepath.Join(repoDir, "design", "approved", "walkthrough.md")
	if err := os.MkdirAll(filepath.Dir(trackedPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trackedPath, []byte("# Old Tracked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "-f", "design/approved/walkthrough.md"},
		{"commit", "-m", "track file"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		if out, gitErr := cmd.CombinedOutput(); gitErr != nil {
			t.Fatalf("git %v failed: %v\n%s", args, gitErr, string(out))
		}
	}

	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Dir = repoDir
	cmd.Env = append(os.Environ(), microvm.EnvScratchDir+"="+repoDir)
	out, runErr := cmd.CombinedOutput()
	if runErr == nil || !strings.Contains(string(out), "modified tracked git status") {
		t.Fatalf("expected failure when tracked file is mutated, got err=%v out=%s", runErr, string(out))
	}
}

func TestHandleApplyChange_ZeroOverheadNoOpWithoutApprovedMockups(t *testing.T) {
	cases := []struct {
		name  string
		state workflowrt.DevFlowState
	}{
		{
			name: "non-iOS project",
			state: workflowrt.DevFlowState{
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
			state: workflowrt.DevFlowState{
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
			sb := &flowtest.FakeSandboxRunner{
				RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
					stages = append(stages, call.Stage)
					id := fmt.Sprintf("job-%s-%d", call.Stage, call.Cycle)
					switch call.Stage {
					case "macos-checkout":
						return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha1\n"}, nil
					case "implement":
						return microvm.Result{ID: id, State: "completed", Stdout: flowtest.MustJSON(t, workflowrt.AgyJSONOutput{Status: "SUCCESS", Response: "ok"})}, nil
					case "push-pr":
						return microvm.Result{ID: id, State: "completed", Stdout: "HEAD_SHA=sha2\n"}, nil
					default:
						t.Fatalf("unexpected stage %q (expected zero-overhead no-op)", call.Stage)
						return microvm.Result{}, nil
					}
				},
			}
			rt := workflowrt.Runtime{
				Sandbox:      sb,
				MacOSSandbox: sb,
				Linear:       &flowtest.FakeLinearClient{},
				Prompts:      flowtest.MustTestPrompts(t),
			}
			ctx := &flowtest.FakeDurableContext{ParentState: tc.state}
			state, err := handleApplyChange(ctx, workflowrt.DevFlowInput{IssueID: "SAC-412"}, nil, rt)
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

func deterministicIncompressibleBytes(seed uint64, size int) []byte {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	out := make([]byte, size)
	for i := 0; i < size; i += 8 {
		v := rng.Uint64()
		for j := 0; j < 8 && i+j < size; j++ {
			out[i+j] = byte(v >> (8 * j))
		}
	}
	return out
}

func TestMaterializeApprovedDesignBundle_OutOfBandAndChunked(t *testing.T) {
	cases := []struct {
		name      string
		pngSize   int
		webpSize  int
		minB64Len int
		minChunks int
	}{
		{
			name:      "two chunks (start + finish)",
			pngSize:   60 * 1024,
			webpSize:  50 * 1024,
			minB64Len: workflowrt.MaxMaterializeDesignChunkB64Bytes + 1,
			minChunks: 2,
		},
		{
			name:      "multi-chunk >1.5 MiB base64 (start + intermediate append + finish)",
			pngSize:   700 * 1024,
			webpSize:  600 * 1024,
			minB64Len: 1500 * 1024,
			minChunks: 3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			trajDir := t.TempDir()
			pngData := deterministicIncompressibleBytes(101, tc.pngSize)
			webpData := deterministicIncompressibleBytes(202, tc.webpSize)
			walkthrough := "## Approved Chunked iOS Design\n\n![States](assets/states-grid.png)\n\n![Motion](assets/sheet-spring-motion.webp)"

			rawTarGz, err := packCleanVisualBundleBytes(demoBundle{
				DemoMarkdown: walkthrough,
				Assets: []forge.AttachmentInput{
					{Name: "states-grid.png", Data: pngData},
					{Name: "sheet-spring-motion.webp", Data: webpData},
				},
			}, microvm.StreamBundleDesignWalkthroughFile)
			if err != nil {
				t.Fatalf("packCleanVisualBundleBytes: %v", err)
			}
			b64Len := base64.StdEncoding.EncodedLen(len(rawTarGz))
			if b64Len < tc.minB64Len {
				t.Fatalf("expected >= %d base64 bytes, got %d", tc.minB64Len, b64Len)
			}
			wantChunks := (b64Len + workflowrt.MaxMaterializeDesignChunkB64Bytes - 1) / workflowrt.MaxMaterializeDesignChunkB64Bytes
			if wantChunks < tc.minChunks {
				t.Fatalf("expected >= %d chunks, got %d", tc.minChunks, wantChunks)
			}

			key, err := saveApprovedDesignBundleFile(trajDir, rawTarGz)
			if err != nil {
				t.Fatalf("saveApprovedDesignBundleFile: %v", err)
			}

			var calls []flowtest.RecordedSandboxCall
			sb := &flowtest.FakeSandboxRunner{
				RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
					calls = append(calls, call)
					return microvm.Result{
						ID:    fmt.Sprintf("mac-%s-%d", call.Stage, call.Cycle),
						State: "completed",
					}, nil
				},
			}

			rt := workflowrt.Runtime{
				Sandbox:       sb,
				TrajectoryDir: trajDir,
			}
			state := &workflowrt.DevFlowState{
				CodeRunner:               "macos",
				CodeWorkspaceJobID:       "mac-macos-checkout-1",
				HasApprovedDesignMockups: true,
				ApprovedDesignBundleKey:  key,
			}

			if err := materializeApprovedDesignBundle(&flowtest.FakeDurableContext{}, rt, state); err != nil {
				t.Fatalf("materializeApprovedDesignBundle: %v", err)
			}

			if len(calls) != wantChunks {
				t.Fatalf("chunk call count = %d, want %d (b64 len=%d)", len(calls), wantChunks, b64Len)
			}
			wantResume := "mac-macos-checkout-1"
			for i, c := range calls {
				if c.Stage != "materialize-approved-design" || c.Cycle != i+1 {
					t.Fatalf("call[%d] = (%q, %d), want (materialize-approved-design, %d)", i, c.Stage, c.Cycle, i+1)
				}
				if c.Req.ResumeFrom != wantResume {
					t.Fatalf("call[%d] ResumeFrom = %q, want %q", i, c.Req.ResumeFrom, wantResume)
				}
				if len(c.Req.Command) > workflowrt.MaxMaterializeDesignChunkB64Bytes+4096 {
					t.Fatalf("call[%d] command too large: %d bytes", i, len(c.Req.Command))
				}
				if len(c.Req.Command) >= 128<<10 {
					t.Fatalf("call[%d] command exceeds Linux MAX_ARG_STRLEN (128 KiB): %d bytes", i, len(c.Req.Command))
				}
				if len(c.Req.Command) >= microvm.MaxRequestBytes {
					t.Fatalf("call[%d] command exceeds microvm.MaxRequestBytes: %d", i, len(c.Req.Command))
				}
				wantResume = fmt.Sprintf("mac-materialize-approved-design-%d", i+1)
			}
			if state.CodeWorkspaceJobID != wantResume {
				t.Fatalf("CodeWorkspaceJobID = %q, want %q", state.CodeWorkspaceJobID, wantResume)
			}
			if !slices.Contains(state.Trace, "design:approved-materialized") {
				t.Fatalf("trace missing design:approved-materialized: %v", state.Trace)
			}
			if state.ApprovedDesignBundleB64 != "" {
				t.Fatalf("expected ApprovedDesignBundleB64 cleared, got %d bytes", len(state.ApprovedDesignBundleB64))
			}

			// Execute every chunk script sequentially in a real temp git repo with sibling scratch dir and verify exact materialization.
			repoDir := initTestGitRepo(t)
			scratchDir := t.TempDir()
			for i, c := range calls {
				cmd := exec.Command("/bin/sh", "-c", c.Req.Command)
				cmd.Dir = repoDir
				cmd.Env = append(os.Environ(), microvm.EnvScratchDir+"="+scratchDir)
				if out, runErr := cmd.CombinedOutput(); runErr != nil {
					t.Fatalf("chunk %d/%d shell command failed: %v\n%s", i+1, len(calls), runErr, string(out))
				}
			}

			approvedDir := filepath.Join(scratchDir, "design", "approved")
			if _, statErr := os.Stat(filepath.Join(approvedDir, ".bundle.b64.part")); !os.IsNotExist(statErr) {
				t.Fatalf("expected .bundle.b64.part to be removed, got stat err=%v", statErr)
			}
			gotMD, readErr := os.ReadFile(filepath.Join(approvedDir, "walkthrough.md"))
			if readErr != nil || string(gotMD) != walkthrough+"\n" {
				t.Fatalf("walkthrough.md = (%q, %v), want %q", string(gotMD), readErr, walkthrough+"\n")
			}
			gotPNG, readErr := os.ReadFile(filepath.Join(approvedDir, "assets", "states-grid.png"))
			if readErr != nil || !bytes.Equal(gotPNG, pngData) {
				t.Fatalf("states-grid.png mismatch (err=%v, len=%d, want=%d)", readErr, len(gotPNG), len(pngData))
			}
			gotWebP, readErr := os.ReadFile(filepath.Join(approvedDir, "assets", "sheet-spring-motion.webp"))
			if readErr != nil || !bytes.Equal(gotWebP, webpData) {
				t.Fatalf("sheet-spring-motion.webp mismatch (err=%v, len=%d, want=%d)", readErr, len(gotWebP), len(webpData))
			}
			statusOut, statusErr := exec.Command("git", "-C", repoDir, "status", "--porcelain").CombinedOutput()
			if statusErr != nil || strings.TrimSpace(string(statusOut)) != "" {
				t.Fatalf("expected clean git status --porcelain, got err=%v out=%q", statusErr, string(statusOut))
			}
		})
	}
}

func TestMaterializeApprovedDesignBundle_OutOfBandFailClosed(t *testing.T) {
	validRaw, err := packCleanVisualBundleBytes(demoBundle{
		DemoMarkdown: "# Approved\n",
		Assets:       []forge.AttachmentInput{{Name: "screen.png", Data: []byte("png-data")}},
	}, microvm.StreamBundleDesignWalkthroughFile)
	if err != nil {
		t.Fatalf("packCleanVisualBundleBytes: %v", err)
	}

	tamperedDir := t.TempDir()
	tamperedKey, err := saveApprovedDesignBundleFile(tamperedDir, validRaw)
	if err != nil {
		t.Fatalf("saveApprovedDesignBundleFile(tampered): %v", err)
	}
	tamperedPath := filepath.Join(tamperedDir, "design-bundles", tamperedKey+".tar.gz")
	if err := os.WriteFile(tamperedPath, append(slices.Clone(validRaw), 'X'), 0o600); err != nil {
		t.Fatalf("tamper bundle file: %v", err)
	}

	oversizeDir := t.TempDir()
	oversizeKey := strings.Repeat("a", 64)
	if err := os.MkdirAll(filepath.Join(oversizeDir, "design-bundles"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oversizeDir, "design-bundles", oversizeKey+".tar.gz"), make([]byte, workflowrt.MaxApprovedDesignBundleBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		trajDir string
		key     string
		wantSub string
	}{
		{
			name:    "path traversal key",
			trajDir: t.TempDir(),
			key:     "../evil",
			wantSub: "invalid approved design bundle key",
		},
		{
			name:    "non-hex 64-char key",
			trajDir: t.TempDir(),
			key:     strings.Repeat("g", 64),
			wantSub: "invalid approved design bundle key",
		},
		{
			name:    "uppercase hex key",
			trajDir: t.TempDir(),
			key:     strings.Repeat("A", 64),
			wantSub: "invalid approved design bundle key",
		},
		{
			name:    "short hex key",
			trajDir: t.TempDir(),
			key:     "deadbeef",
			wantSub: "invalid approved design bundle key",
		},
		{
			name:    "missing trajectoryDir",
			trajDir: "",
			key:     strings.Repeat("0", 64),
			wantSub: "trajectory directory is not configured",
		},
		{
			name:    "missing bundle file",
			trajDir: t.TempDir(),
			key:     strings.Repeat("f", 64),
			wantSub: "open approved design bundle",
		},
		{
			name:    "tampered bundle SHA-256 mismatch",
			trajDir: tamperedDir,
			key:     tamperedKey,
			wantSub: "SHA-256 mismatch",
		},
		{
			name:    "oversize bundle file on disk",
			trajDir: oversizeDir,
			key:     oversizeKey,
			wantSub: "exceeds",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sb := &flowtest.FakeSandboxRunner{
				RunFn: func(call flowtest.RecordedSandboxCall) (microvm.Result, error) {
					t.Fatalf("sandbox must not execute on rejected out-of-band key (%s), got stage %q", tc.name, call.Stage)
					return microvm.Result{}, nil
				},
			}
			rt := workflowrt.Runtime{
				Sandbox:       sb,
				TrajectoryDir: tc.trajDir,
			}
			state := &workflowrt.DevFlowState{
				WorkspaceJobID:           "job-1",
				HasApprovedDesignMockups: true,
				ApprovedDesignBundleKey:  tc.key,
			}
			err := materializeApprovedDesignBundle(&flowtest.FakeDurableContext{}, rt, state)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("materializeApprovedDesignBundle(%s) err = %v, want substring %q", tc.name, err, tc.wantSub)
			}
			if slices.Contains(state.Trace, "design:approved-materialized") {
				t.Fatalf("rejected out-of-band bundle must not mark design:approved-materialized")
			}
		})
	}
}
