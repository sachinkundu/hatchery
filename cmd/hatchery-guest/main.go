//go:build linux

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"hatchery/internal/microvm"
)

const (
	guestUser = 1000
	workDir   = "/work/workspace"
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
		_ = workspace.Close()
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
	_ = disk.Close()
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
	defer cleanupGuestTmp()
	if err := mountRuntimeTmpfs(); err != nil {
		result.Error = err.Error()
		return workspace, result
	}
	if err := mountDevPts(); err != nil {
		result.Error = err.Error()
		return workspace, result
	}

	stopHeartbeat := startHeartbeat(logs, workspace)
	defer stopHeartbeat()

	input, err := readInput(logs)
	if err != nil {
		result.Error = err.Error()
		return workspace, result
	}
	_ = os.Chmod("/dev/vdb", 0600)

	redact := redactValuesForGuest(input.Secrets)
	logs.setRedaction(redact)

	if err := configureNetwork(input.GuestNet); err != nil {
		result.Error = microvm.RedactString(err.Error(), redact)
		return workspace, result
	}

	if input.Source != "" {
		return workspace, runGoSource(logs, input.Source)
	}

	extraEnv, err := prepareRuntimeEnv(runtimeDir, input)
	if err != nil {
		result.Error = microvm.RedactString(err.Error(), redact)
		return workspace, result
	}

	result.Stage = "run"
	result.ExitStatus, result.Error = executeWithEnv(&logs.stdout, &logs.stderr, nil, extraEnv, "/bin/sh", "-c", input.Command)
	result.ArchiveBytes, result.ArchiveError = archiveWorkspace(logs)
	result.Error = microvm.RedactString(result.Error, redact)
	result.ArchiveError = microvm.RedactString(result.ArchiveError, redact)
	return workspace, result
}

func startHeartbeat(logs *guestLogs, workspace *os.File) func() {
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
	return func() {
		close(done)
		<-stopped
	}
}

func runGoSource(logs *guestLogs, source string) microvm.GuestResult {
	result := microvm.GuestResult{Stage: "setup"}
	if err := os.WriteFile(workDir+"/main.go", []byte(source), 0644); err != nil { //nolint:gosec // written by PID 1 and read by unprivileged guestUser (uid 1000)
		result.Error = err.Error()
		return result
	}
	result.Stage = "build"
	goBin, goArgs := resolveCommand(guestFileExists, "", "/usr/local/go/bin/go", "/go/bin/go")
	goArgs = append(goArgs, "build", "-p=2", "-o", toolDir+"/program", "main.go")
	result.ExitStatus, result.Error = execute(&logs.stdout, &logs.stderr, nil, goBin, goArgs...)
	if result.ExitStatus != nil && *result.ExitStatus == 0 {
		result.Stage = "run"
		result.ExitStatus, result.Error = execute(&logs.stdout, &logs.stderr, nil, toolDir+"/program")
	}
	return result
}

func archiveWorkspace(logs *guestLogs) (int64, string) {
	archive := &archiveWriter{w: io.NewOffsetWriter(logs.disk, microvm.ArchiveOffset)}
	tarBin, tarArgs := resolveCommand(guestFileExists, "tar", "/bin/tar", "/usr/bin/tar")
	tarArgs = append(tarArgs, "-czf", "-", "-C", workDir, ".")
	code, errText := execute(archive, &logs.stderr, nil, tarBin, tarArgs...)
	switch {
	case archive.full:
		return 0, "workspace archive exceeds 128 MiB"
	case errText != "":
		return 0, errText
	case code == nil || *code != 0:
		return 0, "could not archive the workspace"
	default:
		return archive.size, ""
	}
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
	if err := mountGuestTmp(); err != nil {
		return nil, err
	}
	return os.Open("/work")
}

func mountGuestTmp() error {
	return mountGuestTmpWith(toolDir, "/tmp", os.Lstat, os.RemoveAll, os.MkdirAll, os.Chmod, os.Stat, syscall.Mount)
}

func cleanupGuestTmp() {
	cleanupGuestTmpWith(toolDir, "/tmp", syscall.Unmount, os.RemoveAll)
}

func cleanupGuestTmpWith(
	baseToolDir, targetDir string,
	unmountFn func(target string, flags int) error,
	removeAllFn func(path string) error,
) {
	_ = unmountFn(targetDir, 0)
	_ = removeAllFn(filepath.Join(baseToolDir, "tmp"))
}

func ensureRealDir(path string, lstatFn func(string) (os.FileInfo, error)) error {
	info, err := lstatFn(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%s is not a real directory", path)
	}
	return nil
}

func mountGuestTmpWith(
	baseToolDir, targetDir string,
	lstatFn func(name string) (os.FileInfo, error),
	removeAllFn func(path string) error,
	mkdirAllFn func(path string, perm os.FileMode) error,
	chmodFn func(name string, mode os.FileMode) error,
	statFn func(name string) (os.FileInfo, error),
	mountFn func(source, target, fstype string, flags uintptr, data string) error,
) error {
	const tmpMode = os.ModeSticky | 0777
	if err := ensureRealDir(baseToolDir, lstatFn); err != nil {
		return fmt.Errorf("verify guest tool dir: %w", err)
	}
	srcDir := filepath.Join(baseToolDir, "tmp")
	// Remove any leftover /tmp contents or attacker-planted symlink from a resumed workspace disk.
	if err := removeAllFn(srcDir); err != nil {
		return fmt.Errorf("reset guest tmp dir: %w", err)
	}
	if err := mkdirAllFn(srcDir, tmpMode); err != nil {
		return fmt.Errorf("create guest tmp dir: %w", err)
	}
	if err := ensureRealDir(srcDir, lstatFn); err != nil {
		return fmt.Errorf("verify guest tmp dir: %w", err)
	}
	if err := chmodFn(srcDir, tmpMode); err != nil {
		return fmt.Errorf("chmod guest tmp dir: %w", err)
	}
	info, err := statFn(targetDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat %s: %w", targetDir, err)
	}
	if !info.IsDir() {
		return nil
	}
	if err := mountFn(srcDir, targetDir, "", syscall.MS_BIND, ""); err != nil {
		return fmt.Errorf("bind mount %s: %w", targetDir, err)
	}
	return nil
}

func readInput(logs *guestLogs) (microvm.GuestInput, error) {
	var input microvm.GuestInput
	f, err := os.Open("/dev/vdb")
	if err != nil {
		return input, err
	}
	defer func() { _ = f.Close() }()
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
		tarBin, tarArgs := resolveCommand(guestFileExists, "tar", "/bin/tar", "/usr/bin/tar")
		tarArgs = append(tarArgs, flags, "-")
		code, message := execute(&logs.stdout, &logs.stderr, data, tarBin, tarArgs...)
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
	return executeWithEnv(stdout, stderr, stdin, nil, executable, args...)
}

func executeWithEnv(stdout, stderr io.Writer, stdin io.Reader, extraEnv []string, executable string, args ...string) (*int, string) {
	cmd := exec.Command(executable, args...) //nolint:gosec // guest init intentionally executes requested sandbox commands inside the microVM
	cmd.Dir = workDir
	cmd.Env = append(guestEnv(), extraEnv...)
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
		status, ok := exit.Sys().(syscall.WaitStatus)
		if !ok {
			code := exit.ExitCode()
			return &code, ""
		}
		code := status.ExitStatus()
		if status.Signaled() {
			code = 128 + int(status.Signal())
		}
		return &code, ""
	default:
		return nil, err.Error()
	}
}
