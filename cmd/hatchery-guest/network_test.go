//go:build linux

package main

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestConfigureNetworkWith(t *testing.T) {
	var busyboxCalls [][]string
	err := configureNetworkWith(func(name string, args ...string) ([]byte, error) {
		busyboxCalls = append(busyboxCalls, append([]string{name}, args...))
		return nil, nil
	}, fileSet("/bin/busybox"))
	if err != nil {
		t.Fatalf("configureNetworkWith(busybox): %v", err)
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

	var fallbackCalls [][]string
	err = configureNetworkWith(func(name string, args ...string) ([]byte, error) {
		fallbackCalls = append(fallbackCalls, append([]string{name}, args...))
		return nil, nil
	}, fileSet("/usr/sbin/ip"))
	if err != nil {
		t.Fatalf("configureNetworkWith(fallback): %v", err)
	}

	wantFallback := [][]string{
		{"/usr/sbin/ip", "link", "set", "lo", "up"},
		{"/usr/sbin/ip", "addr", "add", "10.200.0.2/30", "dev", "eth0"},
		{"/usr/sbin/ip", "link", "set", "eth0", "up"},
		{"/usr/sbin/ip", "route", "add", "default", "via", "10.200.0.1", "dev", "eth0"},
	}
	if !reflect.DeepEqual(fallbackCalls, wantFallback) {
		t.Fatalf("fallback calls = %v, want %v", fallbackCalls, wantFallback)
	}

	orig := runNetCmd
	t.Cleanup(func() { runNetCmd = orig })
	runNetCmd = func(_ string, _ ...string) ([]byte, error) { return nil, nil }
	if err := configureNetwork(); err != nil {
		t.Fatalf("configureNetwork: %v", err)
	}
}

func TestConfigureNetworkWithError(t *testing.T) {
	err := configureNetworkWith(func(_ string, args ...string) ([]byte, error) {
		if slices.Contains(args, "addr") {
			return []byte("ip: can't find device 'eth0'\n"), errors.New("exit status 1")
		}
		return nil, nil
	}, fileSet("/bin/busybox"))
	if err == nil {
		t.Fatal("expected error when ip addr fails")
	}
	if !strings.Contains(err.Error(), "can't find device 'eth0'") {
		t.Fatalf("error %q does not include command output", err.Error())
	}

	errEmpty := configureNetworkWith(func(_ string, args ...string) ([]byte, error) {
		if slices.Contains(args, "route") {
			return nil, errors.New("exit status 2")
		}
		return nil, nil
	}, fileSet("/sbin/ip"))
	if errEmpty == nil || !strings.Contains(errEmpty.Error(), "exit status 2") {
		t.Fatalf("empty-output error = %v, want exit status 2", errEmpty)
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
