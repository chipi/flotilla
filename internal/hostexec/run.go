package hostexec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// ExecRunner runs an argv directly (exec, never a shell) in its own process group, so a timeout kills
// the command and every child it started.
type ExecRunner struct{}

// pipeWait is how long, after the command itself has exited or been killed, the runner waits for its output pipe to
// close: a descendant that left the process group and still holds stdout cannot hold the executor past it.
const pipeWait = 2 * time.Second

// capped keeps the last max bytes written to it and the SHA-256 of everything, in memory bounded by 2*max.
type capped struct {
	mu    sync.Mutex
	max   int
	buf   []byte
	h     hash.Hash
	total int64
}

func newCapped(max int) *capped { return &capped{max: max, h: sha256.New()} }

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.h.Write(p)
	c.total += int64(len(p))
	if len(p) >= c.max {
		c.buf = append(c.buf[:0], p[len(p)-c.max:]...)
		return len(p), nil
	}
	c.buf = append(c.buf, p...)
	if len(c.buf) > 2*c.max {
		c.buf = append(c.buf[:0], c.buf[len(c.buf)-c.max:]...)
	}
	return len(p), nil
}

func (c *capped) result() ([]byte, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.buf
	if len(b) > c.max {
		b = b[len(b)-c.max:]
	}
	return append([]byte(nil), b...), hex.EncodeToString(c.h.Sum(nil))
}

// Run is RunCapped without the hash: what a precondition check needs.
func (r ExecRunner) Run(ctx context.Context, argv []string, timeout time.Duration) (int, []byte, bool, error) {
	exit, out, _, timedOut, err := r.RunCapped(ctx, argv, timeout)
	return exit, out, timedOut, err
}

// RunCapped keeps the last OutputMax bytes of output and the hash of all of it.
func (ExecRunner) RunCapped(ctx context.Context, argv []string, timeout time.Duration) (int, []byte, string, bool, error) {
	if len(argv) == 0 {
		return -1, nil, "", false, errors.New("empty argv")
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	out := newCapped(OutputMax)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = pipeWait
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LANG=C"} // built, never inherited
	if err := cmd.Start(); err != nil {
		return -1, nil, "", false, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	finish := func(err error, timedOut bool) (int, []byte, string, bool, error) {
		tail, sha := out.result()
		if timedOut {
			return -1, tail, sha, true, nil
		}
		return exitCode(err, cmd), tail, sha, false, nil
	}
	select {
	case err := <-done:
		return finish(err, false)
	case <-timer.C:
	case <-ctx.Done():
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
	}
	return finish(nil, true)
}

func exitCode(err error, cmd *exec.Cmd) int {
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee):
		return ee.ExitCode()
	case errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil:
		return cmd.ProcessState.ExitCode() // the command finished; a descendant still held the pipe
	}
	return -1
}
