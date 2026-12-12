//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hatchery/internal/microvm"
)

func TestWriteInputDisk(t *testing.T) {
	dir := t.TempDir()

	// Without bundle, with secrets and per-slot GuestNetConfig.
	diskPath := filepath.Join(dir, "source-nobundle.img")
	req := microvm.Request{
		Command:     "echo hi",
		Model:       "gemini-4-neon-medium",
		Credentials: []string{microvm.CredentialAgy},
		TenantEnv:   microvm.TenantEnvStaging,
	}
	secrets := map[string]string{"AGY_OAUTH_TOKEN": "super-secret-oauth"}
	slot1Net := runnerSlots[1].GuestNet
	if err := writeInputDisk(diskPath, req, "", secrets, &slot1Net); err != nil {
		t.Fatalf("writeInputDisk without bundle: %v", err)
	}
	info0, err := os.Stat(diskPath)
	if err != nil {
		t.Fatal(err)
	}
	if info0.Mode().Perm() != 0600 {
		t.Fatalf("source.img perm = %04o, want 0600", info0.Mode().Perm())
	}
	f, err := os.Open(diskPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	frame, err := microvm.ReadFrame(f, microvm.MaxRequestBytes)
	if err != nil {
		t.Fatalf("ReadFrame: %v", err)
	}
	var got microvm.GuestInput
	if err := json.Unmarshal(frame, &got); err != nil {
		t.Fatal(err)
	}
	if got.Command != "echo hi" || got.Model != "gemini-4-neon-medium" || got.TenantEnv != microvm.TenantEnvStaging ||
		got.BundleBytes != 0 || got.Secrets["AGY_OAUTH_TOKEN"] != "super-secret-oauth" ||
		got.GuestNet == nil || *got.GuestNet != slot1Net {
		t.Fatalf("got input = %+v (guest_net=%+v)", got, got.GuestNet)
	}

	// Invalid GuestNetConfig rejected before creating disk.
	badNet := microvm.GuestNetConfig{CIDR: "10.200.0.6/30", Gateway: "10.200.0.1"}
	if err := writeInputDisk(filepath.Join(dir, "source-badnet.img"), req, "", nil, &badNet); err == nil {
		t.Fatal("expected error for invalid GuestNetConfig")
	}

	// With bundle.
	bundleFile := filepath.Join(dir, "bundle.tar.gz")
	bundleData := []byte("fake-tar-gz-payload")
	if err := os.WriteFile(bundleFile, bundleData, 0600); err != nil {
		t.Fatal(err)
	}
	diskWithBundle := filepath.Join(dir, "source-bundle.img")
	if err := writeInputDisk(diskWithBundle, microvm.Request{Command: "ls", Bundle: "bundle.tar.gz"}, bundleFile, nil, nil); err != nil {
		t.Fatalf("writeInputDisk with bundle: %v", err)
	}
	fb, err := os.Open(diskWithBundle)
	if err != nil {
		t.Fatal(err)
	}
	defer fb.Close()
	info, err := fb.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size()%512 != 0 {
		t.Fatalf("disk size %d is not 512-byte sector aligned", info.Size())
	}
	buf := make([]byte, len(bundleData))
	if _, err := fb.ReadAt(buf, microvm.InputOffset); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, bundleData) {
		t.Fatalf("bundle bytes = %q, want %q", buf, bundleData)
	}

	// Missing bundle returns error.
	if err := writeInputDisk(filepath.Join(dir, "source-missing.img"), microvm.Request{Command: "ls"}, filepath.Join(dir, "nope.tar.gz"), nil, nil); err == nil {
		t.Fatal("expected error for missing bundle file")
	}
}

func TestReadGuestResultAndArchive(t *testing.T) {
	dir := t.TempDir()
	disk, err := createDisk(filepath.Join(dir, "result.img"), microvm.ArchiveOffset+4096)
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()

	// Empty disk -> ErrNoFrame -> (false, nil).
	var res microvm.Result
	res.ArtifactDir = dir
	finished, err := readGuestResult(disk, &res, nil)
	if finished || err != nil {
		t.Fatalf("empty disk: finished=%v err=%v, want (false, nil)", finished, err)
	}

	// Write archive bytes + guest result frame.
	archiveData := []byte("mock-gzip-archive")
	if _, err := disk.WriteAt(archiveData, microvm.ArchiveOffset); err != nil {
		t.Fatal(err)
	}
	exitCode := 0
	payload, _ := json.Marshal(microvm.GuestResult{
		Stage:        "run",
		ExitStatus:   &exitCode,
		Error:        "failed with my-secret-token",
		ArchiveBytes: int64(len(archiveData)),
	})
	if err := microvm.WriteFrame(disk, payload); err != nil {
		t.Fatal(err)
	}

	finished, err = readGuestResult(disk, &res, []string{"my-secret-token"})
	if !finished || err != nil {
		t.Fatalf("valid result: finished=%v err=%v", finished, err)
	}
	if res.Stage != "run" || res.ExitStatus == nil || *res.ExitStatus != 0 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if strings.Contains(res.Error, "my-secret-token") || !strings.Contains(res.Error, microvm.RedactedPlaceholder) {
		t.Fatalf("expected secret to be redacted from res.Error, got %q", res.Error)
	}
	saved, err := os.ReadFile(filepath.Join(dir, "workspace.tar.gz"))
	if err != nil || !bytes.Equal(saved, archiveData) {
		t.Fatalf("saved archive = (%q, %v), want %q", saved, err, archiveData)
	}

	// Oversized archive rejected.
	badPayload, _ := json.Marshal(microvm.GuestResult{
		Stage:        "run",
		ArchiveBytes: microvm.MaxArchiveBytes + 1,
	})
	if err := microvm.WriteFrame(disk, badPayload); err != nil {
		t.Fatal(err)
	}
	if finished, err := readGuestResult(disk, &res, nil); !finished || err == nil {
		t.Fatalf("oversized archive: finished=%v err=%v, want (true, error)", finished, err)
	}
}

func TestCapturedLogsCollect(t *testing.T) {
	dir := t.TempDir()
	disk, err := createDisk(filepath.Join(dir, "result.img"), microvm.StderrOffset+4096)
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()

	logs, err := openLogs(dir, disk, []string{"top-secret-val"})
	if err != nil {
		t.Fatal(err)
	}
	defer logs.close()

	// No progress yet -> (false, nil).
	if pulse, err := logs.collect(); pulse || err != nil {
		t.Fatalf("initial collect: pulse=%v err=%v", pulse, err)
	}

	// Write stdout + stderr (including a secret) and advance progress.
	outMsg := []byte("out1 top-secret-val")
	errMsg := []byte("err1")
	_, _ = disk.WriteAt(outMsg, microvm.StdoutOffset)
	_, _ = disk.WriteAt(errMsg, microvm.StderrOffset)
	if err := microvm.WriteProgress(disk, microvm.Progress{Sequence: 1, Stdout: uint64(len(outMsg)), Stderr: uint64(len(errMsg)), Truncated: true}); err != nil {
		t.Fatal(err)
	}
	pulse, err := logs.collect()
	if !pulse || err != nil {
		t.Fatalf("collect 1: pulse=%v err=%v", pulse, err)
	}
	if !logs.progress.Truncated {
		t.Fatal("expected Truncated=true")
	}

	// Same sequence -> no-op.
	if pulse, err := logs.collect(); pulse || err != nil {
		t.Fatalf("collect same seq: pulse=%v err=%v", pulse, err)
	}

	// Counters moving backwards -> error.
	if err := microvm.WriteProgress(disk, microvm.Progress{Sequence: 2, Stdout: 2, Stderr: 4}); err != nil {
		t.Fatal(err)
	}
	if _, err := logs.collect(); err == nil || !strings.Contains(err.Error(), "moved backwards") {
		t.Fatalf("backwards counters err = %v", err)
	}

	// Verify captured files have the secret redacted.
	gotOut, _ := os.ReadFile(filepath.Join(dir, "stdout.log"))
	gotErr, _ := os.ReadFile(filepath.Join(dir, "stderr.log"))
	if string(gotOut) != "out1 [REDACTED]" || string(gotErr) != "err1" {
		t.Fatalf("captured logs = (%q, %q), want (out1 [REDACTED], err1)", gotOut, gotErr)
	}

	// Out-of-bounds copy range rejected.
	if err := logs.copy(logs.stdout, microvm.StdoutOffset, 0, microvm.MaxLogBytes+1); err == nil {
		t.Fatal("expected error when copy range exceeds MaxLogBytes")
	}

	// Fast-path copy without redaction.
	plainDir := t.TempDir()
	plainLogs, err := openLogs(plainDir, disk, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer plainLogs.close()
	if err := plainLogs.copy(plainLogs.stdout, microvm.StdoutOffset, 0, uint64(len(outMsg))); err != nil {
		t.Fatalf("plain copy: %v", err)
	}
	plainOut, _ := os.ReadFile(filepath.Join(plainDir, "stdout.log"))
	if string(plainOut) != string(outMsg) {
		t.Fatalf("plainOut = %q, want %q", plainOut, outMsg)
	}
}

func TestWaitForVMAndDiagnosticOutput(t *testing.T) {
	dir := t.TempDir()
	disk, err := createDisk(filepath.Join(dir, "result.img"), microvm.StderrOffset+4096)
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	logs, err := openLogs(dir, disk, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.close()

	// Exited before guest finished -> returns error containing diagnostics.
	exited := make(chan struct{})
	close(exited)
	waitErr := errors.New("exit status 1")
	var diag diagnosticOutput
	_, _ = diag.Write([]byte("kvm failure"))
	var res microvm.Result
	err = waitForVM(context.Background(), disk, &res, logs, exited, &waitErr, &diag)
	if err == nil || !strings.Contains(err.Error(), "kvm failure") {
		t.Fatalf("premature exit err = %v, want diagnostics", err)
	}

	// Cancelled context returns nil (caller records cancellation).
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	neverExited := make(chan struct{})
	if err := waitForVM(ctx, disk, &res, logs, neverExited, &waitErr, &diag); err != nil {
		t.Fatalf("cancelled waitForVM err = %v, want nil", err)
	}

	// diagnosticOutput caps at 2048 bytes while returning full length.
	var capped diagnosticOutput
	big := bytes.Repeat([]byte("x"), 3000)
	n, err := capped.Write(big)
	if err != nil || n != 3000 || capped.Len() != 2048 {
		t.Fatalf("diagnosticOutput: n=%d err=%v len=%d", n, err, capped.Len())
	}
}

func TestVMConfigNetworkInterface(t *testing.T) {
	var cfg firecrackerVMConfig
	if err := json.Unmarshal(vmConfig, &cfg); err != nil {
		t.Fatalf("unmarshal vm.json: %v", err)
	}
	if len(cfg.NetworkInterfaces) != 1 {
		t.Fatalf("network-interfaces count = %d, want 1", len(cfg.NetworkInterfaces))
	}
	nic := cfg.NetworkInterfaces[0]
	if nic.IfaceID != "eth0" || nic.GuestMAC != "02:fc:00:00:00:01" || nic.HostDevName != "hatchery-tap0" {
		t.Fatalf("unexpected network interface: %+v", nic)
	}

	wantTAPs := []string{"hatchery-tap0", "hatchery-tap1", "hatchery-tap2"}
	wantMACs := []string{"02:fc:00:00:00:01", "02:fc:00:00:00:02", "02:fc:00:00:00:03"}
	wantCIDRs := []string{"10.200.0.2/30", "10.200.0.6/30", "10.200.0.10/30"}
	wantGateways := []string{"10.200.0.1", "10.200.0.5", "10.200.0.9"}

	for idx, slot := range runnerSlots {
		if slot.Index != idx || slot.HostDev != wantTAPs[idx] || slot.GuestMAC != wantMACs[idx] ||
			slot.GuestNet.CIDR != wantCIDRs[idx] || slot.GuestNet.Gateway != wantGateways[idx] {
			t.Fatalf("runnerSlots[%d] = %+v", idx, slot)
		}
		rendered, err := renderSlotVMConfig(slot)
		if err != nil {
			t.Fatalf("renderSlotVMConfig(slot %d): %v", idx, err)
		}
		var parsed firecrackerVMConfig
		if err := json.Unmarshal(rendered, &parsed); err != nil {
			t.Fatalf("unmarshal rendered slot %d vm.json: %v", idx, err)
		}
		if len(parsed.NetworkInterfaces) != 1 ||
			parsed.NetworkInterfaces[0].IfaceID != "eth0" ||
			parsed.NetworkInterfaces[0].HostDevName != wantTAPs[idx] ||
			parsed.NetworkInterfaces[0].GuestMAC != wantMACs[idx] {
			t.Fatalf("rendered slot %d nic = %+v", idx, parsed.NetworkInterfaces)
		}
		if parsed.MachineConfig.VCPUCount != 2 || parsed.MachineConfig.MemSizeMiB != 4096 {
			t.Fatalf("rendered slot %d machine-config = %+v", idx, parsed.MachineConfig)
		}
	}

	if _, err := renderSlotVMConfig(tapSlotSpec{}); err == nil {
		t.Fatal("expected empty tapSlotSpec to fail renderSlotVMConfig")
	}
	if _, err := renderSlotVMConfig(tapSlotSpec{
		HostDev:  "hatchery-tap1",
		GuestMAC: "02:fc:00:00:00:02",
		GuestNet: microvm.GuestNetConfig{CIDR: "10.200.0.6/30", Gateway: "10.200.0.1"},
	}); err == nil {
		t.Fatal("expected mismatched slot GuestNet to fail renderSlotVMConfig")
	}
}

func TestPrepareJailRootfsLinking(t *testing.T) {
	origState := stateDir
	base := t.TempDir()
	stateDir = base
	t.Cleanup(func() { stateDir = origState })

	vmlinuxSrc := filepath.Join(base, "vmlinux")
	defaultRootfsSrc := filepath.Join(base, "rootfs.ext4")
	workspaceTemplate := filepath.Join(base, "workspace.ext4")
	customImagesDir := filepath.Join(base, "images")
	customRootfsSrc := filepath.Join(customImagesDir, "custom-go.ext4")

	if err := os.MkdirAll(customImagesDir, 0700); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		vmlinuxSrc:        "kernel-bytes",
		defaultRootfsSrc:  "default-rootfs-bytes",
		workspaceTemplate: "workspace-bytes",
		customRootfsSrc:   "custom-rootfs-bytes",
	} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(defaultRootfsSrc, filepath.Join(customImagesDir, "symlink.ext4")); err != nil {
		t.Fatal(err)
	}

	vmlinuxInfo, err := os.Stat(vmlinuxSrc)
	if err != nil {
		t.Fatal(err)
	}
	defaultRootfsInfo, err := os.Stat(defaultRootfsSrc)
	if err != nil {
		t.Fatal(err)
	}
	customRootfsInfo, err := os.Stat(customRootfsSrc)
	if err != nil {
		t.Fatal(err)
	}

	srv := &jobServer{vmmUID: os.Getuid(), vmmGID: os.Getgid()}

	t.Run("default rootfs hard-linked when Image is empty", func(t *testing.T) {
		artifacts := t.TempDir()
		root := filepath.Join(t.TempDir(), "root")
		disk, err := srv.prepareJail(context.Background(), runnerSlots[0], artifacts, root, microvm.Request{Command: "echo hi"}, "", nil)
		if err != nil {
			t.Fatalf("prepareJail default: %v", err)
		}
		defer disk.Close()

		gotKernel, err := os.Stat(filepath.Join(root, "vmlinux"))
		if err != nil || !os.SameFile(vmlinuxInfo, gotKernel) {
			t.Fatalf("vmlinux not hard-linked to stateDir/vmlinux (err=%v)", err)
		}
		gotRootfs, err := os.Stat(filepath.Join(root, "rootfs.ext4"))
		if err != nil || !os.SameFile(defaultRootfsInfo, gotRootfs) {
			t.Fatalf("rootfs.ext4 not hard-linked to stateDir/rootfs.ext4 (err=%v)", err)
		}
	})

	t.Run("custom rootfs and slot 2 networking written into jail", func(t *testing.T) {
		artifacts := t.TempDir()
		root := filepath.Join(t.TempDir(), "root")
		disk, err := srv.prepareJail(context.Background(), runnerSlots[2], artifacts, root, microvm.Request{Command: "echo hi", Image: "custom-go.ext4", TenantEnv: microvm.TenantEnvProd}, "", nil)
		if err != nil {
			t.Fatalf("prepareJail custom: %v", err)
		}
		defer disk.Close()

		gotKernel, err := os.Stat(filepath.Join(root, "vmlinux"))
		if err != nil || !os.SameFile(vmlinuxInfo, gotKernel) {
			t.Fatalf("vmlinux not hard-linked to stateDir/vmlinux (err=%v)", err)
		}
		gotRootfs, err := os.Stat(filepath.Join(root, "rootfs.ext4"))
		if err != nil || !os.SameFile(customRootfsInfo, gotRootfs) {
			t.Fatalf("rootfs.ext4 not hard-linked to stateDir/images/custom-go.ext4 (err=%v)", err)
		}
		if os.SameFile(defaultRootfsInfo, gotRootfs) {
			t.Fatal("rootfs.ext4 unexpectedly linked to default rootfs.ext4")
		}

		vmBytes, err := os.ReadFile(filepath.Join(root, "vm.json"))
		if err != nil {
			t.Fatal(err)
		}
		var parsedVM firecrackerVMConfig
		if err := json.Unmarshal(vmBytes, &parsedVM); err != nil {
			t.Fatal(err)
		}
		if parsedVM.NetworkInterfaces[0].HostDevName != "hatchery-tap2" ||
			parsedVM.NetworkInterfaces[0].GuestMAC != "02:fc:00:00:00:03" {
			t.Fatalf("jail vm.json nic = %+v, want hatchery-tap2 / 02:fc:00:00:00:03", parsedVM.NetworkInterfaces[0])
		}

		srcFile, err := os.Open(filepath.Join(root, "source.img"))
		if err != nil {
			t.Fatal(err)
		}
		defer srcFile.Close()
		rawFrame, err := microvm.ReadFrame(srcFile, microvm.MaxRequestBytes)
		if err != nil {
			t.Fatal(err)
		}
		var gotInput microvm.GuestInput
		if err := json.Unmarshal(rawFrame, &gotInput); err != nil {
			t.Fatal(err)
		}
		if gotInput.GuestNet == nil || *gotInput.GuestNet != runnerSlots[2].GuestNet {
			t.Fatalf("jail source.img guest_net = %+v, want %+v", gotInput.GuestNet, runnerSlots[2].GuestNet)
		}
	})

	t.Run("missing custom image returns errRootfsImage", func(t *testing.T) {
		artifacts := t.TempDir()
		root := filepath.Join(t.TempDir(), "root")
		if _, err := srv.prepareJail(context.Background(), runnerSlots[0], artifacts, root, microvm.Request{Command: "echo hi", Image: "missing.ext4"}, "", nil); !errors.Is(err, errRootfsImage) {
			t.Fatalf("prepareJail missing image err = %v, want errRootfsImage", err)
		}
	})

	t.Run("symlink custom image returns errRootfsImage", func(t *testing.T) {
		artifacts := t.TempDir()
		root := filepath.Join(t.TempDir(), "root")
		if _, err := srv.prepareJail(context.Background(), runnerSlots[0], artifacts, root, microvm.Request{Command: "echo hi", Image: "symlink.ext4"}, "", nil); !errors.Is(err, errRootfsImage) {
			t.Fatalf("prepareJail symlink image err = %v, want errRootfsImage", err)
		}
	})
}
