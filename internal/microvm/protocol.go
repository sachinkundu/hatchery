package microvm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"time"
)

const (
	RunLimit          = 24 * time.Hour
	TimeoutFixture    = 30 * time.Second
	HeartbeatInterval = 2 * time.Second
	HeartbeatGrace    = time.Minute
	MaxBundleBytes    = 256 << 20
	MaxLogBytes       = 8 << 20
	MaxArchiveBytes   = 128 << 20
	WorkspaceBytes    = 2 << 30
	PreviewBytes      = 4096
	MaxRequestBytes   = 2 << 20
	InputOffset       = MaxRequestBytes + 512

	MaxResultBytes = 4092
	ProgressOffset = 4096
	StdoutOffset   = 8192
	StderrOffset   = StdoutOffset + MaxLogBytes
	ArchiveOffset  = StderrOffset + MaxLogBytes
	ResultDiskSize = ArchiveOffset + MaxArchiveBytes
)

var (
	jobIDPattern  = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
	bundlePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,119}\.tar(\.gz)?$`)
)

func ValidJobID(id string) bool { return jobIDPattern.MatchString(id) }

type Request struct {
	Source     string `json:"source,omitempty"`
	Command    string `json:"command,omitempty"`
	Bundle     string `json:"bundle,omitempty"`
	ResumeFrom string `json:"resume_from,omitempty"`
	Fixture    bool   `json:"timeout_fixture,omitempty"`
}

func (r Request) Validate() error {
	if (r.Source == "") == (r.Command == "") {
		return errors.New("provide exactly one of source or command")
	}
	if r.Source != "" && (r.Bundle != "" || r.ResumeFrom != "") {
		return errors.New("workspace inputs require a command")
	}
	if r.Fixture && (r.Source == "" || r.Source != FixtureSource) {
		return errors.New("timeout fixture requires the built-in source")
	}
	if r.Bundle != "" && !bundlePattern.MatchString(r.Bundle) {
		return errors.New("bundle must be the name of a staged .tar or .tar.gz file")
	}
	if r.ResumeFrom != "" && (r.Bundle != "" || !ValidJobID(r.ResumeFrom)) {
		return errors.New("resume_from must be a job ID and is exclusive with bundle")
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
	BundleBytes int64 `json:"bundle_bytes,omitempty"`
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
