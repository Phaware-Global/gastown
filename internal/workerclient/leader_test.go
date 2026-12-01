//go:build linux || darwin

package workerclient

import (
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAwaitExitUnreaped_ObservesTheExitAndLeavesTheZombie is the prototype's
// claim (design exec-stream-reattach §3.5, "Holding the leader"): the exit is
// observed, the pid stays allocated until os/exec reaps it, and the reap
// still reports the real status.
func TestAwaitExitUnreaped_ObservesTheExitAndLeavesTheZombie(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 3")
	require.NoError(t, cmd.Start())
	pid := cmd.Process.Pid

	require.NoError(t, awaitExitUnreaped(pid))
	assert.NoError(t, syscall.Kill(pid, 0), "the exited child must still hold its pid: nothing has reaped it")

	err := cmd.Wait()
	var ee *exec.ExitError
	require.ErrorAs(t, err, &ee)
	assert.Equal(t, 3, ee.ExitCode(), "os/exec must still reap the real exit status")
	assert.Equal(t, syscall.ESRCH, syscall.Kill(pid, 0), "after the reap the pid is released")
}

// A stopped child has not exited. (waitid with WNOWAIT reports it on darwin,
// which is why that platform uses a kqueue filter.)
func TestAwaitExitUnreaped_IgnoresAStoppedChild(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	require.NoError(t, cmd.Start())
	pid := cmd.Process.Pid
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	done := make(chan error, 1)
	go func() { done <- awaitExitUnreaped(pid) }()
	require.NoError(t, syscall.Kill(pid, syscall.SIGSTOP))
	select {
	case err := <-done:
		t.Fatalf("a stopped child was reported as exited (err=%v)", err)
	case <-time.After(500 * time.Millisecond):
	}
	require.NoError(t, syscall.Kill(pid, syscall.SIGKILL))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the exit was never observed")
	}
}

// An exit that happened before the wait began is still an exit.
func TestAwaitExitUnreaped_AlreadyExited(t *testing.T) {
	cmd := exec.Command("true")
	require.NoError(t, cmd.Start())
	pid := cmd.Process.Pid
	time.Sleep(300 * time.Millisecond)
	require.NoError(t, awaitExitUnreaped(pid))
	require.NoError(t, cmd.Wait())
}
