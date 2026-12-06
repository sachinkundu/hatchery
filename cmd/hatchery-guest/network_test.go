//go:build linux

package main

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestConfigureNetworkWith(t *testing.T) {
	var calls [][]string
	err := configureNetworkWith(func(name string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string{name}, args...))
		return nil, nil
	})
	if err != nil {
		t.Fatalf("configureNetworkWith: %v", err)
	}

	want := [][]string{
		{"/bin/busybox", "ip", "link", "set", "lo", "up"},
		{"/bin/busybox", "ip", "addr", "add", "10.200.0.2/30", "dev", "eth0"},
		{"/bin/busybox", "ip", "link", "set", "eth0", "up"},
		{"/bin/busybox", "ip", "route", "add", "default", "via", "10.200.0.1", "dev", "eth0"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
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
		if len(args) >= 2 && args[1] == "addr" {
			return []byte("ip: can't find device 'eth0'\n"), errors.New("exit status 1")
		}
		return nil, nil
	})
	if err == nil {
		t.Fatal("expected error when ip addr fails")
	}
	if !strings.Contains(err.Error(), "can't find device 'eth0'") {
		t.Fatalf("error %q does not include command output", err.Error())
	}

	errEmpty := configureNetworkWith(func(_ string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[1] == "route" {
			return nil, errors.New("exit status 2")
		}
		return nil, nil
	})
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
