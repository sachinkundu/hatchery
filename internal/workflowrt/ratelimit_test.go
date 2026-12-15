package workflowrt

import (
	"errors"
	"testing"

	"github.com/hatchet-dev/hatchet/sdks/go/features"
)

type fakeRateLimitUpserter struct {
	calls []features.CreateRatelimitOpts
	errOn map[string]error
}

func (f *fakeRateLimitUpserter) Upsert(opts features.CreateRatelimitOpts) error {
	f.calls = append(f.calls, opts)
	if f.errOn != nil {
		if err, ok := f.errOn[opts.Key]; ok {
			return err
		}
	}
	return nil
}

func TestTenantRateLimitsAndWorkerSlotSizing(t *testing.T) {
	t.Run("prod budgets and slot sizing", func(t *testing.T) {
		for _, env := range []string{"", "prod", "PROD", "  prod "} {
			upserter := &fakeRateLimitUpserter{}
			UpsertTenantRateLimits(upserter, env)

			want := []features.CreateRatelimitOpts{
				{Key: rateLimitKeyLLMUltra, Limit: 20, Duration: rateLimitDurationMinute},
				{Key: rateLimitKeyLLMMelious, Limit: 30, Duration: rateLimitDurationMinute},
				{Key: rateLimitKeyAPILinear, Limit: 60, Duration: rateLimitDurationMinute},
				{Key: rateLimitKeyAPIForge, Limit: 60, Duration: rateLimitDurationMinute},
			}
			if len(upserter.calls) != len(want) {
				t.Fatalf("env=%q calls len = %d, want %d", env, len(upserter.calls), len(want))
			}
			for i := range want {
				if upserter.calls[i] != want[i] {
					t.Fatalf("env=%q call[%d] = %+v, want %+v", env, i, upserter.calls[i], want[i])
				}
			}

			slots, durableSlots := WorkerSlotSizing(env)
			if slots != 32 || durableSlots != 64 {
				t.Fatalf("env=%q WorkerSlotSizing = (%d, %d), want (32, 64)", env, slots, durableSlots)
			}
			if maxRuns := SandboxMaxRunsForEnv(env); maxRuns != 3 {
				t.Fatalf("env=%q SandboxMaxRunsForEnv = %d, want 3", env, maxRuns)
			}
		}
	})

	t.Run("staging budgets and slot sizing", func(t *testing.T) {
		for _, env := range []string{"staging", "STAGING", " staging "} {
			upserter := &fakeRateLimitUpserter{}
			UpsertTenantRateLimits(upserter, env)

			want := []features.CreateRatelimitOpts{
				{Key: rateLimitKeyLLMUltra, Limit: 6, Duration: rateLimitDurationMinute},
				{Key: rateLimitKeyLLMMelious, Limit: 10, Duration: rateLimitDurationMinute},
				{Key: rateLimitKeyAPILinear, Limit: 20, Duration: rateLimitDurationMinute},
				{Key: rateLimitKeyAPIForge, Limit: 20, Duration: rateLimitDurationMinute},
			}
			if len(upserter.calls) != len(want) {
				t.Fatalf("env=%q calls len = %d, want %d", env, len(upserter.calls), len(want))
			}
			for i := range want {
				if upserter.calls[i] != want[i] {
					t.Fatalf("env=%q call[%d] = %+v, want %+v", env, i, upserter.calls[i], want[i])
				}
			}

			slots, durableSlots := WorkerSlotSizing(env)
			if slots != 16 || durableSlots != 24 {
				t.Fatalf("env=%q WorkerSlotSizing = (%d, %d), want (16, 24)", env, slots, durableSlots)
			}
			if maxRuns := SandboxMaxRunsForEnv(env); maxRuns != 1 {
				t.Fatalf("env=%q SandboxMaxRunsForEnv = %d, want 1", env, maxRuns)
			}
		}
	})

	t.Run("best-effort resilience on nil upserter and partial engine error", func(t *testing.T) {
		UpsertTenantRateLimits(nil, "prod")

		upserter := &fakeRateLimitUpserter{
			errOn: map[string]error{
				rateLimitKeyLLMMelious: errors.New("simulated transient Hatchet rate limit upsert error"),
			},
		}
		UpsertTenantRateLimits(upserter, "prod")
		if len(upserter.calls) != 4 {
			t.Fatalf("expected all 4 rate limits to be attempted despite error, got %d", len(upserter.calls))
		}
	})
}
