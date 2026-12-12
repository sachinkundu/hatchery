//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"

	"hatchery/internal/microvm"
)

const (
	guestNetIface          = "eth0"
	guestNetCIDR           = "10.200.0.2/30"
	guestNetGateway        = "10.200.0.1"
	guestRuntimeResolvPath = "/run/resolv.conf"
	guestTargetResolvPath  = "/etc/resolv.conf"
)

type netCommandRunner func(name string, args ...string) ([]byte, error)

var runNetCmd netCommandRunner = func(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput() //nolint:gosec // PID 1 configures static guest networking via resolved ip binary
}

var syncResolvConf = func(gateway string) error {
	if os.Getpid() != 1 {
		return nil
	}
	return configureResolvConfWith(
		gateway,
		guestRuntimeResolvPath,
		guestTargetResolvPath,
		os.Lstat,
		os.WriteFile,
		syscall.Mount,
	)
}

func resolveGuestNetConfig(netCfg *microvm.GuestNetConfig) (string, string, error) {
	if netCfg == nil || (strings.TrimSpace(netCfg.CIDR) == "" && strings.TrimSpace(netCfg.Gateway) == "") {
		return guestNetCIDR, guestNetGateway, nil
	}
	cleaned := microvm.GuestNetConfig{
		CIDR:    strings.TrimSpace(netCfg.CIDR),
		Gateway: strings.TrimSpace(netCfg.Gateway),
	}
	if err := cleaned.Validate(); err != nil {
		return "", "", fmt.Errorf("invalid guest network config: %w", err)
	}
	return cleaned.CIDR, cleaned.Gateway, nil
}

func configureNetwork(netCfg *microvm.GuestNetConfig) error {
	return configureNetworkWith(netCfg, runNetCmd, guestFileExists, syncResolvConf)
}

func configureNetworkWith(
	netCfg *microvm.GuestNetConfig,
	run netCommandRunner,
	fileExists func(string) bool,
	resolvFn func(gateway string) error,
) error {
	cidr, gateway, err := resolveGuestNetConfig(netCfg)
	if err != nil {
		return err
	}
	ipBin, ipPrefix := resolveCommand(fileExists, "ip", "/sbin/ip", "/usr/sbin/ip", "/bin/ip")
	steps := [][]string{
		{"link", "set", "lo", "up"},
		{"addr", "add", cidr, "dev", guestNetIface},
		{"link", "set", guestNetIface, "up"},
		{"route", "add", "default", "via", gateway, "dev", guestNetIface},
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
	if resolvFn != nil {
		if err := resolvFn(gateway); err != nil {
			return err
		}
	}
	return nil
}

func configureResolvConfWith(
	gateway, stagingPath, targetPath string,
	lstatFn func(string) (os.FileInfo, error),
	writeFileFn func(string, []byte, os.FileMode) error,
	mountFn func(source, target, fstype string, flags uintptr, data string) error,
) error {
	info, err := lstatFn(targetPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat %s: %w", targetPath, err)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	content := fmt.Sprintf("nameserver %s\n", gateway)
	if err := writeFileFn(stagingPath, []byte(content), 0644); err != nil {
		return fmt.Errorf("write %s: %w", stagingPath, err)
	}
	if err := mountFn(stagingPath, targetPath, "", syscall.MS_BIND, ""); err != nil {
		return fmt.Errorf("bind mount %s: %w", targetPath, err)
	}
	return nil
}
