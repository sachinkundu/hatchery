//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"hatchery/internal/rootfs"
)

const defaultStateDir = "/var/lib/hatchery-firecracker"

var (
	stateDir   = defaultStateDir
	jailBase   = stateDir + "/jails"
	jailDir    = jailBase + "/firecracker"
	jobsDir    = stateDir + "/jobs"
	inboxDir   = stateDir + "/inbox"
	imagesDir  = stateDir + "/images"
	harnessDir = stateDir + "/harness"
	libexec    = "/usr/local/libexec/hatchery"
)

func imagesPath() string {
	if stateDir != defaultStateDir {
		return filepath.Join(stateDir, "images")
	}
	return imagesDir
}

func harnessPath() string {
	if stateDir != defaultStateDir {
		return filepath.Join(stateDir, "harness")
	}
	return harnessDir
}

func main() {
	if hasBuildImageFlag(os.Args[1:]) {
		if err := runBuildImageCLI(context.Background(), os.Args[1:], os.Stdout, nil, nil); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := serve(); err != nil {
		log.Fatal(err)
	}
}

func hasBuildImageFlag(args []string) bool {
	return slices.Contains(args, "--build-image") || slices.Contains(args, "-build-image")
}

func serve() error {
	if os.Getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) || os.Getenv("LISTEN_FDS") != "1" {
		return errors.New("runner requires one systemd socket")
	}
	socket := os.NewFile(3, "hatchery-runner.socket")
	listener, err := net.FileListener(socket)
	_ = socket.Close()
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()

	vmm, err := user.Lookup("hatchery-vmm")
	if err != nil {
		return err
	}
	uid, err := strconv.Atoi(vmm.Uid)
	if err != nil {
		return err
	}
	gid, err := strconv.Atoi(vmm.Gid)
	if err != nil {
		return err
	}
	for _, dir := range []string{jailDir, jobsDir, inboxDir, imagesPath()} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}
	if err := rootfs.SweepStaleTempEntries(imagesPath(), 2*time.Hour, nil); err != nil {
		return fmt.Errorf("sweep stale rootfs build artifacts: %w", err)
	}
	jobs := &jobServer{vmmUID: uid, vmmGID: gid}
	if err := jobs.recover(); err != nil {
		return fmt.Errorf("recover job records: %w", err)
	}
	warnWorkspaceTemplateSize(stateDir, log.Printf)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", jobs.runnerStatus)
	mux.HandleFunc("POST /images/ensure", jobs.ensureImage)
	mux.HandleFunc("PUT /jobs/{id}", jobs.submit)
	mux.HandleFunc("GET /jobs/{id}", jobs.status)
	mux.HandleFunc("POST /jobs/{id}/cancel", jobs.cancel)
	mux.HandleFunc("GET /jobs/{id}/artifacts/{name}", jobs.artifact)
	mux.HandleFunc("POST /run", jobs.runSource)
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       15 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	return server.Serve(listener)
}
