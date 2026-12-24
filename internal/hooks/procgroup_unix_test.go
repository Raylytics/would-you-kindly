//go:build unix

package hooks

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Ctrl-C while a hook runs must kill the hook's whole process group and
// come back as ErrInterrupted — with Setpgid the hook is no longer in
// the terminal's foreground group, so the signal has to be forwarded by
// wyk itself. The test interrupts its own process; NotifyContext inside
// shellRunner catches it, so the test binary survives.
//
// Two things the shell script makes checkable: it writes its child's
// pid, which doubles as the "handler is registered" marker (NotifyContext
// runs before cmd.Start, so once the file exists the SIGINT is safe to
// send), and after Dispatch returns that pid must be gone — WaitDelay
// alone would also bring Run back in ~2s, so timing cannot tell a killed
// group from an orphaned `sleep`.
func TestShellRunner_InterruptKillsGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	d := &Dispatcher{Config: Config{
		Command: `sleep 30 & echo $! > "$PIDFILE"; wait`,
		Timeout: 30 * time.Second,
	}}
	t.Setenv("PIDFILE", pidFile)

	type res struct {
		fired bool
		err   error
	}
	done := make(chan res, 1)
	go func() {
		_, fired, err := d.Dispatch(context.Background(), samplePayload())
		done <- res{fired, err}
	}()

	childPid := waitForPidFile(t, pidFile)
	start := time.Now()
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatalf("self-SIGINT: %v", err)
	}
	select {
	case r := <-done:
		if !r.fired || !errors.Is(r.err, ErrInterrupted) {
			t.Fatalf("fired=%v err=%v, want true, ErrInterrupted", r.fired, r.err)
		}
		if elapsed := time.Since(start); elapsed > waitDelayAfterCancel {
			t.Fatalf("took %s after SIGINT; a killed group returns well inside WaitDelay (%s)", elapsed, waitDelayAfterCancel)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Dispatch did not return after SIGINT")
	}
	assertProcessGone(t, childPid)
}

// The timeout path must kill the forked child too, not just sh.
//
// The 1.5s timeout runs inside Dispatch, so on a badly loaded runner sh
// could in principle be killed before it reaches the echo. That cannot
// be ruled out by any arrangement of goroutines (the deadline starts
// when Dispatch does); the long timeout makes it very unlikely, and if
// it does happen the run still proves ErrTimedOut and only the
// group-kill check is skipped, logged, rather than failing on a pid the
// script never wrote. The interrupt test above is the one that proves
// the group kill without that caveat (its timeout is 30s).
func TestShellRunner_TimeoutKillsChildProcess(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	const timeout = 1500 * time.Millisecond
	d := &Dispatcher{Config: Config{
		Command: `sleep 30 & echo $! > "$PIDFILE"; wait`,
		Timeout: timeout,
	}}
	t.Setenv("PIDFILE", pidFile)
	start := time.Now()
	_, fired, err := d.Dispatch(context.Background(), samplePayload())
	if !fired || !errors.Is(err, ErrTimedOut) {
		t.Fatalf("fired=%v err=%v, want true, ErrTimedOut", fired, err)
	}
	if elapsed := time.Since(start); elapsed > timeout+waitDelayAfterCancel {
		t.Fatalf("took %s; a killed group returns well inside the timeout plus WaitDelay", elapsed)
	}
	pid, ok := readPidFile(pidFile)
	if !ok {
		t.Logf("sh did not reach the echo before the %s timeout; group-kill check skipped this run", timeout)
		return
	}
	assertProcessGone(t, pid)
}

// A hook that answers and exits 0 has succeeded even if it left a child
// running with stdout still open (a notifier it backgrounded, say). Run
// reports exec.ErrWaitDelay for that, which Dispatch passed on as "run
// handoff hook: exec: WaitDelay expired before I/O complete": the ref was
// dropped and `wyk handoff` exited 3 for a mirror that existed
// (would-you-kindly-n81o).
func TestShellRunner_BackgroundChildIsNotAFailure(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv("PIDFILE", pidFile)
	d := &Dispatcher{Config: Config{
		Command: `cat >/dev/null; sleep 30 & echo $! > "$PIDFILE"; printf '{"ref":"X-1"}'`,
	}}
	start := time.Now()
	res, fired, err := d.Dispatch(context.Background(), samplePayload())
	if pid, ok := readPidFile(pidFile); ok {
		// The child is the hook's own business; the test just must not
		// leave a 30-second sleep behind.
		t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	}
	if err != nil || !fired {
		t.Fatalf("fired=%v err=%v, want a fired hook and no error", fired, err)
	}
	if res.Ref != "X-1" {
		t.Errorf("ref = %q, want the ref the hook printed before it exited", res.Ref)
	}
	if elapsed := time.Since(start); elapsed > waitDelayAfterCancel+5*time.Second {
		t.Errorf("took %s; the wait for a stray child's pipe is capped by WaitDelay", elapsed)
	}
}

// A hook that FAILS with a child still holding the pipe is still a
// failure: the success rule must not swallow a non-zero exit.
func TestShellRunner_BackgroundChildDoesNotHideFailure(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	t.Setenv("PIDFILE", pidFile)
	d := &Dispatcher{Config: Config{
		Command: `cat >/dev/null; sleep 30 & echo $! > "$PIDFILE"; echo nope >&2; exit 3`,
	}}
	_, _, err := d.Dispatch(context.Background(), samplePayload())
	if pid, ok := readPidFile(pidFile); ok {
		t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	}
	var xe *ExecError
	if !errors.As(err, &xe) || xe.ExitCode != 3 {
		t.Fatalf("err = %v, want the hook's own exit 3", err)
	}
}

// A signal that arrives after the hook has exited 0, while Run still
// waits out a stray child's pipe, reaches nothing: the hook is gone and
// its answer is complete. That is still a success. It used to come back
// as ErrInterrupted "(the hook and its children were killed)", which
// dropped the ref the same way the WaitDelay error had.
//
// The script writes sh's own pid last, so the test can wait until Run
// has reaped sh before it interrupts itself; a signal sent while sh is
// still running is the other case (TestShellRunner_InterruptKillsGroup).
func TestShellRunner_InterruptAfterHookExitKeepsResult(t *testing.T) {
	// shellRunner's NotifyContext catches the signal while Run waits.
	// This second registration only keeps the test binary alive should
	// the signal land after shellRunner has already returned.
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, os.Interrupt)
	defer signal.Stop(guard)

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	shPidFile := filepath.Join(dir, "sh.pid")
	t.Setenv("PIDFILE", pidFile)
	t.Setenv("SHPIDFILE", shPidFile)
	d := &Dispatcher{Config: Config{
		Command: `cat >/dev/null; sleep 30 & echo $! > "$PIDFILE"; echo $$ > "$SHPIDFILE"; printf '{"ref":"X-1"}'`,
	}}

	type res struct {
		ref   string
		fired bool
		err   error
	}
	done := make(chan res, 1)
	go func() {
		r, fired, err := d.Dispatch(context.Background(), samplePayload())
		done <- res{r.Ref, fired, err}
	}()

	shPid := waitForPidFile(t, shPidFile)
	if pid, ok := readPidFile(pidFile); ok {
		t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	}
	// Signal 0 fails once sh has exited and Run has reaped it.
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(shPid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatal("the hook's shell did not exit")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Let Run get from reaping sh to waiting on the pipes; that wait
	// lasts waitDelayAfterCancel, so this is well inside it.
	time.Sleep(100 * time.Millisecond)
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatalf("self-SIGINT: %v", err)
	}

	select {
	case r := <-done:
		if r.err != nil || !r.fired {
			t.Fatalf("fired=%v err=%v, want a fired hook and no error", r.fired, r.err)
		}
		if r.ref != "X-1" {
			t.Errorf("ref = %q, want the ref the hook printed before it exited", r.ref)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Dispatch did not return")
	}
}

// readPidFile parses the child pid the hook script wrote, if it did.
func readPidFile(path string) (int, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

func waitForPidFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if pid, ok := readPidFile(path); ok {
			return pid
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("hook never wrote its child pid to %s", path)
	return 0
}

// assertProcessGone polls briefly (the group was SIGKILLed; init reaps
// the orphan a moment later) and fails if the pid still answers signal 0.
func assertProcessGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL) // do not leave it behind on failure
	t.Fatalf("child %d survived: the process group was not killed", pid)
}
