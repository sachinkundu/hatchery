package jobrunner

import (
	"errors"
	"strings"
)

// ValidateJobName checks whether name satisfies the job-runner specification.
func ValidateJobName(name string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("job name must not be empty")
	}
	return nil
}
