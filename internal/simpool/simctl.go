package simpool

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
)

// Device represents one available CoreSimulator device from `xcrun simctl list devices available -j`.
type Device struct {
	Name        string `json:"name"`
	UDID        string `json:"udid"`
	State       string `json:"state"`
	IsAvailable bool   `json:"isAvailable"`
	RuntimeID   string `json:"-"`
}

// Runtime represents an available CoreSimulator runtime from `xcrun simctl list runtimes available -j`.
type Runtime struct {
	Name        string `json:"name"`
	Identifier  string `json:"identifier"`
	Version     string `json:"version"`
	IsAvailable bool   `json:"isAvailable"`
}

// DeviceType represents a CoreSimulator device profile from `xcrun simctl list devicetypes -j`.
type DeviceType struct {
	Name          string `json:"name"`
	Identifier    string `json:"identifier"`
	ProductFamily string `json:"productFamily"`
}

// Simctl abstracts `xcrun simctl` commands for hermetic testing.
type Simctl interface {
	ListAvailableDevices(ctx context.Context) ([]Device, error)
	ListAvailableRuntimes(ctx context.Context) ([]Runtime, error)
	ListDeviceTypes(ctx context.Context) ([]DeviceType, error)
	CreateDevice(ctx context.Context, name, deviceTypeID, runtimeID string) (string, error)
	BootDevice(ctx context.Context, udid string) error
	ShutdownDevice(ctx context.Context, udid string) error
}

// ExecSimctl invokes `/usr/bin/xcrun simctl` on the host.
type ExecSimctl struct {
	XcrunPath string
}

func (e ExecSimctl) xcrun() string {
	return cmp.Or(strings.TrimSpace(e.XcrunPath), "/usr/bin/xcrun")
}

func (e ExecSimctl) runOutput(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, e.xcrun(), args...) //nolint:gosec // invokes fixed xcrun simctl binary with validated arguments
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("xcrun %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func (e ExecSimctl) ListAvailableDevices(ctx context.Context) ([]Device, error) {
	raw, err := e.runOutput(ctx, "simctl", "list", "devices", "available", "-j")
	if err != nil {
		return nil, err
	}
	return parseDevicesJSON(raw)
}

func (e ExecSimctl) ListAvailableRuntimes(ctx context.Context) ([]Runtime, error) {
	raw, err := e.runOutput(ctx, "simctl", "list", "runtimes", "available", "-j")
	if err != nil {
		return nil, err
	}
	return parseRuntimesJSON(raw)
}

func (e ExecSimctl) ListDeviceTypes(ctx context.Context) ([]DeviceType, error) {
	raw, err := e.runOutput(ctx, "simctl", "list", "devicetypes", "-j")
	if err != nil {
		return nil, err
	}
	return parseDeviceTypesJSON(raw)
}

func (e ExecSimctl) CreateDevice(ctx context.Context, name, deviceTypeID, runtimeID string) (string, error) {
	raw, err := e.runOutput(ctx, "simctl", "create", name, deviceTypeID, runtimeID)
	if err != nil {
		return "", err
	}
	udid := strings.TrimSpace(string(raw))
	if udid == "" {
		return "", fmt.Errorf("simctl create %q returned empty UDID", name)
	}
	return udid, nil
}

func (e ExecSimctl) BootDevice(ctx context.Context, udid string) error {
	cmd := exec.CommandContext(ctx, e.xcrun(), "simctl", "boot", udid) //nolint:gosec // invokes fixed xcrun simctl binary
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if !strings.Contains(strings.ToLower(msg), "current state: booted") {
			return fmt.Errorf("xcrun simctl boot %s: %w (%s)", udid, err, msg)
		}
	}
	_, err := e.runOutput(ctx, "simctl", "bootstatus", udid, "-b")
	return err
}

func (e ExecSimctl) ShutdownDevice(ctx context.Context, udid string) error {
	cmd := exec.CommandContext(ctx, e.xcrun(), "simctl", "shutdown", udid) //nolint:gosec // invokes fixed xcrun simctl binary
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(strings.ToLower(msg), "current state: shutdown") {
			return nil
		}
		return fmt.Errorf("xcrun simctl shutdown %s: %w (%s)", udid, err, msg)
	}
	return nil
}

func parseDevicesJSON(raw []byte) ([]Device, error) {
	var payload struct {
		Devices map[string][]Device `json:"devices"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("parse simctl devices JSON: %w", err)
	}
	runtimes := make([]string, 0, len(payload.Devices))
	for rt := range payload.Devices {
		runtimes = append(runtimes, rt)
	}
	slices.Sort(runtimes)
	var out []Device
	for _, rt := range runtimes {
		for _, dev := range payload.Devices[rt] {
			if !dev.IsAvailable {
				continue
			}
			dev.RuntimeID = rt
			out = append(out, dev)
		}
	}
	return out, nil
}

func parseRuntimesJSON(raw []byte) ([]Runtime, error) {
	var payload struct {
		Runtimes []Runtime `json:"runtimes"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("parse simctl runtimes JSON: %w", err)
	}
	out := make([]Runtime, 0, len(payload.Runtimes))
	for _, rt := range payload.Runtimes {
		if rt.IsAvailable {
			out = append(out, rt)
		}
	}
	return out, nil
}

func parseDeviceTypesJSON(raw []byte) ([]DeviceType, error) {
	var payload struct {
		DeviceTypes []DeviceType `json:"devicetypes"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("parse simctl devicetypes JSON: %w", err)
	}
	return payload.DeviceTypes, nil
}

func selectLatestIOSRuntime(runtimes []Runtime) (Runtime, error) {
	var best Runtime
	found := false
	for _, rt := range runtimes {
		if !rt.IsAvailable || !isIOSRuntime(rt) {
			continue
		}
		if !found || compareVersionStrings(rt.Version, best.Version) > 0 {
			best = rt
			found = true
		}
	}
	if !found {
		return Runtime{}, errors.New("no available iOS Simulator runtime found")
	}
	return best, nil
}

func isIOSRuntime(rt Runtime) bool {
	if strings.Contains(rt.Identifier, ".SimRuntime.iOS-") {
		return true
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(rt.Name)), "ios ")
}

func selectDeviceType(types []DeviceType, preferredName string) (DeviceType, error) {
	want := strings.TrimSpace(preferredName)
	if want != "" {
		for _, dt := range types {
			if strings.EqualFold(strings.TrimSpace(dt.Name), want) || strings.EqualFold(strings.TrimSpace(dt.Identifier), want) {
				return dt, nil
			}
		}
	}
	for _, dt := range types {
		if strings.EqualFold(strings.TrimSpace(dt.ProductFamily), "iPhone") {
			return dt, nil
		}
	}
	return DeviceType{}, fmt.Errorf("no matching iPhone Simulator device type found (wanted %q)", preferredName)
}

func compareVersionStrings(a, b string) int {
	pa := strings.Split(strings.TrimSpace(a), ".")
	pb := strings.Split(strings.TrimSpace(b), ".")
	n := max(len(pa), len(pb))
	for i := range n {
		var va, vb int
		if i < len(pa) {
			va, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			vb, _ = strconv.Atoi(pb[i])
		}
		if c := cmp.Compare(va, vb); c != 0 {
			return c
		}
	}
	return cmp.Compare(a, b)
}
