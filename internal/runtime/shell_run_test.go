package runtime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// shellRunTimeout bounds one shell command in the launch tests. On macOS a
// stub CLI has been seen to stall while it is being launched and never
// recover (#10107); without a per-command deadline that stalls the whole
// package until go test's -timeout instead of failing the one subtest.
const shellRunTimeout = 30 * time.Second

// shellRunWaitDelay bounds how long Wait may run after the deadline, so a
// process that survives the kill, or keeps the output pipe open, cannot
// block the test either.
const shellRunWaitDelay = 5 * time.Second

// runShellWithin runs `shell -c script` with env in its own process group and
// returns the combined output and Wait's error. If it has not finished
// within timeout, the whole process group is sent SIGKILL, so neither the
// shell nor a stub it started outlives the test, and timedOut is true.
func runShellWithin(timeout time.Duration, env []string, shell, script string) (out string, timedOut bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := exec.CommandContext(ctx, shell, "-c", script)
	c.Env = env
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error {
		// Cancel only runs before Wait reaps the shell, so its pid, the
		// group's id, cannot have been reused yet.
		err := killProcessGroup(c.Process.Pid)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		if err != nil {
			// Some sandboxes' seccomp filters refuse a signal to a
			// process group; kill the shell itself instead.
			return c.Process.Kill()
		}
		return nil
	}
	c.WaitDelay = shellRunWaitDelay
	b, err := c.CombinedOutput()
	return string(b), errors.Is(ctx.Err(), context.DeadlineExceeded), err
}

// killProcessGroup sends SIGKILL to every process in the group pgid leads.
func killProcessGroup(pgid int) error {
	return syscall.Kill(-pgid, syscall.SIGKILL)
}

// runShell runs `shell -c script` with env under shellRunTimeout and returns
// the combined output and Wait's error. A command that does not finish in
// time fails t with the output it wrote so far.
func runShell(t *testing.T, env []string, shell, script string) (string, error) {
	t.Helper()
	out, timedOut, err := runShellWithin(shellRunTimeout, env, shell, script)
	if timedOut {
		t.Fatalf("%s -c did not finish within %s and was killed (%v). Output so far:\n%s", shell, shellRunTimeout, err, out)
	}
	return out, err
}

// runShellExitCode is runShell for a test that checks the exit code: it
// returns the combined output and the exit status, and fails t if the
// command could not be run at all.
func runShellExitCode(t *testing.T, env []string, shell, script string) (string, int) {
	t.Helper()
	out, err := runShell(t, env, shell, script)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return out, exitErr.ExitCode()
	}
	require.NoError(t, err, out)
	return out, 0
}

func TestRunShellWithin_ReturnsOutput(t *testing.T) {
	t.Parallel()
	out, timedOut, err := runShellWithin(shellRunTimeout, nil, "/bin/sh", "echo hello")
	require.NoError(t, err)
	require.False(t, timedOut)
	require.Equal(t, "hello\n", out)
}

// A command that hangs is killed at the deadline together with a child it
// put in the background, and the output it wrote before hanging is kept.
func TestRunShellWithin_KillsProcessGroupAtDeadline(t *testing.T) {
	t.Parallel()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	script := "sleep 60 & echo $! > " + shellQuote(pidFile) + "; echo STARTED; sleep 60"
	const timeout = 500 * time.Millisecond
	start := time.Now()
	out, timedOut, err := runShellWithin(timeout, nil, "/bin/sh", script)
	elapsed := time.Since(start)
	require.True(t, timedOut)
	require.Error(t, err)
	require.Contains(t, out, "STARTED")
	require.Less(t, elapsed, timeout+shellRunWaitDelay+2*time.Second)

	data, readErr := os.ReadFile(pidFile)
	require.NoError(t, readErr)
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, convErr)
	if err := groupKillRefused(t); err != nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Skipf("this host refuses a signal to a process group (%v), so only the shell itself is killed", err)
	}
	require.Eventually(t, func() bool { return !processRunning(pid) }, 5*time.Second, 20*time.Millisecond,
		"background child %d outlived the deadline", pid)
}

func TestRunShellExitCode(t *testing.T) {
	t.Parallel()
	out, code := runShellExitCode(t, nil, "/bin/sh", "echo partial; exit 3")
	require.Equal(t, 3, code)
	require.Equal(t, "partial\n", out)

	out, code = runShellExitCode(t, nil, "/bin/sh", "echo ok")
	require.Equal(t, 0, code)
	require.Equal(t, "ok\n", out)
}

// groupKillRefused starts a process in its own group and returns the error
// if this host refuses killProcessGroup for it, or nil if the kill works.
func groupKillRefused(t *testing.T) error {
	t.Helper()
	c := exec.Command("sleep", "60")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, c.Start())
	err := killProcessGroup(c.Process.Pid)
	if err != nil {
		_ = c.Process.Kill()
	}
	_ = c.Wait()
	return err
}

// processRunning reports whether pid is a live process. A killed child
// whose parent died is a zombie until something reaps it, which a
// container's init may never do, so a zombie counts as not running.
func processRunning(pid int) bool {
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return false
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false // ps exits non-zero when no such process
	}
	stat := strings.TrimSpace(string(out))
	return stat != "" && !strings.HasPrefix(stat, "Z")
}
