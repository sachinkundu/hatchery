package cockpit

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Execution slot identifiers and pool capacities corresponding to Hatchery workers.
const (
	SlotLinuxVM  = "linux_vm"
	SlotMacOSIOS = "macos_ios"

	DefaultLinuxVMCapacity  = 3
	StagingLinuxVMCapacity  = 1
	DefaultMacOSIOSCapacity = 1
)

// SlotCandidate describes a non-terminal, non-human-gated run competing for a worker execution slot.
type SlotCandidate struct {
	RunID            string
	IssueID          string
	Workflow         string
	Slot             string
	VerifyingIssueID string
	Executing        bool
	SlotConfirmed    bool
	EnqueuedAt       time.Time
	StartedAt        time.Time
}

// SlotAssignment captures the resolved slot status for a single candidate run.
type SlotAssignment struct {
	Slot               string
	Active             bool
	SlotIndex          int
	QueuePosition      int
	BlockingIssueID    string
	AdditionalBlockers int
	QueueBadge         string
	WaitSeconds        float64
}

// SlotForCodeRunner maps a project or run code_runner value to its execution slot.
func SlotForCodeRunner(codeRunner string) string {
	if strings.EqualFold(strings.TrimSpace(codeRunner), "macos") {
		return SlotMacOSIOS
	}
	return SlotLinuxVM
}

// LinuxVMCapacityForEnv returns the tenant-scoped Linux microVM slot cap
// (1 for staging, 3 for production / default).
func LinuxVMCapacityForEnv(env string) int {
	if strings.EqualFold(strings.TrimSpace(env), EnvStaging) {
		return StagingLinuxVMCapacity
	}
	return DefaultLinuxVMCapacity
}

// ResolveSlots computes multi-slot occupancy for linux_vm (default capacity 3) and
// macos_ios (default capacity 1) along with deterministic FIFO queue assignments.
func ResolveSlots(candidates []SlotCandidate, now time.Time) (SlotOccupancy, map[string]SlotAssignment) {
	return ResolveSlotsWithCapacity(candidates, DefaultLinuxVMCapacity, DefaultMacOSIOSCapacity, now)
}

// ResolveSlotsForEnv resolves slot occupancy using the tenant environment's Linux VM
// capacity policy (prod <= 3, staging <= 1) and macOS capacity (1).
func ResolveSlotsForEnv(env string, candidates []SlotCandidate, now time.Time) (SlotOccupancy, map[string]SlotAssignment) {
	return ResolveSlotsWithCapacity(candidates, LinuxVMCapacityForEnv(env), DefaultMacOSIOSCapacity, now)
}

// ResolveSlotsWithCapacity computes pool occupancy for explicit linux_vm and macos_ios capacities.
func ResolveSlotsWithCapacity(
	candidates []SlotCandidate,
	linuxCapacity, macCapacity int,
	now time.Time,
) (SlotOccupancy, map[string]SlotAssignment) {
	if linuxCapacity <= 0 {
		linuxCapacity = DefaultLinuxVMCapacity
	}
	if macCapacity <= 0 {
		macCapacity = DefaultMacOSIOSCapacity
	}

	bySlot := map[string][]SlotCandidate{
		SlotLinuxVM:  nil,
		SlotMacOSIOS: nil,
	}
	for _, c := range candidates {
		slot := normalizeSlot(c.Slot)
		c.Slot = slot
		bySlot[slot] = append(bySlot[slot], c)
	}

	assignments := make(map[string]SlotAssignment, len(candidates))
	linuxState := resolveSlotPool(SlotLinuxVM, linuxCapacity, bySlot[SlotLinuxVM], now, assignments)
	macState := resolveSlotPool(SlotMacOSIOS, macCapacity, bySlot[SlotMacOSIOS], now, assignments)

	return SlotOccupancy{
		LinuxVM:  linuxState,
		MacOSIOS: macState,
	}, assignments
}

func normalizeSlot(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), SlotMacOSIOS) {
		return SlotMacOSIOS
	}
	return SlotLinuxVM
}

func resolveSlotPool(
	slot string,
	capacity int,
	candidates []SlotCandidate,
	now time.Time,
	out map[string]SlotAssignment,
) SlotState {
	state := SlotState{
		Slot:     slot,
		Capacity: capacity,
	}
	if len(candidates) == 0 {
		return state
	}

	var executing []SlotCandidate
	var queued []SlotCandidate
	for _, c := range candidates {
		if c.Executing {
			executing = append(executing, c)
		} else {
			queued = append(queued, c)
		}
	}

	slices.SortFunc(executing, compareExecutingCandidates)

	activeLimit := min(len(executing), capacity)
	if activeLimit > 0 {
		populateActiveSlotState(&state, slot, executing[:activeLimit], out)
		if len(executing) > activeLimit {
			queued = append(queued, executing[activeLimit:]...)
		}
	}

	slices.SortFunc(queued, compareQueuedCandidates)
	state.QueueDepth = len(queued)

	primaryBlocker, extraBlockers := resolveQueueBlockers(state)
	for idx, c := range queued {
		pos := idx + 1
		waitSec := computeWaitSeconds(c.EnqueuedAt, now)
		badge := formatQueueBadge(pos, c.Workflow, c.VerifyingIssueID, primaryBlocker, extraBlockers)
		out[c.RunID] = SlotAssignment{
			Slot:               slot,
			Active:             false,
			QueuePosition:      pos,
			BlockingIssueID:    primaryBlocker,
			AdditionalBlockers: extraBlockers,
			QueueBadge:         badge,
			WaitSeconds:        waitSec,
		}
	}

	return state
}

func populateActiveSlotState(
	state *SlotState,
	slot string,
	active []SlotCandidate,
	out map[string]SlotAssignment,
) {
	state.Busy = true
	state.ActiveCount = len(active)
	state.ActiveRunID = active[0].RunID
	state.ActiveIssueID = active[0].IssueID
	state.ActiveSlots = make([]ActiveSlotRun, 0, len(active))
	state.ActiveIssues = make([]string, 0, len(active))
	state.ActiveRunIDs = make([]string, 0, len(active))

	for idx, c := range active {
		issue := strings.TrimSpace(c.IssueID)
		runID := strings.TrimSpace(c.RunID)
		state.ActiveSlots = append(state.ActiveSlots, ActiveSlotRun{
			SlotIndex: idx,
			IssueID:   issue,
			RunID:     runID,
		})
		if issue != "" {
			state.ActiveIssues = append(state.ActiveIssues, issue)
		}
		if runID != "" {
			state.ActiveRunIDs = append(state.ActiveRunIDs, runID)
		}
		out[c.RunID] = SlotAssignment{
			Slot:      slot,
			Active:    true,
			SlotIndex: idx,
		}
	}
	if state.ActiveIssueID == "" && len(state.ActiveIssues) > 0 {
		state.ActiveIssueID = state.ActiveIssues[0]
	}
}

func resolveQueueBlockers(state SlotState) (string, int) {
	if len(state.ActiveIssues) == 0 {
		return strings.TrimSpace(state.ActiveIssueID), 0
	}
	return state.ActiveIssues[0], len(state.ActiveIssues) - 1
}

func compareExecutingCandidates(a, b SlotCandidate) int {
	if a.SlotConfirmed != b.SlotConfirmed {
		if a.SlotConfirmed {
			return -1
		}
		return 1
	}
	ta := effectiveStartTime(a)
	tb := effectiveStartTime(b)
	if c := ta.Compare(tb); c != 0 {
		return c
	}
	if c := a.EnqueuedAt.Compare(b.EnqueuedAt); c != 0 {
		return c
	}
	return cmp.Compare(a.RunID, b.RunID)
}

func compareQueuedCandidates(a, b SlotCandidate) int {
	if c := a.EnqueuedAt.Compare(b.EnqueuedAt); c != 0 {
		return c
	}
	return cmp.Compare(a.RunID, b.RunID)
}

func effectiveStartTime(c SlotCandidate) time.Time {
	if !c.StartedAt.IsZero() {
		return c.StartedAt
	}
	return c.EnqueuedAt
}

func computeWaitSeconds(enqueuedAt, now time.Time) float64 {
	if enqueuedAt.IsZero() || now.IsZero() {
		return 0
	}
	diff := now.Sub(enqueuedAt).Seconds()
	if diff < 0 {
		return 0
	}
	return diff
}

func formatQueueBadge(pos int, workflow, verifyingIssueID, blockingIssueID string, additionalBlockers int) string {
	wf := strings.ToLower(strings.TrimSpace(workflow))
	verifying := strings.TrimSpace(verifyingIssueID)
	blocking := strings.TrimSpace(blockingIssueID)

	if wf == "exploratory-flow" && verifying != "" {
		return fmt.Sprintf("QUEUED #%d · VERIFYING %s", pos, verifying)
	}
	if blocking != "" {
		if additionalBlockers > 0 {
			return fmt.Sprintf("QUEUED #%d · BEHIND %s +%d", pos, blocking, additionalBlockers)
		}
		return fmt.Sprintf("QUEUED #%d · BEHIND %s", pos, blocking)
	}
	return fmt.Sprintf("QUEUED #%d", pos)
}
