package workflowrt

import (
	"log"
	"strings"

	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
	"github.com/hatchet-dev/hatchet/sdks/go/features"

	"hatchery/internal/linear"
)

const (
	rateLimitKeyLLMUltra   = "hatchery:llm:ultra"
	rateLimitKeyLLMMelious = "hatchery:llm:melious"
	rateLimitKeyAPILinear  = "hatchery:api:linear"
	rateLimitKeyAPIForge   = "hatchery:api:forge"

	rateLimitDurationMinute hatchet.RateLimitDuration = "minute"

	prodRateLimitLLMUltra   = 20
	prodRateLimitLLMMelious = 30
	prodRateLimitAPILinear  = 60
	prodRateLimitAPIForge   = 60

	stagingRateLimitLLMUltra   = 6
	stagingRateLimitLLMMelious = 10
	stagingRateLimitAPILinear  = 20
	stagingRateLimitAPIForge   = 20

	prodWorkerSlots        = 32
	prodWorkerDurableSlots = 64
	prodSandboxMaxRuns     = int32(3)

	stagingWorkerSlots        = 16
	stagingWorkerDurableSlots = 24
	stagingSandboxMaxRuns     = int32(1)
)

type rateLimitUpserter interface {
	Upsert(opts features.CreateRatelimitOpts) error
}

var _ rateLimitUpserter = (*features.RateLimitsClient)(nil)

func isStagingWorkerEnv(workerEnv string) bool {
	return strings.EqualFold(strings.TrimSpace(workerEnv), linear.EnvStaging)
}

func tenantRateLimitSpecs(workerEnv string) []features.CreateRatelimitOpts {
	if isStagingWorkerEnv(workerEnv) {
		return []features.CreateRatelimitOpts{
			{Key: rateLimitKeyLLMUltra, Limit: stagingRateLimitLLMUltra, Duration: rateLimitDurationMinute},
			{Key: rateLimitKeyLLMMelious, Limit: stagingRateLimitLLMMelious, Duration: rateLimitDurationMinute},
			{Key: rateLimitKeyAPILinear, Limit: stagingRateLimitAPILinear, Duration: rateLimitDurationMinute},
			{Key: rateLimitKeyAPIForge, Limit: stagingRateLimitAPIForge, Duration: rateLimitDurationMinute},
		}
	}
	return []features.CreateRatelimitOpts{
		{Key: rateLimitKeyLLMUltra, Limit: prodRateLimitLLMUltra, Duration: rateLimitDurationMinute},
		{Key: rateLimitKeyLLMMelious, Limit: prodRateLimitLLMMelious, Duration: rateLimitDurationMinute},
		{Key: rateLimitKeyAPILinear, Limit: prodRateLimitAPILinear, Duration: rateLimitDurationMinute},
		{Key: rateLimitKeyAPIForge, Limit: prodRateLimitAPIForge, Duration: rateLimitDurationMinute},
	}
}

// UpsertTenantRateLimits provisions tenant-scoped Hatchet upstream burst rate limits
// on worker startup. Errors are logged best-effort without aborting worker startup.
func UpsertTenantRateLimits(upserter rateLimitUpserter, workerEnv string) {
	if upserter == nil {
		return
	}
	envLabel := linear.EnvProd
	if isStagingWorkerEnv(workerEnv) {
		envLabel = linear.EnvStaging
	}
	for _, spec := range tenantRateLimitSpecs(envLabel) {
		if err := upserter.Upsert(spec); err != nil {
			log.Printf("upsert Hatchet rate limit %s (env=%s, limit=%d/%s) failed (non-fatal): %v",
				spec.Key, envLabel, spec.Limit, spec.Duration, err)
		}
	}
}

func WorkerSlotSizing(workerEnv string) (slots, durableSlots int) {
	if isStagingWorkerEnv(workerEnv) {
		return stagingWorkerSlots, stagingWorkerDurableSlots
	}
	return prodWorkerSlots, prodWorkerDurableSlots
}

func SandboxMaxRunsForEnv(workerEnv string) int32 {
	if isStagingWorkerEnv(workerEnv) {
		return stagingSandboxMaxRuns
	}
	return prodSandboxMaxRuns
}
