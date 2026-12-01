//go:build !windows

package proccompose

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ang-ee/angee-operator/internal/runtime"
)

// A transient job's foreground process-compose, and the process it started,
// both ignoring SIGINT and SIGTERM, are interrupted on cancellation and
// killed as a group once the wait delay runs out: RunJob returns after that
// delay, not before, with the leader reaped and every member of its group
// gone.
//
// A member other than the leader is reaped by whatever process adopts it
// once the leader dies (init, launchd, a subreaper), not by RunJob, and
// until then kill(pid, 0) still finds it, however dead. So the group's end is
// read from a FIFO every member holds open for writing (fd 9, inherited from
// the leader, the sleep included): the kernel closes a process's files when
// it exits, before anything reaps it, and the FIFO reads EOF once the last
// member has. That a member which ignores INT and TERM has exited at all is
// the group kill; that RunJob's completion waits for that kill is
// processgroup's unit tests'.
func TestTransientJobKillsAnINTIgnoringProcessGroupAfterTheWaitDelay(t *testing.T) {
	root := t.TempDir()
	parentPID := filepath.Join(root, "parent.pid")
	readyFIFO := filepath.Join(root, "ready")
	aliveFIFO := filepath.Join(root, "alive")
	for _, fifo := range []string{readyFIFO, aliveFIFO} {
		if err := syscall.Mkfifo(fifo, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ready, err := os.OpenFile(readyFIFO, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer ready.Close()
	// The read end, opened first and without blocking, so the script's open
	// for writing finds a reader and does not block either.
	alive, err := os.OpenFile(aliveFIFO, os.O_RDONLY|syscall.O_NONBLOCK, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer alive.Close()
	// A run that fails leaves no member behind: the group is the leader's,
	// so its id is the leader's pid.
	t.Cleanup(func() {
		if data, err := os.ReadFile(parentPID); t.Failed() && err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 1 {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
	})
	binary := filepath.Join(root, "fake-process-compose")
	script := fmt.Sprintf(`#!/bin/sh
trap '' INT TERM
exec 9> %q
sh -c 'trap "" INT TERM; while :; do sleep 30; done' &
echo $$ > %q
printf ready > %q
wait
`, aliveFIFO, parentPID, readyFIFO)
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	configuration, err := Marshal(File{Version: "0.5", Processes: map[string]Process{"capture": {
		Command: "unused", Shutdown: &Shutdown{TimeoutSeconds: 1},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, runErr := (Backend{LookupPath: func(string) (string, error) { return binary, nil }}).RunJob(ctx, runtime.Target{Root: root}, runtime.JobSpec{
			Name: "capture", Configuration: configuration, Transient: true,
		})
		finished <- runErr
	}()
	readyResult := make(chan error, 1)
	go func() {
		_, readErr := io.ReadFull(ready, make([]byte, len("ready")))
		readyResult <- readErr
	}()
	select {
	case err := <-readyResult:
		if err != nil {
			t.Fatalf("wait for fake process-compose readiness: %v", err)
		}
	case <-time.After(5 * time.Second):
		_ = ready.Close()
		t.Fatal("fake process-compose did not report readiness")
	}
	started := time.Now()
	cancel()
	select {
	case err = <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("RunJob() did not return after cancellation")
	}
	elapsed := time.Since(started)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunJob() error = %v, want context cancellation", err)
	}
	if elapsed < 2*time.Second || elapsed > 4*time.Second {
		t.Fatalf("RunJob() returned after %s, want the 2s interrupt grace before group kill", elapsed)
	}
	assertUnixProcessGone(t, parentPID)
	if err := readFIFOToEOF(alive, 5*time.Second); err != nil {
		t.Fatalf("the job's process group after RunJob(): %v; want every member exited", err)
	}
}

// readFIFOToEOF reads fifo, opened non-blocking, until it reads EOF, every
// writer having closed it, for up to within. It reads with the raw
// descriptor, polling: Darwin's kqueue signals no reader when a FIFO's last
// writer closes, so Go never adds a FIFO to its poller there (Go issue
// 24164), and a read deadline cannot be set on one.
func readFIFOToEOF(fifo *os.File, within time.Duration) error {
	conn, err := fifo.SyscallConn()
	if err != nil {
		return err
	}
	deadline := time.Now().Add(within)
	for {
		var n int
		var readErr error
		if err := conn.Read(func(fd uintptr) bool {
			n, readErr = syscall.Read(int(fd), make([]byte, 1))
			return true
		}); err != nil {
			return err
		}
		switch {
		case n == 0 && readErr == nil:
			return nil
		case n > 0:
			return fmt.Errorf("read %d byte(s), not EOF", n)
		case !errors.Is(readErr, syscall.EAGAIN):
			return readErr
		case time.Now().After(deadline):
			return fmt.Errorf("a writer still holds it open after %s", within)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func assertUnixProcessGone(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); err == nil || errors.Is(err, syscall.EPERM) {
		t.Fatalf("process %d from %s still exists", pid, path)
	}
}
