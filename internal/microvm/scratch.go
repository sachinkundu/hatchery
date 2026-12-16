package microvm

import (
	"fmt"
	"path"
)

const (
	// EnvScratchDir is the environment variable exported into every Linux
	// Firecracker and macOS sandbox step pointing to the persistent out-of-repo
	// scratch directory (sibling of the repo workspace).
	EnvScratchDir = "HATCHERY_SCRATCH_DIR"

	// GuestScratchDir is the canonical persistent out-of-repo scratch directory
	// inside Linux Firecracker microVMs (sibling of /work/workspace on /dev/vdd).
	GuestScratchDir = "/work/scratch"

	// Canonical relative subpaths under $HATCHERY_SCRATCH_DIR.
	ScratchSubpathDemo     = "demo"
	ScratchSubpathDesign   = "design"
	ScratchSubpathLinear   = "linear"
	ScratchSubpathHooks    = "hooks"
	ScratchSubpathFeedback = "feedback"
)

// ScratchShellPath returns a double-quoted POSIX shell expression rooted at
// $HATCHERY_SCRATCH_DIR (failing closed if unset), e.g.
// `"${HATCHERY_SCRATCH_DIR:?HATCHERY_SCRATCH_DIR must be set}/demo/run.sh"`.
func ScratchShellPath(elems ...string) string {
	rel := path.Clean(path.Join(elems...))
	if rel == "" || rel == "." {
		return fmt.Sprintf(`"${%s:?%s must be set}"`, EnvScratchDir, EnvScratchDir)
	}
	return fmt.Sprintf(`"${%s:?%s must be set}/%s"`, EnvScratchDir, EnvScratchDir, rel)
}
