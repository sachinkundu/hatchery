package maccloud

import (
	"context"
	"time"
)

// SessionState describes the lifecycle state of a cloud macOS host session.
type SessionState string

const (
	StateQueued       SessionState = "queued"
	StateProvisioning SessionState = "provisioning"
	StateReady        SessionState = "ready"
	StateStopping     SessionState = "stopping"
	StateStopped      SessionState = "stopped"
	StateError        SessionState = "error"
)

// StopNotice warns that a cloud macOS host is approaching an automatic stop boundary.
type StopNotice struct {
	MinutesLeft int        `json:"minutes_left"`
	Reason      string     `json:"reason,omitempty"`
	Message     string     `json:"message,omitempty"`
	At          *time.Time `json:"at,omitempty"`
	StopsAt     *time.Time `json:"stops_at,omitempty"`
}

// HostSession represents an active or terminating cloud macOS session.
type HostSession struct {
	ID         string       `json:"id"`
	Provider   string       `json:"provider"`
	State      SessionState `json:"state"`
	DriveName  string       `json:"drive_name,omitempty"`
	InLine     bool         `json:"in_line,omitempty"`
	Purpose    string       `json:"purpose,omitempty"`
	CreatedAt  time.Time    `json:"created_at,omitzero"`
	ExpiresAt  *time.Time   `json:"expires_at,omitempty"`
	StopNotice *StopNotice  `json:"stop_notice,omitempty"`
	Error      string       `json:"error,omitempty"`
}

// StartRequest specifies persistent drive and lifetime limits for a cloud macOS host.
type StartRequest struct {
	DriveName          string
	MaxDurationSeconds int
	IdleTimeoutSeconds int
}

// BootstrapFile describes a file staged onto a cloud macOS host before executing commands.
type BootstrapFile struct {
	Path       string
	Content    []byte
	Executable bool
}

// ExecSpec describes a command executed on a cloud macOS host.
type ExecSpec struct {
	Argv           []string
	Cwd            string
	TimeoutSeconds int
}

// ExecResult captures the outcome of a command executed on a cloud macOS host.
type ExecResult struct {
	JobID    string `json:"job_id,omitempty"`
	State    string `json:"state,omitempty"`
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout,omitempty"`
	Stderr   string `json:"stderr,omitempty"`
	Error    string `json:"error,omitempty"`
}

// MacHostProvider is the vendor-agnostic control plane interface for on-demand
// cloud macOS failover hosts.
type MacHostProvider interface {
	Name() string
	EnsureRunning(ctx context.Context, req StartRequest) (HostSession, error)
	Status(ctx context.Context, sessionID string) (HostSession, error)
	WriteFile(ctx context.Context, sessionID string, file BootstrapFile) error
	Exec(ctx context.Context, sessionID string, spec ExecSpec) (ExecResult, error)
	Extend(ctx context.Context, sessionID string, minutes int) (HostSession, error)
	Stop(ctx context.Context, sessionID string) error
}
