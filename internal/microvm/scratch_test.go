package microvm

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestScratchConstantsAndShellPath(t *testing.T) {
	if EnvScratchDir != "HATCHERY_SCRATCH_DIR" {
		t.Fatalf("EnvScratchDir = %q, want HATCHERY_SCRATCH_DIR", EnvScratchDir)
	}
	if GuestScratchDir != "/work/scratch" {
		t.Fatalf("GuestScratchDir = %q, want /work/scratch", GuestScratchDir)
	}
	if ScratchSubpathDemo != "demo" || ScratchSubpathDesign != "design" || ScratchSubpathLinear != "linear" || ScratchSubpathHooks != "hooks" {
		t.Fatalf("unexpected scratch subpaths: demo=%q design=%q linear=%q hooks=%q",
			ScratchSubpathDemo, ScratchSubpathDesign, ScratchSubpathLinear, ScratchSubpathHooks)
	}
	if StreamBundleTargetDesign != "design/approved" {
		t.Fatalf("StreamBundleTargetDesign = %q, want design/approved", StreamBundleTargetDesign)
	}
	if StreamBundleTargetLinear != "linear" {
		t.Fatalf("StreamBundleTargetLinear = %q, want linear", StreamBundleTargetLinear)
	}

	gotRoot := ScratchShellPath()
	wantRoot := `"${HATCHERY_SCRATCH_DIR:?HATCHERY_SCRATCH_DIR must be set}"`
	if gotRoot != wantRoot {
		t.Fatalf("ScratchShellPath() = %q, want %q", gotRoot, wantRoot)
	}
	gotDemo := ScratchShellPath(ScratchSubpathDemo, "run.sh")
	wantDemo := `"${HATCHERY_SCRATCH_DIR:?HATCHERY_SCRATCH_DIR must be set}/demo/run.sh"`
	if gotDemo != wantDemo {
		t.Fatalf("ScratchShellPath(demo, run.sh) = %q, want %q", gotDemo, wantDemo)
	}

	// Verify POSIX sh expansion succeeds when set and fails closed when unset.
	scratchDir := filepath.Join(t.TempDir(), "scratch with spaces")
	if err := os.MkdirAll(filepath.Join(scratchDir, "demo"), 0o750); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", "printf '%s' "+gotDemo)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), EnvScratchDir + "=" + scratchDir}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sh expansion with %s set failed: %v (%s)", EnvScratchDir, err, string(out))
	}
	wantPath := filepath.Join(scratchDir, "demo", "run.sh")
	if string(out) != wantPath {
		t.Fatalf("expanded path = %q, want %q", string(out), wantPath)
	}

	unsetCmd := exec.Command("/bin/sh", "-c", "printf '%s' "+gotDemo)
	unsetCmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	if out, err := unsetCmd.CombinedOutput(); err == nil || !strings.Contains(string(out), EnvScratchDir) {
		t.Fatalf("expected fail-closed error when %s unset, got err=%v out=%q", EnvScratchDir, err, string(out))
	}
}
