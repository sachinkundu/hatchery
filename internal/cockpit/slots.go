package cockpit

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Execution slot identifiers corresponding to single-slot Hatchery workers.
const (
	SlotLinuxVM  = "linux_vm"
	SlotMacOSIOS = "macos_ios"
)

// SlotCandidate describes a non-terminal, non-human-gated run competing for a single execution slot.
type SlotCandidate struct {
	RunID            string
	IssueID          string
	Workflow         string
	Slot             string
	VerifyingIssueID string
	Executing        bool
	EnqueuedAt       time.Time
	StartedAt        time.Time
}

// SlotAssignment captures the resolved slot status for a single candidate run.
type SlotAssignment struct {
	Slot            string
	Active          bool
	QueuePosition   int
	BlockingIssueID string
	QueueBadge      string
	WaitSeconds     float64
}

// SlotForCodeRunner maps a project or run code_runner value to its execution slot.
func SlotForCodeRunner(codeRunner string) string {
	if strings.EqualFold(strings.TrimSpace(codeRunner), "macos") {
		return SlotMacOSIOS
	}
	return SlotLinuxVM
}

// ResolveSlots computes single-slot occupancy for linux_vm and macos_ios and deterministic
// FIFO queue assignments for every contending candidate run.
func ResolveSlots(candidates []SlotCandidate, now time.Time) (SlotOccupancy, map[string]SlotAssignment) {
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
	linuxState := resolveSingleSlot(SlotLinuxVM, bySlot[SlotLinuxVM], now, assignments)
	macState := resolveSingleSlot(SlotMacOSIOS, bySlot[SlotMacOSIOS], now, assignments)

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

func resolveSingleSlot(
	slot string,
	candidates []SlotCandidate,
	now time.Time,
	out map[string]SlotAssignment,
) SlotState {
	state := SlotState{Slot: slot}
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

	if len(executing) > 0 {
		active := executing[0]
		state.Busy = true
		state.ActiveIssueID = active.IssueID
		state.ActiveRunID = active.RunID
		out[active.RunID] = SlotAssignment{
			Slot:   slot,
			Active: true,
		}
		if len(executing) > 1 {
			queued = append(queued, executing[1:]...)
		}
	}

	slices.SortFunc(queued, compareQueuedCandidates)
	state.QueueDepth = len(queued)

	for idx, c := range queued {
		pos := idx + 1
		waitSec := computeWaitSeconds(c.EnqueuedAt, now)
		badge := formatQueueBadge(pos, c.Workflow, c.VerifyingIssueID, state.ActiveIssueID)
		out[c.RunID] = SlotAssignment{
			Slot:            slot,
			Active:          false,
			QueuePosition:   pos,
			BlockingIssueID: state.ActiveIssueID,
			QueueBadge:      badge,
			WaitSeconds:     waitSec,
		}
	}

	return state
}

func compareExecutingCandidates(a, b SlotCandidate) int {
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

func formatQueueBadge(pos int, workflow, verifyingIssueID, blockingIssueID string) string {
	wf := strings.ToLower(strings.TrimSpace(workflow))
	verifying := strings.TrimSpace(verifyingIssueID)
	blocking := strings.TrimSpace(blockingIssueID)

	if wf == "exploratory-flow" && verifying != "" {
		return fmt.Sprintf("QUEUED #%d · VERIFYING %s", pos, verifying)
	}
	if blocking != "" {
		return fmt.Sprintf("QUEUED #%d · BEHIND %s", pos, blocking)
	}
	return fmt.Sprintf("QUEUED #%d", pos)
}
