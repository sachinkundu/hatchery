//go:build linux

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"hatchery/internal/microvm"
	"hatchery/internal/rootfs"
)

const (
	hostHeadroomBytes uint64 = 4 << 30
	// minimumFreeBytes enforces a 12 GiB baseline admission floor so a single 8 GiB
	// sparse workspace.ext4 can fill completely while leaving ~4 GiB of host headroom.
	minimumFreeBytes uint64 = hostHeadroomBytes + uint64(microvm.WorkspaceBytes)
)

// requiredFreeBytes scales the free-disk admission floor with the number of active
// VM slots: 12 GiB for the 1st VM, 20 GiB for the 2nd VM, and 28 GiB for the 3rd VM.
func requiredFreeBytes(activeCount int) uint64 {
	if activeCount < 0 {
		activeCount = 0
	}
	return hostHeadroomBytes + uint64(activeCount+1)*uint64(microvm.WorkspaceBytes)
}

type jobRecord struct {
	microvm.Result
	RequestHash [32]byte `json:"request_hash"`
}

type activeSlot struct {
	slot      int
	jobID     string
	tenantEnv string
	image     string
	stop      context.CancelFunc
}

type jobServer struct {
	vmmUID, vmmGID int
	credentialsDir string
	runVMFn        func(ctx context.Context, slot tapSlotSpec, result *microvm.Result, request microvm.Request, bundle string, secrets map[string]string) error
	checkSpaceFn   func() error
	freeBytesFn    func(path string) (uint64, error)
	imageBuilder   *rootfs.Builder

	mu    sync.Mutex
	slots [runnerSlotCapacity]*activeSlot
}

var (
	errBusy        = errors.New("sandbox runner is busy")
	errConflict    = errors.New("job ID was submitted with a different request")
	errDiskSpace   = errors.New("sandbox storage has insufficient free space")
	errWorkspace   = errors.New("workspace bundle or saved workspace disk was not found")
	errRootfsImage = errors.New("rootfs image was not found")
)

func (s *jobServer) findActiveSlotLocked(jobID string) *activeSlot {
	if jobID == "" {
		return nil
	}
	for _, lease := range s.slots {
		if lease != nil && lease.jobID == jobID {
			return lease
		}
	}
	return nil
}

func (s *jobServer) isJobActiveLocked(jobID string) bool {
	return s.findActiveSlotLocked(jobID) != nil
}

func (s *jobServer) inspectSlotsLocked() (activeCount, stagingCount, firstFree int) {
	firstFree = -1
	for i, lease := range s.slots {
		if lease == nil {
			if firstFree < 0 {
				firstFree = i
			}
			continue
		}
		activeCount++
		if lease.tenantEnv == microvm.TenantEnvStaging {
			stagingCount++
		}
	}
	return activeCount, stagingCount, firstFree
}

func (s *jobServer) canLeaseSlotLocked(effectiveEnv string) (int, int, error) {
	activeCount, stagingCount, freeIdx := s.inspectSlotsLocked()
	if freeIdx < 0 || activeCount >= runnerSlotCapacity {
		return 0, 0, errBusy
	}
	if effectiveEnv == microvm.TenantEnvStaging && stagingCount >= maxStagingActiveSlots {
		return 0, 0, errBusy
	}
	return freeIdx, activeCount, nil
}

func (s *jobServer) releaseSlotLocked(slotIdx int, jobID string) {
	if slotIdx < 0 || slotIdx >= runnerSlotCapacity {
		return
	}
	if cur := s.slots[slotIdx]; cur != nil && cur.jobID == jobID {
		s.slots[slotIdx] = nil
	}
}

func (s *jobServer) submit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !microvm.ValidJobID(id) {
		http.Error(w, "invalid job ID", http.StatusBadRequest)
		return
	}
	body := http.MaxBytesReader(w, r.Body, microvm.MaxRequestBytes)
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	var request microvm.Request
	if err := decoder.Decode(&request); err != nil {
		http.Error(w, "invalid sandbox request", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		http.Error(w, "expected a single sandbox request", http.StatusBadRequest)
		return
	}
	if err := request.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	result, err := s.start(id, request)
	if err != nil {
		writeStartError(w, err)
		return
	}
	writeStatus(w, result)
}

func (s *jobServer) start(id string, request microvm.Request) (microvm.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	payload, err := json.Marshal(request)
	if err != nil {
		return microvm.Result{}, err
	}
	if len(payload) > microvm.MaxRequestBytes-512 {
		return microvm.Result{}, errors.New("sandbox request is too large")
	}
	hash := sha256.Sum256(payload)
	dir := filepath.Join(jobsDir, id)
	record, err := readRecord(dir)
	if err == nil {
		return s.resolveExistingRecordLocked(id, hash, record)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return microvm.Result{}, err
	}

	effectiveEnv := microvm.EffectiveTenantEnv(request.TenantEnv)
	freeIdx, activeCount, err := s.canLeaseSlotLocked(effectiveEnv)
	if err != nil {
		return microvm.Result{}, err
	}
	if request.ResumeFrom != "" && s.isJobActiveLocked(request.ResumeFrom) {
		return microvm.Result{}, errBusy
	}

	bundle, secrets, err := s.validateStartResources(request, activeCount)
	if err != nil {
		return microvm.Result{}, err
	}

	if err := os.Mkdir(dir, 0700); err != nil { //nolint:gosec // dir is jobsDir + validated JobID (no path separators)
		return microvm.Result{}, err
	}
	record = jobRecord{
		Result: microvm.Result{
			ID: id, State: "running", Stage: "setup", ArtifactDir: dir, CreatedAt: time.Now().UTC(),
		},
		RequestHash: hash,
	}
	if err := writeRecord(dir, record); err != nil {
		_ = os.RemoveAll(dir) //nolint:gosec // dir is jobsDir + validated JobID
		return microvm.Result{}, err
	}

	slotSpec := runnerSlots[freeIdx]
	ctx, cancel := context.WithCancel(context.Background())
	s.slots[freeIdx] = &activeSlot{
		slot:      freeIdx,
		jobID:     id,
		tenantEnv: effectiveEnv,
		image:     request.Image,
		stop:      cancel,
	}
	go s.run(ctx, cancel, slotSpec, record, request, bundle, secrets)
	return record.Result, nil
}

func (s *jobServer) resolveExistingRecordLocked(id string, hash [32]byte, record jobRecord) (microvm.Result, error) {
	if record.RequestHash != hash {
		return microvm.Result{}, errConflict
	}
	if record.State == "running" && !s.isJobActiveLocked(id) {
		// A VM has already stopped, but its terminal status could not be saved.
		return microvm.Result{}, errors.New("sandbox stopped without a saved status")
	}
	return record.Result, nil
}

func (s *jobServer) validateStartResources(request microvm.Request, activeCount int) (string, map[string]string, error) {
	if err := s.checkSpaceForActiveCount(activeCount); err != nil {
		return "", nil, err
	}
	bundle, err := bundlePath(request.Bundle)
	if err != nil {
		return "", nil, err
	}
	if request.ResumeFrom != "" {
		saved, err := os.Stat(filepath.Join(jobsDir, request.ResumeFrom, "workspace.ext4"))
		if err != nil || !saved.Mode().IsRegular() || !microvm.ValidWorkspaceSize(saved.Size()) {
			return "", nil, errWorkspace
		}
	}
	if request.Image != "" {
		if _, err := rootfsSourcePath(request.Image); err != nil {
			return "", nil, err
		}
	}
	secrets, err := s.loadCredentials(request.Credentials)
	if err != nil {
		return "", nil, err
	}
	return bundle, secrets, nil
}

func (s *jobServer) checkSpaceForActiveCount(activeCount int) error {
	if s.checkSpaceFn != nil {
		return s.checkSpaceFn()
	}
	freeFn := statfsFreeBytes
	if s.freeBytesFn != nil {
		freeFn = s.freeBytesFn
	}
	free, err := freeFn(jobsDir)
	if err != nil {
		return err
	}
	needed := requiredFreeBytes(activeCount)
	if free < needed {
		return fmt.Errorf("%w: need at least %d GiB free for %d concurrent VM(s)", errDiskSpace, needed>>30, activeCount+1)
	}
	return nil
}

func bundlePath(name string) (string, error) {
	if name == "" {
		return "", nil
	}
	path := filepath.Join(inboxDir, name)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", errWorkspace
	}
	if info.Size() <= 0 || info.Size() > microvm.MaxBundleBytes {
		return "", errors.New("workspace bundle must be between 1 byte and 256 MiB")
	}
	return path, nil
}

func rootfsSourcePath(image string) (string, error) {
	if image == "" {
		return filepath.Join(stateDir, "rootfs.ext4"), nil
	}
	if !microvm.ValidImageName(image) {
		return "", errRootfsImage
	}
	path := filepath.Join(imagesPath(), image)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return "", errRootfsImage
	}
	return path, nil
}

func statfsFreeBytes(path string) (uint64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, err
	}
	if stat.Bsize <= 0 {
		return 0, errDiskSpace
	}
	return stat.Bavail * uint64(stat.Bsize), nil
}

func checkFreeSpace() error {
	free, err := statfsFreeBytes(jobsDir)
	if err != nil {
		return err
	}
	if free < minimumFreeBytes {
		return errDiskSpace
	}
	return nil
}

func (s *jobServer) run(ctx context.Context, cancel context.CancelFunc, slot tapSlotSpec, record jobRecord, request microvm.Request, bundle string, secrets map[string]string) {
	defer func() {
		cancel()
		s.mu.Lock()
		s.releaseSlotLocked(slot.Index, record.ID)
		s.mu.Unlock()
	}()
	limit := microvm.RunLimit
	if request.Fixture {
		limit = microvm.TimeoutFixture
	}
	vmCtx, stop := context.WithTimeout(ctx, limit)
	defer stop()
	runVM := s.runVM
	if s.runVMFn != nil {
		runVM = s.runVMFn
	}
	if err := runVM(vmCtx, slot, &record.Result, request, bundle, secrets); err != nil {
		redact := secretValuesForRedaction(secrets)
		redactedErr := microvm.RedactString(err.Error(), redact)
		log.Printf("job %s (slot=%d): %s", record.ID, slot.Index, redactedErr)
		record.Error = errors.Join(textError(record.Error), errors.New(redactedErr)).Error()
	}
	switch vmCtx.Err() {
	case context.DeadlineExceeded:
		record.TimedOut = true
		record.Error = errors.Join(fmt.Errorf("microVM exceeded its %s time limit", limit), textError(record.Error)).Error()
	case context.Canceled:
		record.State = "cancelled"
		record.Error = errors.Join(errors.New("sandbox was cancelled"), textError(record.Error)).Error()
	}
	if record.State == "running" {
		record.State = "completed"
		if record.Error != "" || record.ExitStatus == nil || *record.ExitStatus != 0 {
			record.State = "failed"
		}
	}
	record.Result = describeArtifacts(record.Result)
	finished := time.Now().UTC()
	record.FinishedAt = &finished

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := writeRecord(record.ArtifactDir, record); err != nil {
		log.Printf("job %s: save terminal status: %v", record.ID, err)
	}
	s.releaseSlotLocked(slot.Index, record.ID)
	log.Printf("job %s finished (slot=%d state=%s timed_out=%t stdout=%d stderr=%d)", record.ID, slot.Index, record.State, record.TimedOut, record.StdoutBytes, record.StderrBytes)
}

func textError(s string) error {
	if s == "" {
		return nil
	}
	return errors.New(s)
}

func (s *jobServer) lookup(id string) (microvm.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lookupLocked(id)
}

func (s *jobServer) lookupLocked(id string) (microvm.Result, error) {
	if !microvm.ValidJobID(id) {
		return microvm.Result{}, os.ErrNotExist
	}
	record, err := readRecord(filepath.Join(jobsDir, id))
	if err != nil {
		return microvm.Result{}, err
	}
	if record.State == "running" {
		record.Result = describeArtifacts(record.Result)
		if !s.isJobActiveLocked(id) {
			record.State = "interrupted"
			record.Error = "sandbox stopped before saving its terminal status"
		}
	}
	return record.Result, nil
}

type activeJobSummary struct {
	Slot      int    `json:"slot"`
	JobID     string `json:"job_id"`
	TenantEnv string `json:"tenant_env"`
	Image     string `json:"image"`
}

type runnerStatusResponse struct {
	Status             string             `json:"status"`
	Busy               bool               `json:"busy"`
	Capacity           int                `json:"capacity"`
	ActiveCount        int                `json:"active_count"`
	ProdActiveCount    int                `json:"prod_active_count"`
	StagingActiveCount int                `json:"staging_active_count"`
	ActiveJobID        string             `json:"active_job_id"`
	ActiveImage        string             `json:"active_image"`
	ActiveJobs         []activeJobSummary `json:"active_jobs,omitempty"`
}

func (s *jobServer) snapshotStatusLocked() runnerStatusResponse {
	resp := runnerStatusResponse{
		Status:   "ok",
		Capacity: runnerSlotCapacity,
	}
	for i, lease := range s.slots {
		if lease == nil {
			continue
		}
		resp.ActiveCount++
		if lease.tenantEnv == microvm.TenantEnvStaging {
			resp.StagingActiveCount++
		} else {
			resp.ProdActiveCount++
		}
		if resp.ActiveJobID == "" {
			resp.ActiveJobID = lease.jobID
			resp.ActiveImage = lease.image
		}
		resp.ActiveJobs = append(resp.ActiveJobs, activeJobSummary{
			Slot:      i,
			JobID:     lease.jobID,
			TenantEnv: lease.tenantEnv,
			Image:     lease.image,
		})
	}
	resp.Busy = resp.ActiveCount >= runnerSlotCapacity
	return resp
}

func (s *jobServer) runnerStatus(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	resp := s.snapshotStatusLocked()
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Printf("write runner status: %v", err)
	}
}

func (s *jobServer) status(w http.ResponseWriter, r *http.Request) {
	result, err := s.lookup(r.PathValue("id"))
	if handleLookupError(w, err) {
		return
	}
	writeStatus(w, result)
}

func (s *jobServer) cancel(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := r.PathValue("id")
	result, err := s.lookupLocked(id)
	if handleLookupError(w, err) {
		return
	}
	if lease := s.findActiveSlotLocked(id); lease != nil && lease.stop != nil {
		lease.stop()
	}
	writeStatus(w, result)
}

func (s *jobServer) artifact(w http.ResponseWriter, r *http.Request) {
	id, name := r.PathValue("id"), r.PathValue("name")
	if !microvm.ValidJobID(id) {
		http.NotFound(w, r)
		return
	}
	switch name {
	case "stdout.log", "stderr.log", "workspace.tar.gz":
	case "workspace.ext4":
		result, err := s.lookup(id)
		if handleLookupError(w, err) {
			return
		}
		if result.State == "running" {
			http.Error(w, "workspace disk is still in use", http.StatusConflict)
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(jobsDir, id, name)) //nolint:gosec // id is ValidJobID-checked and name is switch-whitelisted above
	if handleLookupError(w, err) {
		return
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if handleLookupError(w, err) {
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(5 * time.Minute))
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	http.ServeContent(w, r, name, info.ModTime(), f)
}

func (s *jobServer) runSource(w http.ResponseWriter, r *http.Request) {
	source, err := io.ReadAll(http.MaxBytesReader(w, r.Body, microvm.MaxRequestBytes-512))
	if err != nil || len(source) == 0 {
		http.Error(w, "expected a Go source file no larger than the request limit", http.StatusBadRequest)
		return
	}
	id := uuid.NewString()
	result, err := s.start(id, microvm.Request{Source: string(source)})
	if err != nil {
		writeStartError(w, err)
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(microvm.RunLimit + time.Minute))
	w.Header().Set("X-Hatchery-Job", id)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for result.State == "running" {
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
		}
		result, err = s.lookup(id)
		if handleLookupError(w, err) {
			return
		}
	}
	writeStatus(w, result)
}

func (s *jobServer) recover() error {
	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !microvm.ValidJobID(entry.Name()) {
			continue
		}
		dir := filepath.Join(jobsDir, entry.Name())
		record, err := readRecord(dir)
		if errors.Is(err, os.ErrNotExist) {
			// Submission was interrupted before its record committed.
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if record.State == "running" {
			record.State = "interrupted"
			record.Error = "sandbox runner stopped; saved files are available for recovery"
			finished := time.Now().UTC()
			record.FinishedAt = &finished
			record.Result = describeArtifacts(record.Result)
			if err := writeRecord(dir, record); err != nil {
				return err
			}
		}
	}
	return nil
}

func warnWorkspaceTemplateSize(dir string, warnf func(format string, args ...any)) {
	if warnf == nil {
		warnf = log.Printf
	}
	template := filepath.Join(dir, "workspace.ext4")
	info, err := os.Stat(template)
	if err != nil {
		return
	}
	if !info.Mode().IsRegular() || info.Size() != microvm.WorkspaceBytes {
		warnf("warning: workspace template %s has size %d bytes (expected %d bytes / 8 GiB); regenerate and atomically replace workspace.ext4 while idle (see deploy/firecracker.md)", template, info.Size(), microvm.WorkspaceBytes)
	}
}

func readRecord(dir string) (jobRecord, error) {
	var record jobRecord
	payload, err := os.ReadFile(filepath.Join(dir, "job.json")) //nolint:gosec // dir is jobsDir + validated JobID
	if err != nil {
		return record, err
	}
	return record, json.Unmarshal(payload, &record)
}

func writeRecord(dir string, record jobRecord) error {
	file, err := os.CreateTemp(dir, ".job-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }() //nolint:gosec // temp file created in jobsDir + validated JobID
	writeErr := json.NewEncoder(file).Encode(record)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(dir, "job.json")); err != nil { //nolint:gosec // dir is jobsDir + validated JobID
		return err
	}
	d, err := os.Open(dir) //nolint:gosec // dir is jobsDir + validated JobID
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

func describeArtifacts(result microvm.Result) microvm.Result {
	result.Stdout, result.StdoutBytes = tail(filepath.Join(result.ArtifactDir, "stdout.log"))
	result.Stderr, result.StderrBytes = tail(filepath.Join(result.ArtifactDir, "stderr.log"))
	if f, err := os.Stat(filepath.Join(result.ArtifactDir, "workspace.ext4")); err == nil && f.Mode().IsRegular() && microvm.ValidWorkspaceSize(f.Size()) {
		result.Workspace = "workspace.ext4"
	}
	if _, err := os.Stat(filepath.Join(result.ArtifactDir, "workspace.tar.gz")); err == nil {
		result.Archive = "workspace.tar.gz"
	}
	return result
}

func tail(path string) (string, int64) {
	f, err := os.Open(path) //nolint:gosec // path is ArtifactDir + fixed log filename
	if err != nil {
		return "", 0
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", 0
	}
	size := info.Size()
	n := min(size, microvm.PreviewBytes)
	data, _ := io.ReadAll(io.NewSectionReader(f, size-n, n))
	return string(data), size
}

func handleLookupError(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) {
		http.Error(w, "sandbox job or artifact not found", http.StatusNotFound)
	} else {
		log.Printf("sandbox lookup: %v", err)
		http.Error(w, "could not read sandbox job", http.StatusInternalServerError)
	}
	return true
}

func writeStartError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errBusy), errors.Is(err, errConflict):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, errDiskSpace):
		http.Error(w, err.Error(), http.StatusInsufficientStorage)
	case errors.Is(err, errWorkspace), errors.Is(err, errRootfsImage):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, errCredential):
		http.Error(w, err.Error(), http.StatusPreconditionFailed)
	default:
		log.Printf("start sandbox job: %v", err)
		http.Error(w, "could not start sandbox job", http.StatusInternalServerError)
	}
}

func writeStatus(w http.ResponseWriter, result microvm.Result) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(result); err != nil {
		log.Printf("write sandbox status: %v", err)
	}
}
