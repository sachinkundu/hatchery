package microvm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strings"
	"time"
)

const (
	RunLimit                 = 24 * time.Hour
	TimeoutFixture           = 30 * time.Second
	HeartbeatInterval        = 2 * time.Second
	HeartbeatGrace           = time.Minute
	MaxBundleBytes           = 256 << 20
	MaxLogBytes              = 8 << 20
	MacMaxLogBytes           = 32 << 20
	DefaultLogReadChunkBytes = 2 << 20
	MaxArchiveBytes          = 128 << 20
	LegacyWorkspaceBytes     = 2 << 30
	WorkspaceBytes           = 8 << 30
	PreviewBytes             = 4096
	MaxRequestBytes          = 2 << 20
	InputOffset              = MaxRequestBytes + 512

	MaxResultBytes = 4092
	ProgressOffset = 4096
	StdoutOffset   = 8192
	StderrOffset   = StdoutOffset + MaxLogBytes
	ArchiveOffset  = StderrOffset + MaxLogBytes
	ResultDiskSize = ArchiveOffset + MaxArchiveBytes
)

var (
	uuidPattern   = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
	stagePattern  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	jobIDPattern  = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}(?:-[a-z][a-z0-9-]{0,31}-[0-9]{1,4})?$`)
	bundlePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,119}\.tar(\.gz)?$`)
	imagePattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}\.ext4$`)
	modelPattern  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,127}$`)
)

const (
	CredentialAgy     = "agy"
	CredentialForgejo = "forgejo"
	CredentialGitHub  = "github"
)

func ValidJobID(id string) bool { return jobIDPattern.MatchString(id) }

// ValidWorkspaceSize reports whether size matches the current 8 GiB or legacy
// 2 GiB workspace.ext4 disk size.
func ValidWorkspaceSize(size int64) bool {
	return size == WorkspaceBytes || size == LegacyWorkspaceBytes
}

// ValidImageName reports whether name is a safe custom rootfs image filename.
func ValidImageName(name string) bool {
	return imagePattern.MatchString(name) && !strings.Contains(name, "..") && !strings.Contains(name, "/")
}

// ValidCredential reports whether name is a supported runtime credential profile.
func ValidCredential(name string) bool {
	return name == CredentialAgy || name == CredentialForgejo || name == CredentialGitHub
}

// StepJobID constructs a per-step sandbox job ID of the form
// "<workflow-run-id>-<stage>-<cycle>" for multi-step workflows.
func StepJobID(workflowRunID, stage string, cycle int) (string, error) {
	if !uuidPattern.MatchString(workflowRunID) {
		return "", errors.New("workflow run ID must be a lowercase UUID")
	}
	if !stagePattern.MatchString(stage) {
		return "", errors.New("stage must be a lowercase slug")
	}
	if cycle < 1 || cycle > 9999 {
		return "", errors.New("cycle must be between 1 and 9999")
	}
	id := fmt.Sprintf("%s-%s-%d", workflowRunID, stage, cycle)
	if !ValidJobID(id) {
		return "", errors.New("invalid step job ID")
	}
	return id, nil
}

type Request struct {
	Source      string   `json:"source,omitempty"`
	Command     string   `json:"command,omitempty"`
	Bundle      string   `json:"bundle,omitempty"`
	ResumeFrom  string   `json:"resume_from,omitempty"`
	Image       string   `json:"image,omitempty"`
	Model       string   `json:"model,omitempty"`
	Credentials []string `json:"credentials,omitempty"`
	Fixture     bool     `json:"timeout_fixture,omitempty"`
}

// StepInput is the Hatchet task input schema shared by sandbox-job (Firecracker)
// and ios-sandbox-job (macOS).
type StepInput struct {
	Command    string `json:"command"`
	Bundle     string `json:"bundle,omitempty"`
	ResumeFrom string `json:"resume_from,omitempty"`
	// Image selects an optional custom Firecracker rootfs image (.ext4); ignored by macOS runners.
	Image        string   `json:"image,omitempty"`
	Stage        string   `json:"stage,omitempty"`
	Cycle        int      `json:"cycle,omitempty"`
	Model        string   `json:"model,omitempty"`
	Credentials  []string `json:"credentials,omitempty"`
	WorkingDir   string   `json:"working_dir,omitempty"`
	CacheKey     string   `json:"cache_key,omitempty"`
	DeveloperDir string   `json:"developer_dir,omitempty"`
}

// LogReadInput identifies a saved log stream for a completed or running job.
type LogReadInput struct {
	JobID  string `json:"job_id"`
	Name   string `json:"name"`
	Offset int64  `json:"offset,omitempty"`
	Limit  int64  `json:"limit,omitempty"`
}

// LogReadResult returns the captured log content for a job stream.
type LogReadResult struct {
	Content    string `json:"content"`
	NextOffset int64  `json:"next_offset,omitempty"`
	EOF        bool   `json:"eof,omitempty"`
}

func (r Request) Validate() error {
	if (r.Source == "") == (r.Command == "") {
		return errors.New("provide exactly one of source or command")
	}
	if r.Source != "" {
		return r.validateSource()
	}
	return r.validateCommand()
}

func (r Request) validateSource() error {
	if r.Bundle != "" || r.ResumeFrom != "" {
		return errors.New("workspace inputs require a command")
	}
	if r.Image != "" {
		return errors.New("image requires a command")
	}
	if r.Model != "" || len(r.Credentials) > 0 {
		return errors.New("model and credentials require a command")
	}
	if r.Fixture && r.Source != FixtureSource {
		return errors.New("timeout fixture requires the built-in source")
	}
	return nil
}

func (r Request) validateCommand() error {
	if r.Fixture {
		return errors.New("timeout fixture requires the built-in source")
	}
	if r.Bundle != "" && !bundlePattern.MatchString(r.Bundle) {
		return errors.New("bundle must be the name of a staged .tar or .tar.gz file")
	}
	if r.ResumeFrom != "" && (r.Bundle != "" || !ValidJobID(r.ResumeFrom)) {
		return errors.New("resume_from must be a job ID and is exclusive with bundle")
	}
	if r.Image != "" && !ValidImageName(r.Image) {
		return errors.New("image must be a valid lowercase .ext4 filename without path traversal")
	}
	if r.Model != "" && !modelPattern.MatchString(r.Model) {
		return errors.New("model must be a valid model identifier")
	}
	return validateCredentials(r.Credentials)
}

func validateCredentials(creds []string) error {
	seen := make(map[string]struct{}, len(creds))
	for _, cred := range creds {
		if !ValidCredential(cred) {
			return fmt.Errorf("unknown credential %q", cred)
		}
		if _, dup := seen[cred]; dup {
			return fmt.Errorf("duplicate credential %q", cred)
		}
		seen[cred] = struct{}{}
	}
	return nil
}

const FixtureSource = `package main

import (
	"fmt"
	"time"
)

func main() {
	fmt.Println("timeout fixture started")
	time.Sleep(2 * time.Minute)
}
`

type GuestInput struct {
	Request
	BundleBytes int64             `json:"bundle_bytes,omitempty"`
	Secrets     map[string]string `json:"secrets,omitempty"`
}

type GuestResult struct {
	Stage        string `json:"stage"`
	ExitStatus   *int   `json:"exit_status"`
	Error        string `json:"error,omitempty"`
	ArchiveBytes int64  `json:"archive_bytes,omitempty"`
	ArchiveError string `json:"archive_error,omitempty"`
}

type Result struct {
	ID              string     `json:"job_id"`
	State           string     `json:"state"`
	Stage           string     `json:"stage"`
	Stdout          string     `json:"stdout"`
	Stderr          string     `json:"stderr"`
	StdoutBytes     int64      `json:"stdout_bytes"`
	StderrBytes     int64      `json:"stderr_bytes"`
	ExitStatus      *int       `json:"exit_status"`
	OutputTruncated bool       `json:"output_truncated"`
	TimedOut        bool       `json:"timed_out"`
	Error           string     `json:"error,omitempty"`
	ArtifactDir     string     `json:"artifact_dir"`
	Workspace       string     `json:"workspace,omitempty"`
	Archive         string     `json:"archive,omitempty"`
	ArchiveError    string     `json:"archive_error,omitempty"`
	XcodeVersion    string     `json:"xcode_version,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
}

type Progress struct {
	Sequence  uint64
	Stdout    uint64
	Stderr    uint64
	Truncated bool
}

func ReadProgress(r io.ReaderAt) (Progress, error) {
	var sector [512]byte
	if _, err := r.ReadAt(sector[:], ProgressOffset); err != nil {
		return Progress{}, err
	}
	p := Progress{
		Sequence:  binary.LittleEndian.Uint64(sector[0:8]),
		Stdout:    binary.LittleEndian.Uint64(sector[8:16]),
		Stderr:    binary.LittleEndian.Uint64(sector[16:24]),
		Truncated: sector[24] == 1,
	}
	if p.Stdout > MaxLogBytes || p.Stderr > MaxLogBytes {
		return Progress{}, errors.New("guest log counters exceed capacity")
	}
	return p, nil
}

func WriteProgress(w io.WriterAt, p Progress) error {
	var sector [512]byte
	binary.LittleEndian.PutUint64(sector[0:8], p.Sequence)
	binary.LittleEndian.PutUint64(sector[8:16], p.Stdout)
	binary.LittleEndian.PutUint64(sector[16:24], p.Stderr)
	if p.Truncated {
		sector[24] = 1
	}
	_, err := w.WriteAt(sector[:], ProgressOffset)
	return err
}

var ErrNoFrame = errors.New("block device has no committed frame")

// ReadFrame reads a length-prefixed payload from a raw block device or its backing file.
func ReadFrame(r io.ReaderAt, limit int) ([]byte, error) {
	var header [4]byte
	if _, err := r.ReadAt(header[:], 0); err != nil {
		return nil, err
	}
	size := binary.LittleEndian.Uint32(header[:])
	if size == 0 {
		return nil, ErrNoFrame
	}
	if limit < 0 || int64(size) > int64(limit) {
		return nil, fmt.Errorf("frame too large: %d bytes", size)
	}
	payload := make([]byte, size)
	_, err := r.ReadAt(payload, int64(len(header)))
	return payload, err
}

// WriteFrame publishes the header only after the payload has been flushed.
func WriteFrame(w interface {
	io.WriterAt
	Sync() error
}, payload []byte) error {
	if len(payload) > math.MaxUint32 {
		return fmt.Errorf("frame too large: %d bytes", len(payload))
	}
	var header [4]byte
	if _, err := w.WriteAt(payload, int64(len(header))); err != nil {
		return err
	}
	if err := w.Sync(); err != nil {
		return err
	}
	binary.LittleEndian.PutUint32(header[:], uint32(len(payload))) //nolint:gosec // length verified <= math.MaxUint32 above
	if _, err := w.WriteAt(header[:], 0); err != nil {
		return err
	}
	return w.Sync()
}
