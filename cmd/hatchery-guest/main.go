//go:build linux

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"hatchery/internal/microvm"
)

const (
	guestUser = 1000
	workDir   = "/work/workspace"
	toolDir   = "/work/.hatchery"
)

func main() {
	if os.Getpid() != 1 {
		panic("hatchery-guest must run as PID 1")
	}
	disk, err := os.OpenFile("/dev/vdc", os.O_WRONLY, 0)
	if err != nil {
		panic(err)
	}
	if err := os.Chmod("/dev/vdc", 0600); err != nil {
		panic(err)
	}

	logs := &guestLogs{disk: disk}
	workspace, result := run(logs)
	if workspace != nil {
		if err := unix.Syncfs(int(workspace.Fd())); err != nil {
			result.Error = fmt.Sprintf("sync workspace: %v", err)
		}
		workspace.Close()
	}
	if err := logs.flush(); err != nil {
		panic(err)
	}

	result.Error = result.Error[:min(240, len(result.Error))]
	result.ArchiveError = result.ArchiveError[:min(240, len(result.ArchiveError))]
	payload, err := json.Marshal(result)
	if err != nil {
		panic(err)
	}
	if err := microvm.WriteFrame(disk, payload); err != nil {
		panic(err)
	}
	disk.Close()
	// The host stops the VM after it reads the committed result.
	_ = syscall.Reboot(syscall.LINUX_REBOOT_CMD_POWER_OFF)
	for {
		time.Sleep(time.Hour)
	}
}

func run(logs *guestLogs) (*os.File, microvm.GuestResult) {
	result := microvm.GuestResult{Stage: "setup"}
	if err := logs.flush(); err != nil {
		result.Error = err.Error()
		return nil, result
	}
	workspace, err := mountWorkspace()
	if err != nil {
		result.Error = err.Error()
		return nil, result
	}

	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(microvm.HeartbeatInterval)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				if err := logs.flush(); err != nil {
					panic(err)
				}
				if logs.progress.Sequence%5 == 0 {
					if err := unix.Syncfs(int(workspace.Fd())); err != nil {
						panic(err)
					}
				}
			}
		}
	}()
	defer func() {
		close(done)
		<-stopped
	}()

	input, err := readInput(logs)
	if err != nil {
		result.Error = err.Error()
		return workspace, result
	}

	if input.Source != "" {
		if err := os.WriteFile(workDir+"/main.go", []byte(input.Source), 0644); err != nil {
			result.Error = err.Error()
			return workspace, result
		}
		result.Stage = "build"
		result.ExitStatus, result.Error = execute(&logs.stdout, &logs.stderr, nil, "/go/bin/go", "build", "-p=2", "-o", toolDir+"/program", "main.go")
		if result.ExitStatus != nil && *result.ExitStatus == 0 {
			result.Stage = "run"
			result.ExitStatus, result.Error = execute(&logs.stdout, &logs.stderr, nil, toolDir+"/program")
		}
		return workspace, result
	}

	result.Stage = "run"
	result.ExitStatus, result.Error = execute(&logs.stdout, &logs.stderr, nil, "/bin/sh", "-c", input.Command)
	archive := &archiveWriter{w: io.NewOffsetWriter(logs.disk, microvm.ArchiveOffset)}
	code, errText := execute(archive, &logs.stderr, nil, "/bin/busybox", "tar", "-czf", "-", "-C", workDir, ".")
	switch {
	case archive.full:
		result.ArchiveError = "workspace archive exceeds 128 MiB"
	case errText != "":
		result.ArchiveError = errText
	case code == nil || *code != 0:
		result.ArchiveError = "could not archive the workspace"
	default:
		result.ArchiveBytes = archive.size
	}
	return workspace, result
}

func mountWorkspace() (*os.File, error) {
	if err := syscall.Mount("proc", "/proc", "proc", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, "hidepid=2"); err != nil {
		return nil, fmt.Errorf("mount proc: %w", err)
	}
	if err := syscall.Mount("/dev/vdd", "/work", "ext4", syscall.MS_NOSUID|syscall.MS_NODEV, "commit=5"); err != nil {
		return nil, fmt.Errorf("mount work disk: %w", err)
	}
	for _, dir := range []string{workDir, toolDir} {
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if err := os.Lchown(dir, guestUser, guestUser); err != nil {
			return nil, err
		}
	}
	return os.Open("/work")
}

func readInput(logs *guestLogs) (microvm.GuestInput, error) {
	var input microvm.GuestInput
	f, err := os.Open("/dev/vdb")
	if err != nil {
		return input, err
	}
	defer f.Close()
	payload, err := microvm.ReadFrame(f, microvm.MaxRequestBytes)
	if err != nil {
		return input, err
	}
	if err := json.Unmarshal(payload, &input); err != nil {
		return input, err
	}
	if input.BundleBytes > 0 {
		flags := "-xf"
		if strings.HasSuffix(input.Bundle, ".gz") {
			flags = "-xzf"
		}
		data := io.NewSectionReader(f, microvm.InputOffset, input.BundleBytes)
		code, message := execute(&logs.stdout, &logs.stderr, data, "/bin/busybox", "tar", flags, "-")
		if code == nil {
			return input, fmt.Errorf("unpack workspace: %s", message)
		}
		if *code != 0 {
			return input, fmt.Errorf("unpack workspace exited with status %d", *code)
		}
	}
	return input, nil
}

func execute(stdout, stderr io.Writer, stdin io.Reader, executable string, args ...string) (*int, string) {
	cmd := exec.Command(executable, args...)
	cmd.Dir = workDir
	cmd.Env = []string{
		"PATH=/go/bin:/bin", "GOROOT=/go", "HOME=" + toolDir, "TMPDIR=" + toolDir, "GOCACHE=" + toolDir + "/cache",
		"CGO_ENABLED=0", "GOENV=off", "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off", "GOMAXPROCS=2",
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: guestUser, Gid: guestUser}}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	// PID 1 is the only supervisor. End any descendants left behind by this command.
	_ = syscall.Kill(-1, syscall.SIGKILL)
	var exit *exec.ExitError
	switch {
	case err == nil:
		code := 0
		return &code, ""
	case errors.As(err, &exit):
		status := exit.Sys().(syscall.WaitStatus)
		code := status.ExitStatus()
		if status.Signaled() {
			code = 128 + int(status.Signal())
		}
		return &code, ""
	default:
		return nil, err.Error()
	}
}
