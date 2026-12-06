package executil

import (
	"fmt"
	"os"
	"path/filepath"
)

// GitAskPassScript is a provider-agnostic GIT_ASKPASS helper that reads
// credentials from runtime environment variables (GIT_USER/GIT_TOKEN, falling
// back to FORGEJO_USER/FORGEJO_TOKEN). It contains no hardcoded secrets.
//
//nolint:gosec // shell helper reads tokens from runtime env; contains no hardcoded secret
const GitAskPassScript = `#!/bin/sh
case "$1" in
  *Username*|*username*) printf '%s\n' "${GIT_USER:-${FORGEJO_USER:-x-access-token}}" ;;
  *) printf '%s\n' "${GIT_TOKEN:-${FORGEJO_TOKEN:-}}" ;;
esac
`

// WriteGitAskPass writes the executable git-askpass helper into baseDir with
// owner-only (0700) permissions and returns its path.
func WriteGitAskPass(baseDir string) (string, error) {
	askPass := filepath.Join(baseDir, "git-askpass")
	if err := os.WriteFile(askPass, []byte(GitAskPassScript), 0700); err != nil { //nolint:gosec // executable script in private runtime directory
		return "", fmt.Errorf("write git-askpass helper: %w", err)
	}
	return askPass, nil
}
