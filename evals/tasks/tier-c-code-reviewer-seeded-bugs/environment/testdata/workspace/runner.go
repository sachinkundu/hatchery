package jobrunner

import (
	"context"
	"os/exec"
)

// RunHook executes a configured post-job hook command.
func RunHook(ctx context.Context, hookCmd string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", hookCmd)
	return cmd.CombinedOutput()
}
