package simpool

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	DefaultPoolSize    = 2
	MaxPoolSize        = 8
	DefaultLockDir     = "/tmp/hatchery-ios-sim-pool"
	DefaultNamePrefix  = "Hatchery-iPhone-"
	DefaultDeviceType  = "iPhone 16"
	DefaultWaitTimeout = 1800 * time.Second
	defaultPollEvery   = 250 * time.Millisecond

	EnvPoolSize      = "HATCHERY_IOS_SIM_POOL_SIZE"
	EnvPoolDir       = "HATCHERY_IOS_SIM_POOL_DIR"
	EnvNamePrefix    = "HATCHERY_IOS_SIM_PREFIX"
	EnvDeviceType    = "HATCHERY_IOS_SIM_DEVICE_TYPE"
	EnvSimUDIDs      = "HATCHERY_IOS_SIM_UDIDS"
	EnvSimUDID       = "HATCHERY_IOS_SIM_UDID"
	EnvSimName       = "HATCHERY_IOS_SIM_NAME"
	EnvSimSlot       = "HATCHERY_IOS_SIM_SLOT"
	EnvSimLock       = "HATCHERY_IOS_SIM_LOCK"
	EnvLeaseActive   = "HATCHERY_IOS_SIM_LEASE_ACTIVE"
	EnvSimDest       = "SIMULATOR_DESTINATION"
	provisionLockRel = "provision.lock"
)

// Config controls how the shared Simulator pool is provisioned and leased.
type Config struct {
	PoolSize     int
	LockDir      string
	NamePrefix   string
	DeviceType   string
	ExplicitUDID []string
	PollInterval time.Duration
}

// Slot describes one resolved Simulator slot in the shared pool.
type Slot struct {
	Index    int    `json:"slot"`
	Name     string `json:"name"`
	UDID     string `json:"udid"`
	State    string `json:"state"`
	LockPath string `json:"lock_path"`
}

// SlotStatus reports live lock and Simulator state for one pool slot.
type SlotStatus struct {
	Slot
	Locked bool   `json:"locked"`
	Holder string `json:"holder,omitempty"`
}

// Lease represents an active exclusive flock lease on one Simulator slot.
type Lease struct {
	Slot      Slot
	Inherited bool
	file      *os.File
}

// Release releases the underlying kernel flock lock (no-op for inherited leases).
func (l *Lease) Release() error {
	if l == nil || l.Inherited || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return f.Close()
}

// ResolveConfigFromEnv constructs a validated Config from HATCHERY_IOS_SIM_* environment variables.
func ResolveConfigFromEnv() (Config, error) {
	size := DefaultPoolSize
	if raw := strings.TrimSpace(os.Getenv(EnvPoolSize)); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > MaxPoolSize {
			return Config{}, fmt.Errorf("invalid %s %q (want integer in 1..%d)", EnvPoolSize, raw, MaxPoolSize)
		}
		size = n
	}

	explicit := parseExplicitUDIDs(size)
	if len(explicit) > size {
		size = min(len(explicit), MaxPoolSize)
	}

	return Config{
		PoolSize:     size,
		LockDir:      cmp.Or(strings.TrimSpace(os.Getenv(EnvPoolDir)), DefaultLockDir),
		NamePrefix:   cmp.Or(strings.TrimSpace(os.Getenv(EnvNamePrefix)), DefaultNamePrefix),
		DeviceType:   cmp.Or(strings.TrimSpace(os.Getenv(EnvDeviceType)), DefaultDeviceType),
		ExplicitUDID: explicit,
		PollInterval: defaultPollEvery,
	}, nil
}

func parseExplicitUDIDs(size int) []string {
	var list []string
	if raw := strings.TrimSpace(os.Getenv(EnvSimUDIDs)); raw != "" {
		for part := range strings.SplitSeq(raw, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				list = append(list, trimmed)
			}
		}
	}
	maxIdx := max(size, len(list))
	out := make([]string, maxIdx)
	copy(out, list)
	anySet := len(list) > 0
	for i := range maxIdx {
		if perSlot := strings.TrimSpace(os.Getenv(fmt.Sprintf("%s_%d", EnvSimUDID, i))); perSlot != "" {
			out[i] = perSlot
			anySet = true
		}
	}
	if !anySet {
		return nil
	}
	return out
}

func normalizeConfig(cfg Config) Config {
	if cfg.PoolSize < 1 {
		cfg.PoolSize = DefaultPoolSize
	}
	if cfg.PoolSize > MaxPoolSize {
		cfg.PoolSize = MaxPoolSize
	}
	cfg.LockDir = cmp.Or(strings.TrimSpace(cfg.LockDir), DefaultLockDir)
	cfg.NamePrefix = cmp.Or(strings.TrimSpace(cfg.NamePrefix), DefaultNamePrefix)
	cfg.DeviceType = cmp.Or(strings.TrimSpace(cfg.DeviceType), DefaultDeviceType)
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollEvery
	}
	return cfg
}

// SlotLockPath returns the canonical lockfile path for pool slot index.
func SlotLockPath(lockDir string, index int) string {
	dir := cmp.Or(strings.TrimSpace(lockDir), DefaultLockDir)
	return filepath.Join(dir, fmt.Sprintf("slot-%d.lock", index))
}

// SlotName returns the canonical managed Simulator name for pool slot index.
func SlotName(prefix string, index int) string {
	p := cmp.Or(strings.TrimSpace(prefix), DefaultNamePrefix)
	return fmt.Sprintf("%s%d", p, index)
}

// EnsurePool resolves all PoolSize Simulator slots, creating any missing managed
// Simulators under a brief host-wide provision.lock so concurrent callers never
// create duplicates.
func EnsurePool(ctx context.Context, cfg Config, sim Simctl) ([]Slot, error) {
	cfg = normalizeConfig(cfg)
	if err := os.MkdirAll(cfg.LockDir, 0700); err != nil {
		return nil, fmt.Errorf("create simulator pool dir %s: %w", cfg.LockDir, err)
	}
	if sim == nil {
		sim = ExecSimctl{}
	}

	if hasCompleteExplicitUDIDs(cfg) {
		return resolveExplicitSlots(ctx, cfg, sim)
	}

	devices, err := sim.ListAvailableDevices(ctx)
	if err != nil {
		return nil, err
	}
	if slots, complete := matchManagedSlots(cfg, devices); complete {
		return slots, nil
	}

	provLock, err := acquireBlockingLock(filepath.Join(cfg.LockDir, provisionLockRel))
	if err != nil {
		return nil, fmt.Errorf("acquire simulator pool provision lock: %w", err)
	}
	defer func() {
		_ = syscall.Flock(int(provLock.Fd()), syscall.LOCK_UN)
		_ = provLock.Close()
	}()

	devices, err = sim.ListAvailableDevices(ctx)
	if err != nil {
		return nil, err
	}
	if slots, complete := matchManagedSlots(cfg, devices); complete {
		return slots, nil
	}
	return provisionMissingSlots(ctx, cfg, sim, devices)
}

func hasCompleteExplicitUDIDs(cfg Config) bool {
	if len(cfg.ExplicitUDID) < cfg.PoolSize {
		return false
	}
	for i := range cfg.PoolSize {
		if strings.TrimSpace(cfg.ExplicitUDID[i]) == "" {
			return false
		}
	}
	return true
}

func resolveExplicitSlots(ctx context.Context, cfg Config, sim Simctl) ([]Slot, error) {
	byUDID := make(map[string]Device)
	if devices, err := sim.ListAvailableDevices(ctx); err == nil {
		for _, d := range devices {
			byUDID[d.UDID] = d
		}
	}
	slots := make([]Slot, cfg.PoolSize)
	for i := range cfg.PoolSize {
		udid := strings.TrimSpace(cfg.ExplicitUDID[i])
		name := SlotName(cfg.NamePrefix, i)
		state := "Unknown"
		if dev, ok := byUDID[udid]; ok {
			name = dev.Name
			state = dev.State
		}
		slots[i] = Slot{
			Index:    i,
			Name:     name,
			UDID:     udid,
			State:    state,
			LockPath: SlotLockPath(cfg.LockDir, i),
		}
	}
	return slots, nil
}

func matchManagedSlots(cfg Config, devices []Device) ([]Slot, bool) {
	iosByName := make(map[string]Device)
	for _, dev := range devices {
		if !strings.Contains(dev.RuntimeID, ".SimRuntime.iOS-") && dev.RuntimeID != "" {
			continue
		}
		if existing, exists := iosByName[dev.Name]; !exists || existing.State != "Booted" && dev.State == "Booted" {
			iosByName[dev.Name] = dev
		}
	}

	slots := make([]Slot, cfg.PoolSize)
	complete := true
	for i := range cfg.PoolSize {
		name := SlotName(cfg.NamePrefix, i)
		if i < len(cfg.ExplicitUDID) && strings.TrimSpace(cfg.ExplicitUDID[i]) != "" {
			slots[i] = Slot{
				Index:    i,
				Name:     name,
				UDID:     strings.TrimSpace(cfg.ExplicitUDID[i]),
				State:    "Unknown",
				LockPath: SlotLockPath(cfg.LockDir, i),
			}
			continue
		}
		dev, ok := iosByName[name]
		if !ok {
			complete = false
			continue
		}
		slots[i] = Slot{
			Index:    i,
			Name:     dev.Name,
			UDID:     dev.UDID,
			State:    dev.State,
			LockPath: SlotLockPath(cfg.LockDir, i),
		}
	}
	return slots, complete
}

func provisionMissingSlots(ctx context.Context, cfg Config, sim Simctl, existing []Device) ([]Slot, error) {
	slots, _ := matchManagedSlots(cfg, existing)
	runtimes, err := sim.ListAvailableRuntimes(ctx)
	if err != nil {
		return nil, err
	}
	rt, err := selectLatestIOSRuntime(runtimes)
	if err != nil {
		return nil, err
	}
	devTypes, err := sim.ListDeviceTypes(ctx)
	if err != nil {
		return nil, err
	}
	dt, err := selectDeviceType(devTypes, cfg.DeviceType)
	if err != nil {
		return nil, err
	}

	for i := range cfg.PoolSize {
		if slots[i].UDID != "" {
			continue
		}
		name := SlotName(cfg.NamePrefix, i)
		udid, err := sim.CreateDevice(ctx, name, dt.Identifier, rt.Identifier)
		if err != nil {
			return nil, fmt.Errorf("create pool simulator %q: %w", name, err)
		}
		slots[i] = Slot{
			Index:    i,
			Name:     name,
			UDID:     udid,
			State:    "Shutdown",
			LockPath: SlotLockPath(cfg.LockDir, i),
		}
	}
	return slots, nil
}

// Acquire obtains an exclusive cross-process flock lease on the first available
// Simulator slot in the pool. If the current process already inherited an active
// lease (HATCHERY_IOS_SIM_LEASE_ACTIVE=1 and HATCHERY_IOS_SIM_UDID set), it
// returns a re-entrant lease reusing that Simulator without acquiring another slot.
func Acquire(ctx context.Context, cfg Config, sim Simctl, holder string) (*Lease, error) {
	cfg = normalizeConfig(cfg)
	if inherited, ok := inheritedLeaseFromEnv(cfg); ok {
		return inherited, nil
	}

	slots, err := EnsurePool(ctx, cfg, sim)
	if err != nil {
		return nil, err
	}

	for {
		for _, slot := range slots {
			f, locked, lockErr := tryAcquireSlotLock(slot, holder)
			if lockErr != nil {
				return nil, lockErr
			}
			if locked {
				return &Lease{Slot: slot, file: f}, nil
			}
		}

		timer := time.NewTimer(cfg.PollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("timed out waiting for free iOS Simulator slot (pool=%d): %w", len(slots), ctx.Err())
		case <-timer.C:
		}
	}
}

func inheritedLeaseFromEnv(cfg Config) (*Lease, bool) {
	if strings.TrimSpace(os.Getenv(EnvLeaseActive)) != "1" {
		return nil, false
	}
	udid := strings.TrimSpace(os.Getenv(EnvSimUDID))
	if udid == "" {
		return nil, false
	}
	slotIdx, err := strconv.Atoi(strings.TrimSpace(os.Getenv(EnvSimSlot)))
	if err != nil || slotIdx < 0 {
		slotIdx = 0
	}
	name := cmp.Or(strings.TrimSpace(os.Getenv(EnvSimName)), SlotName(cfg.NamePrefix, slotIdx))
	lockPath := cmp.Or(strings.TrimSpace(os.Getenv(EnvSimLock)), SlotLockPath(cfg.LockDir, slotIdx))
	return &Lease{
		Slot: Slot{
			Index:    slotIdx,
			Name:     name,
			UDID:     udid,
			LockPath: lockPath,
		},
		Inherited: true,
	}, true
}

// Status returns the current state and lock status of every slot in the pool.
func Status(ctx context.Context, cfg Config, sim Simctl) ([]SlotStatus, error) {
	cfg = normalizeConfig(cfg)
	slots, err := EnsurePool(ctx, cfg, sim)
	if err != nil {
		return nil, err
	}
	out := make([]SlotStatus, len(slots))
	for i, slot := range slots {
		locked, holder := probeSlotLock(slot.LockPath)
		out[i] = SlotStatus{
			Slot:   slot,
			Locked: locked,
			Holder: holder,
		}
	}
	return out, nil
}

// ShutdownUnlockedPoolSimulators shuts down only pool Simulators that are Booted
// and NOT currently locked by any live process. It never touches locked slots or
// non-pool Simulators, making timeout/cancellation cleanup safe under concurrency.
func ShutdownUnlockedPoolSimulators(ctx context.Context, cfg Config, sim Simctl) error {
	cfg = normalizeConfig(cfg)
	if sim == nil {
		sim = ExecSimctl{}
	}
	devices, err := sim.ListAvailableDevices(ctx)
	if err != nil {
		return err
	}
	slots, _ := matchManagedSlots(cfg, devices)
	var errs []error
	for _, slot := range slots {
		if slot.UDID == "" || !strings.EqualFold(slot.State, "Booted") {
			continue
		}
		f, locked, lockErr := tryAcquireSlotLock(slot, "cleanup")
		if lockErr != nil {
			errs = append(errs, lockErr)
			continue
		}
		if !locked {
			// Another live process currently owns this Simulator; leave it alone.
			continue
		}
		if err := sim.ShutdownDevice(ctx, slot.UDID); err != nil {
			errs = append(errs, err)
		}
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}
	return errors.Join(errs...)
}

// LeaseEnv returns a copy of baseEnv populated with the leased Simulator variables.
func LeaseEnv(baseEnv []string, lease *Lease) []string {
	env := make([]string, len(baseEnv))
	copy(env, baseEnv)
	if lease == nil {
		return env
	}
	env = setEnv(env, EnvLeaseActive, "1")
	env = setEnv(env, EnvSimSlot, strconv.Itoa(lease.Slot.Index))
	env = setEnv(env, EnvSimUDID, lease.Slot.UDID)
	env = setEnv(env, EnvSimName, lease.Slot.Name)
	env = setEnv(env, EnvSimLock, lease.Slot.LockPath)
	env = setEnv(env, EnvSimDest, "platform=iOS Simulator,id="+lease.Slot.UDID)
	return env
}

func acquireBlockingLock(lockPath string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Clean(lockPath), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func tryAcquireSlotLock(slot Slot, holder string) (*os.File, bool, error) {
	f, err := os.OpenFile(filepath.Clean(slot.LockPath), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, false, fmt.Errorf("open slot lock %s: %w", slot.LockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("flock %s: %w", slot.LockPath, err)
	}
	meta := fmt.Sprintf("pid=%d slot=%d udid=%s name=%s acquired=%s cmd=%s\n",
		os.Getpid(), slot.Index, slot.UDID, slot.Name, time.Now().UTC().Format(time.RFC3339), sanitizeMeta(holder))
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = f.WriteString(meta)
	return f, true, nil
}

func probeSlotLock(lockPath string) (bool, string) {
	f, err := os.OpenFile(filepath.Clean(lockPath), os.O_RDONLY, 0600)
	if err != nil {
		return false, ""
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			data, _ := os.ReadFile(filepath.Clean(lockPath))
			return true, strings.TrimSpace(string(data))
		}
		return false, ""
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false, ""
}

func sanitizeMeta(s string) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	if len(s) > 160 {
		return s[:160]
	}
	return s
}

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}
