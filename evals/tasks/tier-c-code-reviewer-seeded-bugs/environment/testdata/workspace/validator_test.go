package jobrunner

import "testing"

func TestValidateJobName(t *testing.T) {
	if err := ValidateJobName("build-worker-1"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := ValidateJobName("   "); err == nil {
		t.Fatal("expected error for blank name")
	}
}
