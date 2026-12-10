//go:build linux

package main

import (
	"fmt"
	"os/exec"
	"slices"
	"strings"
)

const (
	guestNetIface   = "eth0"
	guestNetCIDR    = "10.200.0.2/30"
	guestNetGateway = "10.200.0.1"
)

type netCommandRunner func(name string, args ...string) ([]byte, error)

var runNetCmd netCommandRunner = func(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput() //nolint:gosec // PID 1 configures static guest networking via resolved ip binary
}

func configureNetwork() error {
	return configureNetworkWith(runNetCmd, guestFileExists)
}

func configureNetworkWith(run netCommandRunner, fileExists func(string) bool) error {
	ipBin, ipPrefix := resolveCommand(fileExists, "ip", "/sbin/ip", "/usr/sbin/ip", "/bin/ip")
	steps := [][]string{
		{"link", "set", "lo", "up"},
		{"addr", "add", guestNetCIDR, "dev", guestNetIface},
		{"link", "set", guestNetIface, "up"},
		{"route", "add", "default", "via", guestNetGateway, "dev", guestNetIface},
	}
	for _, step := range steps {
		args := append(slices.Clone(ipPrefix), step...)
		out, err := run(ipBin, args...)
		if err != nil {
			msg := strings.TrimSpace(string(out))
			cmdDesc := "ip " + strings.Join(step, " ")
			if msg != "" {
				return fmt.Errorf("configure guest network (%s): %w: %s", cmdDesc, err, msg)
			}
			return fmt.Errorf("configure guest network (%s): %w", cmdDesc, err)
		}
	}
	return nil
}
