package jobrunner

import (
	"sync"
	"testing"
)

func TestRegistryConcurrent(t *testing.T) {
	reg := NewRegistry()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				reg.Record("job-a")
			}
		}()
	}
	wg.Wait()
	if got := reg.Count("job-a"); got != 400 {
		t.Fatalf("got %d, want 400", got)
	}
}
