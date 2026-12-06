//go:build linux

package main

import (
	"fmt"
	"os/exec"
	"strings"
)

const (
	guestNetIface   = "eth0"
	guestNetCIDR    = "10.200.0.2/30"
	guestNetGateway = "10.200.0.1"
)

type netCommandRunner func(name string, args ...string) ([]byte, error)

var runNetCmd netCommandRunner = func(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput() //nolint:gosec // PID 1 configures static guest networking via /bin/busybox ip
}

func configureNetwork() error {
	return configureNetworkWith(runNetCmd)
}

func configureNetworkWith(run netCommandRunner) error {
	steps := [][]string{
		{"ip", "link", "set", "lo", "up"},
		{"ip", "addr", "add", guestNetCIDR, "dev", guestNetIface},
		{"ip", "link", "set", guestNetIface, "up"},
		{"ip", "route", "add", "default", "via", guestNetGateway, "dev", guestNetIface},
	}
	for _, args := range steps {
		out, err := run("/bin/busybox", args...)
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg != "" {
				return fmt.Errorf("configure guest network (%s): %w: %s", strings.Join(args, " "), err, msg)
			}
			return fmt.Errorf("configure guest network (%s): %w", strings.Join(args, " "), err)
		}
	}
	return nil
}
