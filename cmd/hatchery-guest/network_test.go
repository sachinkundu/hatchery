//go:build linux

package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"hatchery/internal/microvm"
)

func TestConfigureNetworkWithDefaultAndSlotOverrides(t *testing.T) {
	var busyboxCalls [][]string
	var seenGateway string
	err := configureNetworkWith(nil, func(name string, args ...string) ([]byte, error) {
		busyboxCalls = append(busyboxCalls, append([]string{name}, args...))
		return nil, nil
	}, fileSet("/bin/busybox"), func(gw string) error {
		seenGateway = gw
		return nil
	})
	if err != nil {
		t.Fatalf("configureNetworkWith(nil, busybox): %v", err)
	}
	if seenGateway != "10.200.0.1" {
		t.Fatalf("seenGateway = %q, want 10.200.0.1", seenGateway)
	}

	wantBusybox := [][]string{
		{"/bin/busybox", "ip", "link", "set", "lo", "up"},
		{"/bin/busybox", "ip", "addr", "add", "10.200.0.2/30", "dev", "eth0"},
		{"/bin/busybox", "ip", "link", "set", "eth0", "up"},
		{"/bin/busybox", "ip", "route", "add", "default", "via", "10.200.0.1", "dev", "eth0"},
	}
	if !reflect.DeepEqual(busyboxCalls, wantBusybox) {
		t.Fatalf("busybox calls = %v, want %v", busyboxCalls, wantBusybox)
	}

	// Empty GuestNetConfig struct also falls back to slot 0 defaults.
	var emptyCfgCalls [][]string
	err = configureNetworkWith(&microvm.GuestNetConfig{}, func(name string, args ...string) ([]byte, error) {
		emptyCfgCalls = append(emptyCfgCalls, append([]string{name}, args...))
		return nil, nil
	}, fileSet("/usr/sbin/ip"), nil)
	if err != nil {
		t.Fatalf("configureNetworkWith(empty cfg): %v", err)
	}
	wantFallback := [][]string{
		{"/usr/sbin/ip", "link", "set", "lo", "up"},
		{"/usr/sbin/ip", "addr", "add", "10.200.0.2/30", "dev", "eth0"},
		{"/usr/sbin/ip", "link", "set", "eth0", "up"},
		{"/usr/sbin/ip", "route", "add", "default", "via", "10.200.0.1", "dev", "eth0"},
	}
	if !reflect.DeepEqual(emptyCfgCalls, wantFallback) {
		t.Fatalf("fallback calls = %v, want %v", emptyCfgCalls, wantFallback)
	}

	// Slot 1 and Slot 2 GuestNetConfig overrides configure their /30 CIDRs and gateways.
	slotCases := []struct {
		name string
		cfg  microvm.GuestNetConfig
	}{
		{
			name: "slot 1",
			cfg:  microvm.GuestNetConfig{CIDR: "10.200.0.6/30", Gateway: "10.200.0.5"},
		},
		{
			name: "slot 2",
			cfg:  microvm.GuestNetConfig{CIDR: "10.200.0.10/30", Gateway: "10.200.0.9"},
		},
	}
	for _, tc := range slotCases {
		t.Run(tc.name, func(t *testing.T) {
			var calls [][]string
			var resolvGW string
			err := configureNetworkWith(&tc.cfg, func(name string, args ...string) ([]byte, error) {
				calls = append(calls, append([]string{name}, args...))
				return nil, nil
			}, fileSet("/bin/busybox"), func(gw string) error {
				resolvGW = gw
				return nil
			})
			if err != nil {
				t.Fatalf("configureNetworkWith(%s): %v", tc.name, err)
			}
			want := [][]string{
				{"/bin/busybox", "ip", "link", "set", "lo", "up"},
				{"/bin/busybox", "ip", "addr", "add", tc.cfg.CIDR, "dev", "eth0"},
				{"/bin/busybox", "ip", "link", "set", "eth0", "up"},
				{"/bin/busybox", "ip", "route", "add", "default", "via", tc.cfg.Gateway, "dev", "eth0"},
			}
			if !reflect.DeepEqual(calls, want) {
				t.Fatalf("%s calls = %v, want %v", tc.name, calls, want)
			}
			if resolvGW != tc.cfg.Gateway {
				t.Fatalf("%s resolvGW = %q, want %q", tc.name, resolvGW, tc.cfg.Gateway)
			}
		})
	}

	orig := runNetCmd
	t.Cleanup(func() { runNetCmd = orig })
	runNetCmd = func(_ string, _ ...string) ([]byte, error) { return nil, nil }
	if err := configureNetwork(&microvm.GuestNetConfig{CIDR: "10.200.0.6/30", Gateway: "10.200.0.5"}); err != nil {
		t.Fatalf("configureNetwork(slot 1): %v", err)
	}
	if err := configureNetwork(nil); err != nil {
		t.Fatalf("configureNetwork(nil): %v", err)
	}
}

func TestConfigureNetworkWithErrorAndInvalidConfig(t *testing.T) {
	// Invalid partial or malformed GuestNetConfig fails closed before invoking ip.
	called := false
	err := configureNetworkWith(
		&microvm.GuestNetConfig{CIDR: "10.200.0.6/30", Gateway: "10.200.0.1"},
		func(_ string, _ ...string) ([]byte, error) {
			called = true
			return nil, nil
		},
		fileSet("/bin/busybox"),
		nil,
	)
	if err == nil || called {
		t.Fatalf("expected validation error before running ip: err=%v called=%v", err, called)
	}

	err = configureNetworkWith(nil, func(_ string, args ...string) ([]byte, error) {
		if slices.Contains(args, "addr") {
			return []byte("ip: can't find device 'eth0'\n"), errors.New("exit status 1")
		}
		return nil, nil
	}, fileSet("/bin/busybox"), nil)
	if err == nil {
		t.Fatal("expected error when ip addr fails")
	}
	if !strings.Contains(err.Error(), "can't find device 'eth0'") {
		t.Fatalf("error %q does not include command output", err.Error())
	}

	errEmpty := configureNetworkWith(nil, func(_ string, args ...string) ([]byte, error) {
		if slices.Contains(args, "route") {
			return nil, errors.New("exit status 2")
		}
		return nil, nil
	}, fileSet("/sbin/ip"), nil)
	if errEmpty == nil || !strings.Contains(errEmpty.Error(), "exit status 2") {
		t.Fatalf("empty-output error = %v, want exit status 2", errEmpty)
	}

	errResolv := configureNetworkWith(nil, func(_ string, _ ...string) ([]byte, error) {
		return nil, nil
	}, fileSet("/bin/busybox"), func(string) error {
		return errors.New("resolv mount failed")
	})
	if errResolv == nil || !strings.Contains(errResolv.Error(), "resolv mount failed") {
		t.Fatalf("resolv error = %v, want resolv mount failed", errResolv)
	}
}

func TestConfigureResolvConfWith(t *testing.T) {
	dir := t.TempDir()
	staging := filepath.Join(dir, "run-resolv.conf")
	target := filepath.Join(dir, "etc-resolv.conf")

	// Missing target is a clean no-op.
	mountCalled := false
	err := configureResolvConfWith("10.200.0.5", staging, target, os.Lstat, os.WriteFile, func(_, _, _ string, _ uintptr, _ string) error {
		mountCalled = true
		return nil
	})
	if err != nil || mountCalled {
		t.Fatalf("missing target: err=%v mountCalled=%v", err, mountCalled)
	}

	// Non-regular target (symlink) is skipped safely.
	linkTarget := filepath.Join(dir, "symlink-resolv.conf")
	if err := os.Symlink("/run/systemd/resolve/stub-resolv.conf", linkTarget); err != nil {
		t.Fatal(err)
	}
	err = configureResolvConfWith("10.200.0.5", staging, linkTarget, os.Lstat, os.WriteFile, func(_, _, _ string, _ uintptr, _ string) error {
		mountCalled = true
		return nil
	})
	if err != nil || mountCalled {
		t.Fatalf("symlink target: err=%v mountCalled=%v", err, mountCalled)
	}

	// Regular target writes nameserver <gateway> and bind-mounts staging -> target.
	if err := os.WriteFile(target, []byte("nameserver 10.200.0.1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	var gotSrc, gotDst string
	var gotFlags uintptr
	err = configureResolvConfWith("10.200.0.9", staging, target, os.Lstat, os.WriteFile, func(src, dst, _ string, flags uintptr, _ string) error {
		gotSrc, gotDst, gotFlags = src, dst, flags
		return nil
	})
	if err != nil {
		t.Fatalf("regular target configureResolvConfWith: %v", err)
	}
	if gotSrc != staging || gotDst != target || gotFlags != syscall.MS_BIND {
		t.Fatalf("mount args = (%q, %q, %d), want (%q, %q, MS_BIND)", gotSrc, gotDst, gotFlags, staging, target)
	}
	written, err := os.ReadFile(staging)
	if err != nil || string(written) != "nameserver 10.200.0.9\n" {
		t.Fatalf("staged resolv.conf = (%q, %v), want nameserver 10.200.0.9", written, err)
	}

	// Stat, write, and mount errors propagate cleanly.
	if err := configureResolvConfWith("10.200.0.5", staging, target, func(string) (os.FileInfo, error) {
		return nil, errors.New("stat boom")
	}, os.WriteFile, syscall.Mount); err == nil {
		t.Fatal("expected stat error")
	}
	if err := configureResolvConfWith("10.200.0.5", staging, target, os.Lstat, func(string, []byte, os.FileMode) error {
		return errors.New("write boom")
	}, syscall.Mount); err == nil {
		t.Fatal("expected write error")
	}
	if err := configureResolvConfWith("10.200.0.5", staging, target, os.Lstat, os.WriteFile, func(_, _, _ string, _ uintptr, _ string) error {
		return errors.New("mount boom")
	}); err == nil {
		t.Fatal("expected mount error")
	}
}

func TestDefaultRunNetCmdAndGuestEnv(t *testing.T) {
	out, err := runNetCmd("sh", "-c", "echo ok")
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("runNetCmd = (%q, %v), want (ok, nil)", out, err)
	}

	env := strings.Join(guestEnv(), "\n")
	if !strings.Contains(env, "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt") {
		t.Fatalf("guestEnv missing SSL_CERT_FILE: %s", env)
	}
	if strings.Contains(env, "GOPROXY=off") {
		t.Fatalf("guestEnv should allow Go module proxy: %s", env)
	}
}
