package simpool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeSimctl struct {
	mu          sync.Mutex
	devices     []Device
	runtimes    []Runtime
	deviceTypes []DeviceType
	created     []string
	booted      []string
	shutdowns   []string
	nextID      int
}

func newFakeSimctl(devices ...Device) *fakeSimctl {
	return &fakeSimctl{
		devices: devices,
		runtimes: []Runtime{
			{Name: "iOS 18.2", Identifier: "com.apple.CoreSimulator.SimRuntime.iOS-18-2", Version: "18.2", IsAvailable: true},
			{Name: "iOS 27.2", Identifier: "com.apple.CoreSimulator.SimRuntime.iOS-27-2", Version: "27.2", IsAvailable: true},
			{Name: "watchOS 12.0", Identifier: "com.apple.CoreSimulator.SimRuntime.watchOS-12-0", Version: "12.0", IsAvailable: true},
		},
		deviceTypes: []DeviceType{
			{Name: "iPhone 17", Identifier: "com.apple.CoreSimulator.SimDeviceType.iPhone-17", ProductFamily: "iPhone"},
			{Name: "iPhone 16", Identifier: "com.apple.CoreSimulator.SimDeviceType.iPhone-16", ProductFamily: "iPhone"},
		},
	}
}

func (f *fakeSimctl) ListAvailableDevices(_ context.Context) ([]Device, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Device, len(f.devices))
	copy(out, f.devices)
	return out, nil
}

func (f *fakeSimctl) ListAvailableRuntimes(_ context.Context) ([]Runtime, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Runtime, len(f.runtimes))
	copy(out, f.runtimes)
	return out, nil
}

func (f *fakeSimctl) ListDeviceTypes(_ context.Context) ([]DeviceType, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]DeviceType, len(f.deviceTypes))
	copy(out, f.deviceTypes)
	return out, nil
}

func (f *fakeSimctl) CreateDevice(_ context.Context, name, deviceTypeID, runtimeID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	udid := fmt.Sprintf("FAKE-UDID-%04d", f.nextID)
	f.created = append(f.created, fmt.Sprintf("%s|%s|%s", name, deviceTypeID, runtimeID))
	f.devices = append(f.devices, Device{
		Name:        name,
		UDID:        udid,
		State:       "Shutdown",
		IsAvailable: true,
		RuntimeID:   runtimeID,
	})
	return udid, nil
}

func (f *fakeSimctl) BootDevice(_ context.Context, udid string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.booted = append(f.booted, udid)
	for i := range f.devices {
		if f.devices[i].UDID == udid {
			f.devices[i].State = "Booted"
		}
	}
	return nil
}

func (f *fakeSimctl) ShutdownDevice(_ context.Context, udid string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shutdowns = append(f.shutdowns, udid)
	for i := range f.devices {
		if f.devices[i].UDID == udid {
			f.devices[i].State = "Shutdown"
		}
	}
	return nil
}

func TestEnsurePoolAutoProvisionsMissingSlots(t *testing.T) {
	sim := newFakeSimctl(Device{
		Name:        "Hatchery-iPhone-0",
		UDID:        "EXISTING-0",
		State:       "Booted",
		IsAvailable: true,
		RuntimeID:   "com.apple.CoreSimulator.SimRuntime.iOS-27-2",
	})
	cfg := Config{
		PoolSize: 2,
		LockDir:  t.TempDir(),
	}

	slots, err := EnsurePool(context.Background(), cfg, sim)
	if err != nil {
		t.Fatalf("EnsurePool: %v", err)
	}
	if len(slots) != 2 {
		t.Fatalf("len(slots) = %d, want 2", len(slots))
	}
	if slots[0].UDID != "EXISTING-0" || slots[0].Name != "Hatchery-iPhone-0" {
		t.Fatalf("slot 0 = %+v, want EXISTING-0", slots[0])
	}
	if slots[1].UDID != "FAKE-UDID-0001" || slots[1].Name != "Hatchery-iPhone-1" {
		t.Fatalf("slot 1 = %+v, want FAKE-UDID-0001", slots[1])
	}
	if len(sim.created) != 1 || sim.created[0] != "Hatchery-iPhone-1|com.apple.CoreSimulator.SimDeviceType.iPhone-16|com.apple.CoreSimulator.SimRuntime.iOS-27-2" {
		t.Fatalf("created = %v, want single iPhone 16 on iOS 27.2", sim.created)
	}

	// Second call is idempotent and does not create any more devices.
	slots2, err := EnsurePool(context.Background(), cfg, sim)
	if err != nil {
		t.Fatalf("EnsurePool second call: %v", err)
	}
	if len(sim.created) != 1 || slots2[1].UDID != slots[1].UDID {
		t.Fatalf("second EnsurePool mutated pool: created=%v slots2=%+v", sim.created, slots2)
	}
}

func TestAcquireConcurrentFlockPoolAndWait(t *testing.T) {
	t.Setenv(EnvLeaseActive, "")
	t.Setenv(EnvSimUDID, "")

	sim := newFakeSimctl()
	cfg := Config{
		PoolSize:     2,
		LockDir:      t.TempDir(),
		PollInterval: 10 * time.Millisecond,
	}

	l0, err := Acquire(context.Background(), cfg, sim, "job-0")
	if err != nil {
		t.Fatalf("Acquire 0: %v", err)
	}
	defer func() { _ = l0.Release() }()
	if l0.Slot.Index != 0 {
		t.Fatalf("first lease got slot %d, want 0", l0.Slot.Index)
	}

	l1, err := Acquire(context.Background(), cfg, sim, "job-1")
	if err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}
	if l1.Slot.Index != 1 {
		t.Fatalf("second lease got slot %d, want 1", l1.Slot.Index)
	}
	if l0.Slot.UDID == l1.Slot.UDID {
		t.Fatalf("duplicate UDIDs leased: %s", l0.Slot.UDID)
	}

	// Status reports both slots locked.
	statuses, err := Status(context.Background(), cfg, sim)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(statuses) != 2 || !statuses[0].Locked || !statuses[1].Locked {
		t.Fatalf("expected both slots locked, got %+v", statuses)
	}

	// Third acquire blocks until timeout when both slots are held.
	shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, err := Acquire(shortCtx, cfg, sim, "job-2"); err == nil {
		t.Fatal("expected third Acquire to time out while both slots locked")
	}

	// Releasing slot 1 allows a waiting goroutine to immediately acquire slot 1.
	gotCh := make(chan *Lease, 1)
	errCh := make(chan error, 1)
	go func() {
		l2, acqErr := Acquire(context.Background(), cfg, sim, "job-2")
		if acqErr != nil {
			errCh <- acqErr
			return
		}
		gotCh <- l2
	}()

	time.Sleep(25 * time.Millisecond)
	if err := l1.Release(); err != nil {
		t.Fatalf("Release l1: %v", err)
	}

	select {
	case acqErr := <-errCh:
		t.Fatalf("waiting Acquire failed: %v", acqErr)
	case l2 := <-gotCh:
		defer func() { _ = l2.Release() }()
		if l2.Slot.Index != 1 || l2.Slot.UDID != l1.Slot.UDID {
			t.Fatalf("l2 = %+v, want slot 1 (%s)", l2.Slot, l1.Slot.UDID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for released slot 1")
	}
}

func TestAcquireReEntrantInheritedLease(t *testing.T) {
	t.Setenv(EnvLeaseActive, "1")
	t.Setenv(EnvSimUDID, "INHERITED-UDID-99")
	t.Setenv(EnvSimSlot, "1")
	t.Setenv(EnvSimName, "Hatchery-iPhone-1")
	t.Setenv(EnvSimLock, "/tmp/hatchery-ios-sim-pool/slot-1.lock")

	// Simctl isn't even needed for inherited leases.
	lease, err := Acquire(context.Background(), Config{LockDir: t.TempDir()}, nil, "nested")
	if err != nil {
		t.Fatalf("re-entrant Acquire: %v", err)
	}
	if !lease.Inherited || lease.Slot.Index != 1 || lease.Slot.UDID != "INHERITED-UDID-99" {
		t.Fatalf("unexpected inherited lease: %+v", lease)
	}
	if err := lease.Release(); err != nil {
		t.Fatalf("inherited Release: %v", err)
	}
}

func TestShutdownUnlockedPoolSimulatorsSkipsLockedSlots(t *testing.T) {
	t.Setenv(EnvLeaseActive, "")
	t.Setenv(EnvSimUDID, "")

	sim := newFakeSimctl(
		Device{Name: "Hatchery-iPhone-0", UDID: "POOL-0", State: "Booted", IsAvailable: true, RuntimeID: "com.apple.CoreSimulator.SimRuntime.iOS-27-2"},
		Device{Name: "Hatchery-iPhone-1", UDID: "POOL-1", State: "Booted", IsAvailable: true, RuntimeID: "com.apple.CoreSimulator.SimRuntime.iOS-27-2"},
		Device{Name: "iPhone 16", UDID: "USER-PERSONAL", State: "Booted", IsAvailable: true, RuntimeID: "com.apple.CoreSimulator.SimRuntime.iOS-27-2"},
	)
	cfg := Config{
		PoolSize: 2,
		LockDir:  t.TempDir(),
	}

	// Lock slot 0 so cleanup must NOT shut down POOL-0 or USER-PERSONAL, only unlocked POOL-1.
	l0, err := Acquire(context.Background(), cfg, sim, "active-ci")
	if err != nil {
		t.Fatalf("Acquire slot 0: %v", err)
	}
	defer func() { _ = l0.Release() }()

	if err := ShutdownUnlockedPoolSimulators(context.Background(), cfg, sim); err != nil {
		t.Fatalf("ShutdownUnlockedPoolSimulators: %v", err)
	}
	if !slices.Equal(sim.shutdowns, []string{"POOL-1"}) {
		t.Fatalf("shutdowns = %v, want [POOL-1] only", sim.shutdowns)
	}
}

func TestRunCLIInitStatusRunAndSh(t *testing.T) {
	lockDir := t.TempDir()
	t.Setenv(EnvPoolDir, lockDir)
	t.Setenv(EnvPoolSize, "2")
	t.Setenv(EnvSimUDIDs, "")
	t.Setenv(EnvLeaseActive, "")
	t.Setenv(EnvSimUDID, "")

	sim := newFakeSimctl()

	// 1. init
	var out, errBuf bytes.Buffer
	code := RunCLI(context.Background(), []string{"init"}, sim, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("init exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Hatchery-iPhone-0") || !strings.Contains(out.String(), "Hatchery-iPhone-1") {
		t.Fatalf("init output missing pool slots:\n%s", out.String())
	}

	// 2. status --json
	out.Reset()
	errBuf.Reset()
	code = RunCLI(context.Background(), []string{"status", "--json"}, sim, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("status --json exit=%d stderr=%s", code, errBuf.String())
	}
	var statuses []SlotStatus
	if err := json.Unmarshal(out.Bytes(), &statuses); err != nil {
		t.Fatalf("unmarshal status JSON: %v\n%s", err, out.String())
	}
	if len(statuses) != 2 || statuses[0].Locked || statuses[1].Locked {
		t.Fatalf("unexpected statuses: %+v", statuses)
	}

	// 3. run --boot -- /bin/sh -c '...'
	out.Reset()
	errBuf.Reset()
	code = RunCLI(
		context.Background(),
		[]string{"run", "--boot", "--", "/bin/sh", "-c", `printf '%s|%s|%s|%s' "$HATCHERY_IOS_SIM_SLOT" "$HATCHERY_IOS_SIM_UDID" "$SIMULATOR_DESTINATION" "$HATCHERY_IOS_SIM_LEASE_ACTIVE"`},
		sim,
		strings.NewReader(""),
		&out,
		&errBuf,
	)
	if code != 0 {
		t.Fatalf("run exit=%d stderr=%s", code, errBuf.String())
	}
	wantRun := "0|FAKE-UDID-0001|platform=iOS Simulator,id=FAKE-UDID-0001|1"
	if out.String() != wantRun {
		t.Fatalf("run stdout = %q, want %q", out.String(), wantRun)
	}
	if !slices.Equal(sim.booted, []string{"FAKE-UDID-0001"}) {
		t.Fatalf("booted = %v, want [FAKE-UDID-0001]", sim.booted)
	}

	// 4. sh with positional directory argument (verifies heredoc/stdin never hits exit 126).
	out.Reset()
	errBuf.Reset()
	dirArg := t.TempDir()
	code = RunCLI(
		context.Background(),
		[]string{"sh", "--", dirArg},
		sim,
		strings.NewReader(`printf '%s|%s' "$1" "$HATCHERY_IOS_SIM_UDID"`),
		&out,
		&errBuf,
	)
	if code != 0 {
		t.Fatalf("sh exit=%d stderr=%s", code, errBuf.String())
	}
	if out.String() != dirArg+"|FAKE-UDID-0001" {
		t.Fatalf("sh stdout = %q, want %q", out.String(), dirArg+"|FAKE-UDID-0001")
	}

	// 5. Propagates child non-zero exit code.
	out.Reset()
	errBuf.Reset()
	code = RunCLI(context.Background(), []string{"run", "--", "/bin/sh", "-c", "exit 42"}, sim, strings.NewReader(""), &out, &errBuf)
	if code != 42 {
		t.Fatalf("expected exit 42, got %d (stderr=%s)", code, errBuf.String())
	}
}

func TestResolveConfigFromEnvAndExplicitUDIDs(t *testing.T) {
	t.Setenv(EnvPoolSize, "2")
	t.Setenv(EnvSimUDIDs, "UDID-A, UDID-B")
	t.Setenv(EnvSimUDID+"_1", "UDID-OVERRIDE-B")
	t.Setenv(EnvPoolDir, filepath.Join(t.TempDir(), "custom"))

	cfg, err := ResolveConfigFromEnv()
	if err != nil {
		t.Fatalf("ResolveConfigFromEnv: %v", err)
	}
	if cfg.PoolSize != 2 || !slices.Equal(cfg.ExplicitUDID, []string{"UDID-A", "UDID-OVERRIDE-B"}) {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}

	sim := newFakeSimctl()
	slots, err := EnsurePool(context.Background(), cfg, sim)
	if err != nil {
		t.Fatalf("EnsurePool explicit: %v", err)
	}
	if len(slots) != 2 || slots[0].UDID != "UDID-A" || slots[1].UDID != "UDID-OVERRIDE-B" {
		t.Fatalf("unexpected explicit slots: %+v", slots)
	}
	if len(sim.created) != 0 {
		t.Fatalf("explicit UDIDs should not create simulators, got %v", sim.created)
	}
	if _, err := os.Stat(cfg.LockDir); err != nil {
		t.Fatalf("lock dir not created: %v", err)
	}
}

func TestSimctlParsersSelectionAndExecSimctl(t *testing.T) {
	// Test JSON parsers & selection logic.
	devs, err := parseDevicesJSON([]byte(`{
		"devices": {
			"com.apple.CoreSimulator.SimRuntime.iOS-27-2": [
				{"name": "Hatchery-iPhone-0", "udid": "U0", "state": "Booted", "isAvailable": true},
				{"name": "Unavailable", "udid": "UX", "state": "Shutdown", "isAvailable": false}
			]
		}
	}`))
	if err != nil || len(devs) != 1 || devs[0].UDID != "U0" || devs[0].RuntimeID != "com.apple.CoreSimulator.SimRuntime.iOS-27-2" {
		t.Fatalf("parseDevicesJSON = (%+v, %v)", devs, err)
	}

	rts, err := parseRuntimesJSON([]byte(`{
		"runtimes": [
			{"name": "iOS 18.9", "identifier": "com.apple.CoreSimulator.SimRuntime.iOS-18-9", "version": "18.9", "isAvailable": true},
			{"name": "iOS 18.10", "identifier": "com.apple.CoreSimulator.SimRuntime.iOS-18-10", "version": "18.10", "isAvailable": true},
			{"name": "tvOS 27.0", "identifier": "com.apple.CoreSimulator.SimRuntime.tvOS-27-0", "version": "27.0", "isAvailable": true}
		]
	}`))
	if err != nil || len(rts) != 3 {
		t.Fatalf("parseRuntimesJSON = (%+v, %v)", rts, err)
	}
	bestRT, err := selectLatestIOSRuntime(rts)
	if err != nil || bestRT.Version != "18.10" {
		t.Fatalf("selectLatestIOSRuntime = (%+v, %v), want 18.10", bestRT, err)
	}
	if _, err := selectLatestIOSRuntime([]Runtime{{Name: "watchOS 12", Identifier: "watch", Version: "12.0", IsAvailable: true}}); err == nil {
		t.Fatal("expected error when no iOS runtime available")
	}

	dts, err := parseDeviceTypesJSON([]byte(`{
		"devicetypes": [
			{"name": "iPad Air", "identifier": "com.apple.CoreSimulator.SimDeviceType.iPad-Air", "productFamily": "iPad"},
			{"name": "iPhone 17", "identifier": "com.apple.CoreSimulator.SimDeviceType.iPhone-17", "productFamily": "iPhone"}
		]
	}`))
	if err != nil || len(dts) != 2 {
		t.Fatalf("parseDeviceTypesJSON = (%+v, %v)", dts, err)
	}
	// Falls back to first iPhone when preferred name isn't present.
	dt, err := selectDeviceType(dts, "iPhone 16")
	if err != nil || dt.Name != "iPhone 17" {
		t.Fatalf("selectDeviceType fallback = (%+v, %v), want iPhone 17", dt, err)
	}
	if _, err := selectDeviceType([]DeviceType{{Name: "iPad", ProductFamily: "iPad"}}, "iPhone 16"); err == nil {
		t.Fatal("expected error when no iPhone device type available")
	}

	// Test ExecSimctl against a fake xcrun wrapper script.
	fakeBin := filepath.Join(t.TempDir(), "xcrun")
	script := `#!/bin/sh
case "$*" in
  "simctl list devices available -j")
    echo '{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-2":[{"name":"Hatchery-iPhone-0","udid":"U-FAKE-0","state":"Booted","isAvailable":true}]}}'
    ;;
  "simctl list runtimes available -j")
    echo '{"runtimes":[{"name":"iOS 27.2","identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-2","version":"27.2","isAvailable":true}]}'
    ;;
  "simctl list devicetypes -j")
    echo '{"devicetypes":[{"name":"iPhone 16","identifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-16","productFamily":"iPhone"}]}'
    ;;
  "simctl create "*)
    echo "U-CREATED-1"
    ;;
  "simctl boot U-ALREADY-BOOTED")
    echo "Unable to boot device in current state: Booted" >&2
    exit 149
    ;;
  "simctl bootstatus "*)
    exit 0
    ;;
  "simctl shutdown U-ALREADY-OFF")
    echo "Unable to shutdown device in current state: Shutdown" >&2
    exit 149
    ;;
  "simctl shutdown "*)
    exit 0
    ;;
  *)
    echo "unexpected args: $*" >&2
    exit 1
    ;;
esac
`
	if err := os.WriteFile(fakeBin, []byte(script), 0700); err != nil {
		t.Fatalf("write fake xcrun: %v", err)
	}
	ex := ExecSimctl{XcrunPath: fakeBin}
	ctx := context.Background()
	if got, err := ex.ListAvailableDevices(ctx); err != nil || len(got) != 1 {
		t.Fatalf("ExecSimctl.ListAvailableDevices = (%+v, %v)", got, err)
	}
	if got, err := ex.ListAvailableRuntimes(ctx); err != nil || len(got) != 1 {
		t.Fatalf("ExecSimctl.ListAvailableRuntimes = (%+v, %v)", got, err)
	}
	if got, err := ex.ListDeviceTypes(ctx); err != nil || len(got) != 1 {
		t.Fatalf("ExecSimctl.ListDeviceTypes = (%+v, %v)", got, err)
	}
	if udid, err := ex.CreateDevice(ctx, "Hatchery-iPhone-1", "dt", "rt"); err != nil || udid != "U-CREATED-1" {
		t.Fatalf("ExecSimctl.CreateDevice = (%q, %v)", udid, err)
	}
	if err := ex.BootDevice(ctx, "U-ALREADY-BOOTED"); err != nil {
		t.Fatalf("ExecSimctl.BootDevice already booted should succeed: %v", err)
	}
	if err := ex.ShutdownDevice(ctx, "U-ALREADY-OFF"); err != nil {
		t.Fatalf("ExecSimctl.ShutdownDevice already shutdown should succeed: %v", err)
	}
	if err := ex.ShutdownDevice(ctx, "U-FAKE-0"); err != nil {
		t.Fatalf("ExecSimctl.ShutdownDevice active: %v", err)
	}
}

func TestRunCLIHelpAndErrors(t *testing.T) {
	t.Setenv(EnvPoolDir, t.TempDir())
	t.Setenv(EnvPoolSize, "2")
	t.Setenv(EnvLeaseActive, "")
	t.Setenv(EnvSimUDID, "")

	sim := newFakeSimctl()
	var out, errBuf bytes.Buffer

	if code := RunCLI(context.Background(), nil, sim, strings.NewReader(""), &out, &errBuf); code != 2 {
		t.Fatalf("empty args exit=%d, want 2", code)
	}
	out.Reset()
	errBuf.Reset()
	if code := RunCLI(context.Background(), []string{"help"}, sim, strings.NewReader(""), &out, &errBuf); code != 0 || !strings.Contains(out.String(), "hatchery-sim run") {
		t.Fatalf("help exit=%d out=%s", code, out.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := RunCLI(context.Background(), []string{"bogus"}, sim, strings.NewReader(""), &out, &errBuf); code != 2 {
		t.Fatalf("unknown cmd exit=%d, want 2", code)
	}
	out.Reset()
	errBuf.Reset()
	if code := RunCLI(context.Background(), []string{"run"}, sim, strings.NewReader(""), &out, &errBuf); code != 2 {
		t.Fatalf("run without command exit=%d, want 2", code)
	}
	out.Reset()
	errBuf.Reset()
	if code := RunCLI(context.Background(), []string{"status"}, sim, strings.NewReader(""), &out, &errBuf); code != 0 || !strings.Contains(out.String(), "lock=FREE") {
		t.Fatalf("status plain exit=%d out=%s err=%s", code, out.String(), errBuf.String())
	}

	t.Setenv(EnvPoolSize, "99")
	if _, err := ResolveConfigFromEnv(); err == nil {
		t.Fatal("expected error for invalid pool size 99")
	}
}
