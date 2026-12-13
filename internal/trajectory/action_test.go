package trajectory

import (
	"strings"
	"testing"
)

func TestDescribeShellCommand(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		cmd  string
		want string
	}{
		{name: "demo script", cmd: "sh .hatchery/demo/run.sh", want: "Running demo"},
		{name: "xcodebuild test", cmd: "xcodebuild test-without-building -scheme Polestr", want: "Testing Xcode"},
		{name: "xcodebuild build", cmd: "xcodebuild -scheme Polestr build", want: "Building Xcode"},
		{name: "simctl", cmd: "xcrun simctl boot iPhone", want: "Running Simulator"},
		{name: "make check", cmd: "make format && make check", want: "Running make check"},
		{name: "go test", cmd: "go test -race ./...", want: "Running go test"},
		{name: "openspec validate", cmd: "openspec validate sac-351 --strict", want: "Validating OpenSpec"},
		{name: "git commit", cmd: "git add foo.swift && git commit -m 'fix'", want: "Running git"},
		{name: "shell prelude skips set -euo pipefail", cmd: "set -euo pipefail\ncd /work/workspace\ntermshot --cols 100", want: "Running termshot"},
		{name: "generic command strips env and secrets", cmd: "API_TOKEN=sk-mel-secret1234567890 termshot --cols 100", want: "Running termshot"},
		{name: "empty command", cmd: "   ", want: "Running command"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := DescribeShellCommand(tc.cmd)
			if got != tc.want {
				t.Errorf("DescribeShellCommand(%q) = %q, want %q", tc.cmd, got, tc.want)
			}
			if strings.Contains(got, "sk-mel-secret") {
				t.Errorf("DescribeShellCommand leaked secret: %q", got)
			}
		})
	}
}

func TestDescribeStageAction(t *testing.T) {
	t.Parallel()

	if act := DescribeStageAction("demo-run", "sh .hatchery/demo/run.sh", ""); act.Kind != ActionKindStageCommand || act.Label != "Running demo" {
		t.Errorf("demo-run action = %+v", act)
	}
	if act := DescribeStageAction("verify-ci", "make check", ""); act.Kind != ActionKindStageCommand || act.Label != "Running local CI" {
		t.Errorf("verify-ci action = %+v", act)
	}
	if act := DescribeStageAction("apply-change", "agy ...", "gemini-4-neon-high"); act.Kind != ActionKindLLMThinking || act.Label != "LLM thinking" {
		t.Errorf("llm stage action = %+v", act)
	}
	if act := DescribeStageAction("custom-shell", "swift test", ""); act.Kind != ActionKindStageCommand || act.Label != "Running swift test" {
		t.Errorf("custom shell action = %+v", act)
	}
	if act := DescribeStageAction("push-proposal", "set -euo pipefail\ngit push origin HEAD", ""); act.Kind != ActionKindStageCommand || act.Label != "Pushing branch" {
		t.Errorf("push-proposal action = %+v", act)
	}
}

func TestStreamAccumulatorCurrentAction_AgyAndOpenCode(t *testing.T) {
	t.Parallel()

	t.Run("agy lifecycle tracks active tools and llm thinking", func(t *testing.T) {
		t.Parallel()
		acc := NewStreamAccumulator("/work/workspace")

		acc.Feed([]byte(`{"event":"init","init":{"model":"gemini-4-neon-high","cwd":"/work/workspace"}}` + "\n"))
		if act := acc.CurrentAction(); act == nil || act.Kind != ActionKindLLMThinking || act.Label != "LLM thinking" {
			t.Fatalf("after init: CurrentAction() = %+v, want LLM thinking", act)
		}

		// Active shell tool running demo script
		acc.Feed([]byte(`{"event":"step_update","step_update":{"step_index":416,"step_type":"tool","state":"ACTIVE","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"sh .hatchery/demo/run.sh"}}}}` + "\n"))
		if act := acc.CurrentAction(); act == nil || act.Kind != ActionKindToolCommand || act.Label != "Running demo" {
			t.Fatalf("during demo run_command: CurrentAction() = %+v, want Running demo", act)
		}

		// Metadata-only update_focus should not clobber active shell tool
		acc.Feed([]byte(`{"event":"step_update","step_update":{"step_index":417,"step_type":"tool","state":"ACTIVE","tool_name":"update_focus","tool_info":{"name":"update_focus","parameters":{"focus":"Running demo"}}}}` + "\n"))
		if act := acc.CurrentAction(); act == nil || act.Label != "Running demo" {
			t.Fatalf("after update_focus: CurrentAction() = %+v, want Running demo", act)
		}

		// Tool completes -> transitions back to LLM thinking
		acc.Feed([]byte(`{"event":"step_update","step_update":{"step_index":416,"step_type":"tool","state":"DONE","tool_name":"run_command","duration_seconds":543.0,"tool_info":{"name":"run_command","parameters":{"CommandLine":"sh .hatchery/demo/run.sh"}}}}` + "\n"))
		if act := acc.CurrentAction(); act == nil || act.Kind != ActionKindLLMThinking || act.Label != "LLM thinking" {
			t.Fatalf("after tool DONE: CurrentAction() = %+v, want LLM thinking", act)
		}

		// Active edit tool
		acc.Feed([]byte(`{"event":"step_update","step_update":{"step_index":420,"step_type":"tool","state":"ACTIVE","tool_name":"edit_file","tool_info":{"name":"edit_file","parameters":{"Path":"/work/workspace/Sources/App.swift"}}}}` + "\n"))
		if act := acc.CurrentAction(); act == nil || act.Kind != ActionKindToolEdit || act.Label != "Editing App.swift" {
			t.Fatalf("during edit_file: CurrentAction() = %+v, want Editing App.swift", act)
		}

		// Result clears active action
		acc.Feed([]byte(`{"event":"result","result":{"status":"success","response":"done"}}` + "\n"))
		if act := acc.CurrentAction(); act != nil {
			t.Fatalf("after result: CurrentAction() = %+v, want nil", act)
		}
	})

	t.Run("opencode lifecycle tracks running tool_use and thinking", func(t *testing.T) {
		t.Parallel()
		acc := NewStreamAccumulator("/work/workspace")

		acc.Feed([]byte(`{"type":"step_start","sessionID":"s1","model":"melious/glm-5.3"}` + "\n"))
		if act := acc.CurrentAction(); act == nil || act.Kind != ActionKindLLMThinking || act.Label != "LLM thinking" {
			t.Fatalf("after step_start: CurrentAction() = %+v", act)
		}

		acc.Feed([]byte(`{"type":"tool_use","sessionID":"s1","part":{"type":"tool","callID":"c1","tool":"bash","state":{"status":"running","input":{"command":"go test -race ./..."}}}}` + "\n"))
		if act := acc.CurrentAction(); act == nil || act.Kind != ActionKindToolCommand || act.Label != "Running go test" {
			t.Fatalf("during running bash: CurrentAction() = %+v", act)
		}

		acc.Feed([]byte(`{"type":"tool_use","sessionID":"s1","part":{"type":"tool","callID":"c1","tool":"bash","state":{"status":"completed","input":{"command":"go test -race ./..."},"metadata":{"exitCode":0}}}}` + "\n"))
		if act := acc.CurrentAction(); act == nil || act.Kind != ActionKindLLMThinking || act.Label != "LLM thinking" {
			t.Fatalf("after completed bash: CurrentAction() = %+v", act)
		}

		acc.Feed([]byte(`{"type":"step_finish","sessionID":"s1","part":{"type":"step-finish","reason":"stop"}}` + "\n"))
		if act := acc.CurrentAction(); act != nil {
			t.Fatalf("after stop step_finish: CurrentAction() = %+v, want nil", act)
		}
	})
}
