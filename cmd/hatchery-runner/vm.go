//go:build linux

package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"hatchery/internal/microvm"
)

//go:embed vm.json
var vmConfig []byte

const (
	runnerSlotCapacity    = 3
	maxStagingActiveSlots = 1
)

type tapSlotSpec struct {
	Index    int
	HostDev  string
	GuestMAC string
	GuestNet microvm.GuestNetConfig
}

var runnerSlots = [runnerSlotCapacity]tapSlotSpec{
	{
		Index:    0,
		HostDev:  "hatchery-tap0",
		GuestMAC: "02:fc:00:00:00:01",
		GuestNet: microvm.GuestNetConfig{CIDR: "10.200.0.2/30", Gateway: "10.200.0.1"},
	},
	{
		Index:    1,
		HostDev:  "hatchery-tap1",
		GuestMAC: "02:fc:00:00:00:02",
		GuestNet: microvm.GuestNetConfig{CIDR: "10.200.0.6/30", Gateway: "10.200.0.5"},
	},
	{
		Index:    2,
		HostDev:  "hatchery-tap2",
		GuestMAC: "02:fc:00:00:00:03",
		GuestNet: microvm.GuestNetConfig{CIDR: "10.200.0.10/30", Gateway: "10.200.0.9"},
	},
}

type firecrackerVMConfig struct {
	BootSource        firecrackerBootSource   `json:"boot-source"`
	Drives            []firecrackerDrive      `json:"drives"`
	NetworkInterfaces []firecrackerNetIface   `json:"network-interfaces"`
	MachineConfig     firecrackerMachineSetup `json:"machine-config"`
}

type firecrackerBootSource struct {
	KernelImagePath string `json:"kernel_image_path"`
	BootArgs        string `json:"boot_args"`
}

type firecrackerDrive struct {
	DriveID      string `json:"drive_id"`
	PathOnHost   string `json:"path_on_host"`
	IsRootDevice bool   `json:"is_root_device"`
	IsReadOnly   bool   `json:"is_read_only"`
	CacheType    string `json:"cache_type,omitempty"`
}

type firecrackerNetIface struct {
	IfaceID     string `json:"iface_id"`
	GuestMAC    string `json:"guest_mac"`
	HostDevName string `json:"host_dev_name"`
}

type firecrackerMachineSetup struct {
	VCPUCount  int  `json:"vcpu_count"`
	MemSizeMiB int  `json:"mem_size_mib"`
	SMT        bool `json:"smt"`
}

func renderSlotVMConfig(slot tapSlotSpec) ([]byte, error) {
	if slot.HostDev == "" || slot.GuestMAC == "" {
		return nil, errors.New("slot TAP device and guest MAC are required")
	}
	if err := slot.GuestNet.Validate(); err != nil {
		return nil, fmt.Errorf("validate slot %d guest_net: %w", slot.Index, err)
	}
	var cfg firecrackerVMConfig
	if err := json.Unmarshal(vmConfig, &cfg); err != nil {
		return nil, fmt.Errorf("decode embedded vm.json: %w", err)
	}
	if len(cfg.NetworkInterfaces) != 1 {
		return nil, fmt.Errorf("embedded vm.json has %d network interfaces, expected 1", len(cfg.NetworkInterfaces))
	}
	cfg.NetworkInterfaces[0].HostDevName = slot.HostDev
	cfg.NetworkInterfaces[0].GuestMAC = slot.GuestMAC
	rendered, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode slot vm.json: %w", err)
	}
	return append(rendered, '\n'), nil
}

func (s *jobServer) runVM(ctx context.Context, slot tapSlotSpec, result *microvm.Result, request microvm.Request, bundle string, secrets map[string]string) (err error) {
	runDir, err := os.MkdirTemp(jailDir, "run-")
	if err != nil {
		return err
	}
	id := filepath.Base(runDir)
	defer func() {
		if cleanupErr := os.RemoveAll(runDir); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove microVM %s: %w", id, cleanupErr))
			return
		}
		log.Printf("removed microVM %s for job %s (slot=%d)", id, result.ID, slot.Index)
	}()

	root := filepath.Join(runDir, "root")
	disk, err := s.prepareJail(ctx, slot, result.ArtifactDir, root, request, bundle, secrets)
	if err != nil {
		return fmt.Errorf("prepare microVM: %w", err)
	}
	defer func() { _ = disk.Close() }()
	redact := secretValuesForRedaction(secrets)
	logs, err := openLogs(result.ArtifactDir, disk, redact)
	if err != nil {
		return err
	}
	defer logs.close()

	vmCtx, kill := context.WithCancel(ctx)
	defer kill()
	// In foreground mode the jailer execs Firecracker in the same process.
	cmd := exec.CommandContext(vmCtx, libexec+"/jailer", //nolint:gosec // runner launches Firecracker jailer with controlled binary and validated run ID
		"--id", id, "--exec-file", libexec+"/firecracker",
		"--uid", strconv.Itoa(s.vmmUID), "--gid", strconv.Itoa(s.vmmGID), "--chroot-base-dir", jailBase,
		"--", "--no-api", "--config-file", "vm.json")
	cmd.Env = []string{}
	var diagnostics diagnosticOutput
	cmd.Stdout, cmd.Stderr = &diagnostics, &diagnostics
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start jailed Firecracker: %w", err)
	}
	exited := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(exited)
	}()
	defer func() {
		kill()
		<-exited
		_, logErr := logs.collect()
		result.OutputTruncated = logs.progress.Truncated
		err = errors.Join(err, logErr)
	}()
	log.Printf("started microVM %s for job %s (slot=%d tap=%s pid=%d)", id, result.ID, slot.Index, slot.HostDev, cmd.Process.Pid)

	return waitForVM(ctx, disk, result, logs, exited, &waitErr, &diagnostics)
}

func waitForVM(
	ctx context.Context,
	disk *os.File,
	result *microvm.Result,
	logs *capturedLogs,
	exited <-chan struct{},
	waitErr *error,
	diagnostics *diagnosticOutput,
) error {
	poll := time.NewTicker(500 * time.Millisecond)
	defer poll.Stop()
	lastHeartbeat := time.Now()
	for {
		select {
		case <-ctx.Done():
			return nil // The job record will describe the deadline or cancellation.
		case <-exited:
			finished, err := readGuestResult(disk, result, logs.redact)
			if !finished && err == nil && ctx.Err() == nil {
				err = fmt.Errorf("firecracker exited before the guest finished (%w): %s", *waitErr, diagnostics.String())
			}
			return err
		case <-poll.C:
			pulse, err := logs.collect()
			if err != nil {
				return err
			}
			if pulse {
				lastHeartbeat = time.Now()
			}
			if finished, err := readGuestResult(disk, result, logs.redact); finished || err != nil {
				return err
			}
			if time.Since(lastHeartbeat) > microvm.HeartbeatGrace {
				return fmt.Errorf("no guest heartbeat for %s", microvm.HeartbeatGrace)
			}
		}
	}
}

func linkJailAssets(root, image string) error {
	if err := os.Link(filepath.Join(stateDir, "vmlinux"), filepath.Join(root, "vmlinux")); err != nil {
		return err
	}
	rootfsSrc, err := rootfsSourcePath(image)
	if err != nil {
		return err
	}
	return os.Link(rootfsSrc, filepath.Join(root, "rootfs.ext4"))
}

func (s *jobServer) prepareJail(ctx context.Context, slot tapSlotSpec, artifacts, root string, request microvm.Request, bundle string, secrets map[string]string) (*os.File, error) {
	renderedVM, err := renderSlotVMConfig(slot)
	if err != nil {
		return nil, err
	}
	if err := os.Mkdir(root, 0700); err != nil {
		return nil, err
	}
	if err := linkJailAssets(root, request.Image); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(root, "vm.json"), renderedVM, 0644); err != nil { //nolint:gosec // readable by jailed vmmUID inside chroot
		return nil, err
	}
	sourcePath := filepath.Join(root, "source.img")
	guestNet := slot.GuestNet
	if err := writeInputDisk(sourcePath, request, bundle, secrets, &guestNet); err != nil {
		return nil, err
	}
	if err := os.Chown(sourcePath, s.vmmUID, s.vmmGID); err != nil {
		return nil, err
	}

	if err := s.copyWorkspaceIntoJail(ctx, artifacts, root, request.ResumeFrom); err != nil {
		return nil, err
	}

	resultDisk, err := createDisk(filepath.Join(root, "result.img"), microvm.ResultDiskSize)
	if err != nil {
		return nil, err
	}
	if err := resultDisk.Chown(s.vmmUID, s.vmmGID); err != nil {
		_ = resultDisk.Close()
		return nil, err
	}
	return resultDisk, nil
}

func (s *jobServer) copyWorkspaceIntoJail(ctx context.Context, artifacts, root, resumeFrom string) error {
	template := filepath.Join(stateDir, "workspace.ext4")
	if resumeFrom != "" {
		template = filepath.Join(jobsDir, resumeFrom, "workspace.ext4")
	}
	workspace := filepath.Join(artifacts, "workspace.ext4")
	tmp := workspace + ".partial"
	defer func() { _ = os.Remove(tmp) }()
	copyCmd := exec.CommandContext(ctx, "/usr/bin/cp", "--reflink=auto", "--sparse=always", "--", template, tmp) //nolint:gosec // fixed /usr/bin/cp with runner-controlled paths and -- separator
	if out, err := copyCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("copy workspace disk: %w: %s", err, out)
	}
	if err := os.Chmod(tmp, 0600); err != nil {
		return err
	}
	if err := os.Chown(tmp, s.vmmUID, s.vmmGID); err != nil {
		return err
	}
	if err := os.Rename(tmp, workspace); err != nil {
		return err
	}
	return os.Link(workspace, filepath.Join(root, "workspace.ext4"))
}

func writeInputDisk(path string, request microvm.Request, bundle string, secrets map[string]string, guestNet *microvm.GuestNetConfig) error {
	if guestNet != nil {
		if err := guestNet.Validate(); err != nil {
			return fmt.Errorf("validate guest_net: %w", err)
		}
	}
	input := microvm.GuestInput{Request: request, Secrets: secrets, GuestNet: guestNet}
	var source *os.File
	if bundle != "" {
		var err error
		source, err = os.Open(bundle) //nolint:gosec // bundle path validated by bundlePath under inboxDir
		if err != nil {
			return err
		}
		defer func() { _ = source.Close() }()
		info, err := source.Stat()
		if err != nil {
			return err
		}
		input.BundleBytes = info.Size()
		if input.BundleBytes <= 0 || input.BundleBytes > microvm.MaxBundleBytes || !info.Mode().IsRegular() {
			return errors.New("workspace bundle changed after it was submitted")
		}
	}
	size := int64(microvm.InputOffset) + (input.BundleBytes+511)/512*512
	disk, err := createDisk(path, size)
	if err != nil {
		return err
	}
	defer func() { _ = disk.Close() }()
	payload, err := json.Marshal(input)
	if err != nil {
		return err
	}
	if len(payload) > microvm.MaxRequestBytes {
		return errors.New("guest input metadata exceeds capacity")
	}
	if source != nil {
		if _, err := io.CopyN(io.NewOffsetWriter(disk, microvm.InputOffset), source, input.BundleBytes); err != nil {
			return err
		}
	}
	return microvm.WriteFrame(disk, payload)
}

func createDisk(path string, size int64) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600) //nolint:gosec // path is runner-controlled disk image under jail root
	if err != nil {
		return nil, err
	}
	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func readGuestResult(disk *os.File, result *microvm.Result, redact []string) (bool, error) {
	payload, err := microvm.ReadFrame(disk, microvm.MaxResultBytes)
	if errors.Is(err, microvm.ErrNoFrame) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var guest microvm.GuestResult
	if err := json.Unmarshal(payload, &guest); err != nil {
		return false, fmt.Errorf("decode guest result: %w", err)
	}
	result.Stage, result.ExitStatus = guest.Stage, guest.ExitStatus
	result.Error = microvm.RedactString(guest.Error, redact)
	result.ArchiveError = microvm.RedactString(guest.ArchiveError, redact)
	if guest.ArchiveBytes < 0 || guest.ArchiveBytes > microvm.MaxArchiveBytes {
		return true, errors.New("guest archive size exceeds capacity")
	}
	if guest.ArchiveBytes > 0 {
		err := saveArchive(result.ArtifactDir, io.NewSectionReader(disk, microvm.ArchiveOffset, guest.ArchiveBytes))
		if err != nil {
			return true, fmt.Errorf("save workspace archive: %w", err)
		}
	}
	return true, nil
}

func saveArchive(dir string, src io.Reader) error {
	tmp, err := os.CreateTemp(dir, ".archive-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, copyErr := io.Copy(tmp, src)
	if err := errors.Join(copyErr, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, "workspace.tar.gz"))
}

type capturedLogs struct {
	disk, stdout, stderr *os.File
	progress             microvm.Progress
	redact               []string
}

func openLogs(dir string, disk *os.File, redact []string) (*capturedLogs, error) {
	out, err := os.OpenFile(filepath.Join(dir, "stdout.log"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600) //nolint:gosec // dir is jobsDir + validated JobID
	if err != nil {
		return nil, err
	}
	in, err := os.OpenFile(filepath.Join(dir, "stderr.log"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600) //nolint:gosec // dir is jobsDir + validated JobID
	if err != nil {
		_ = out.Close()
		return nil, err
	}
	return &capturedLogs{disk: disk, stdout: out, stderr: in, redact: redact}, nil
}

func (l *capturedLogs) close() {
	_ = l.stdout.Close()
	_ = l.stderr.Close()
}

func (l *capturedLogs) collect() (bool, error) {
	p, err := microvm.ReadProgress(l.disk)
	if err != nil {
		return false, err
	}
	if p.Sequence <= l.progress.Sequence {
		return false, nil
	}
	if p.Stdout < l.progress.Stdout || p.Stderr < l.progress.Stderr {
		return false, errors.New("guest log counters moved backwards")
	}
	if err := l.copy(l.stdout, microvm.StdoutOffset, l.progress.Stdout, p.Stdout); err != nil {
		return false, err
	}
	l.progress.Stdout = p.Stdout
	if err := l.copy(l.stderr, microvm.StderrOffset, l.progress.Stderr, p.Stderr); err != nil {
		return false, err
	}
	l.progress = p
	return true, nil
}

func (l *capturedLogs) copy(dst *os.File, offset int64, start, end uint64) error {
	if start == end {
		return nil
	}
	if end > microvm.MaxLogBytes || start > end {
		return fmt.Errorf("guest log range [%d, %d) exceeds limit", start, end)
	}
	length := int64(end - start)
	off := int64(start) //nolint:gosec // start <= MaxLogBytes verified above
	if len(l.redact) == 0 {
		_, err := io.CopyN(io.NewOffsetWriter(dst, off), io.NewSectionReader(l.disk, offset+off, length), length)
		return errors.Join(err, dst.Sync())
	}
	chunk := make([]byte, length)
	if _, err := io.ReadFull(io.NewSectionReader(l.disk, offset+off, length), chunk); err != nil {
		return err
	}
	_, err := dst.Write(microvm.RedactBytes(chunk, l.redact))
	return errors.Join(err, dst.Sync())
}

type diagnosticOutput struct{ bytes.Buffer }

func (d *diagnosticOutput) Write(p []byte) (int, error) {
	d.Buffer.Write(p[:min(len(p), 2048-d.Len())])
	return len(p), nil
}
