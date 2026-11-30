//go:build !windows

package workerclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/execution"
	"github.com/steveyegge/gastown/internal/proxy"
	"github.com/steveyegge/gastown/internal/socket"
	"github.com/steveyegge/gastown/internal/sockproto"
)

// Tests for phase 1 of docs/design/exec-stream-reattach.md: the session owns
// the exec, so with a non-zero detach timeout a lost stream detaches the agent
// instead of ending it.

const reattachSession = "gt-demo-furiosa"

func withDetachTimeout(d time.Duration) func(*Config) {
	return func(c *Config) { c.DetachTimeout = d }
}

// provisionDetachable provisions the demo session on a worker with a detach
// timeout. Its checkpoint interval is long: the stock test backend's 2s
// interval equals the checkpointer's debounce, so its dead-man switch orphans
// an idle session after 8s, which these tests would race.
//
// The agents in these tests print continuously. A worker notices a closed
// connection at its next write, and only every execProbeInterval (30s) for an
// agent that writes nothing.
func provisionDetachable(t *testing.T, detach time.Duration, cfgMut ...func(*Config)) (string, *Service) {
	t.Helper()
	proxyURL, ca, _ := startProxy(t)
	addr, svc := startService(t, proxyURL, append([]func(*Config){withDetachTimeout(detach)}, cfgMut...)...)
	_, err := newBackendWith(t, addr, ca, "1h", "").Provision(context.Background(), polecatSpec())
	require.NoError(t, err)
	return addr, svc
}

// newBackendWith is newBackend with an explicit checkpoint interval and
// max_runtime.
func newBackendWith(t *testing.T, addr string, ca *proxy.CA, checkpoint, maxRuntime string) *socket.SocketBackend {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"address": addr, "tls": map[string]string{"mode": "none"}, "token": "t0k",
	})
	require.NoError(t, err)
	b, err := socket.New(&config.ExecutionConfig{
		Backend:       socket.BackendName,
		ExecMode:      config.ExecModeNative,
		CheckpointStr: checkpoint,
		MaxRuntimeStr: maxRuntime,
		Extensions:    map[string]json.RawMessage{socket.BackendName: raw},
	})
	require.NoError(t, err)
	b.Signer = &caSigner{ca: ca}
	b.OrchestratorID = "town-test"
	b.GTVersion = "test"
	return b
}

// sessionExec returns the session's exec, or nil.
func sessionExec(svc *Service) *agentExec {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if sess := svc.sessions[reattachSession]; sess != nil {
		return sess.exec
	}
	return nil
}

func execState(svc *Service, x *agentExec) string {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	return x.state
}

func pidAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// detachAgent starts argv on the session, drops the launcher's connection and
// waits for the worker to notice: the returned exec is detached (or exited).
func detachAgent(t *testing.T, addr string, svc *Service, argv []string) *agentExec {
	t.Helper()
	conn, _ := attachStream(t, addr, reattachSession, argv, nil)
	var x *agentExec
	require.Eventually(t, func() bool {
		x = sessionExec(svc)
		return x != nil && isClosed(x.startDone)
	}, 10*time.Second, 10*time.Millisecond, "the agent never started")
	require.True(t, x.started)
	require.NoError(t, conn.Close()) // the pane died
	require.Eventually(t, func() bool { return execState(svc, x) != execAttached },
		10*time.Second, 10*time.Millisecond, "the worker never noticed the dropped stream")
	return x
}

// attachDirect runs an attach against sess without a listener and returns what
// the launcher would see. It never touches testing.T, so it is safe from any
// goroutine.
func attachDirect(svc *Service, sess *session, argv []string) drainResult {
	launcher, wk := net.Pipe()
	defer launcher.Close()
	c := &connState{codec: sockproto.NewCodec(wk), nc: wk}
	go func() {
		_ = svc.streamExec(context.Background(), c, sess,
			&sockproto.Message{Session: sess.summary.Session, Argv: argv}, sess.worktree, "", "")
		_ = wk.Close()
	}()
	return <-drainStreamAsync(sockproto.NewCodec(launcher))
}

// TestDetach_AgentSurvivesAClosedConnection is the point of the phase: the
// stream's fault ends the stream, and the agent keeps running and producing.
func TestDetach_AgentSurvivesAClosedConnection(t *testing.T) {
	addr, svc := provisionDetachable(t, time.Minute)

	svc.mu.Lock()
	idleAtReady := svc.sessions[reattachSession].summary.IdleSince
	svc.mu.Unlock()
	assert.False(t, idleAtReady.IsZero(), "idle_since starts when the session becomes ready")

	conn, codec := attachStream(t, addr, reattachSession,
		[]string{"sh", "-c", "i=0; while :; do i=$((i+1)); echo tick $i; sleep 0.05; done"}, nil)
	_, _, err := sockproto.ReadFrame(codec.Reader())
	require.NoError(t, err)
	x := sessionExec(svc)
	require.NotNil(t, x)
	pid := x.cmd.Process.Pid

	svc.mu.Lock()
	sum := svc.sessions[reattachSession].summary
	svc.mu.Unlock()
	assert.Equal(t, execAttached, sum.Exec)
	assert.False(t, sum.ExecStartedAt.IsZero())
	assert.True(t, sum.IdleSince.IsZero(), "idle_since is cleared while a stream is attached")

	require.NoError(t, conn.Close())
	require.Eventually(t, func() bool { return execState(svc, x) == execDetached },
		10*time.Second, 10*time.Millisecond)

	// discover shows what the incident could not.
	sums := svc.filtered("", "")
	require.Len(t, sums, 1)
	assert.Equal(t, "ready", sums[0].State, "the session's own state is unchanged")
	assert.Equal(t, execDetached, sums[0].Exec)
	assert.False(t, sums[0].IdleSince.IsZero(), "idle_since is set when the last stream ends")

	// Same process, still producing.
	before := x.ring.produced()
	require.Eventually(t, func() bool { return x.ring.produced() > before+50 },
		10*time.Second, 20*time.Millisecond, "a detached agent must keep producing output")
	assert.True(t, pidAlive(pid), "the agent must survive the dropped stream")
	assert.Same(t, x, sessionExec(svc))
}

// TestDetach_OutputNeverBlocksWithNoReader: a detached agent that writes far
// more than the ring (and than any pipe) holds is never stalled by it.
func TestDetach_OutputNeverBlocksWithNoReader(t *testing.T) {
	addr, svc := provisionDetachable(t, time.Minute, func(c *Config) { c.ExecBuffer = 4096 })

	marker := filepath.Join(t.TempDir(), "wrote-it-all")
	x := detachAgent(t, addr, svc, []string{"sh", "-c",
		fmt.Sprintf("sleep 0.5; head -c 3000000 /dev/zero; : > %q; sleep 60", marker)})

	require.Eventually(t, func() bool { _, err := os.Stat(marker); return err == nil },
		20*time.Second, 20*time.Millisecond, "the agent blocked on output nobody was reading")
	// The marker says the agent has written it all; the pump may still be
	// draining the last of it from the pipe.
	require.Eventually(t, func() bool { return x.ring.produced() >= 3000000 },
		10*time.Second, 10*time.Millisecond, "every byte is counted")
	x.ring.mu.Lock()
	held := x.ring.size
	x.ring.mu.Unlock()
	assert.LessOrEqual(t, held, 4096, "the ring keeps only its bound")
	assert.Equal(t, execDetached, execState(svc, x))
}

// TestDetach_TimeoutEndsTheAgent: an exec nobody returns to is ended by its end
// routine — a graceful SIGTERM first — and the session stays ready.
func TestDetach_TimeoutEndsTheAgent(t *testing.T) {
	addr, svc := provisionDetachable(t, 400*time.Millisecond)

	marker := filepath.Join(t.TempDir(), "termed")
	conn, _ := attachStream(t, addr, reattachSession,
		[]string{"sh", "-c", fmt.Sprintf("trap ': > %s; exit 0' TERM; while :; do echo .; sleep 0.05; done", marker)}, nil)
	var x *agentExec
	require.Eventually(t, func() bool { x = sessionExec(svc); return x != nil && isClosed(x.startDone) },
		10*time.Second, 10*time.Millisecond)
	pid := x.cmd.Process.Pid
	time.Sleep(400 * time.Millisecond) // let the trap install
	require.NoError(t, conn.Close())

	require.Eventually(t, func() bool { return sessionExec(svc) == nil },
		15*time.Second, 20*time.Millisecond, "the detach timeout must end the agent and free the session")
	assert.Equal(t, execEnded, execState(svc, x))
	assert.False(t, pidAlive(pid), "the agent must be gone and reaped")
	_, err := os.Stat(marker)
	assert.NoError(t, err, "the end routine's first step is a graceful SIGTERM")

	svc.mu.Lock()
	sess := svc.sessions[reattachSession]
	svc.mu.Unlock()
	require.NotNil(t, sess, "the detach timeout ends the agent, not the session")
	assert.Equal(t, "ready", sess.summary.State)
	assert.Empty(t, sess.summary.Exec)

	// And the session takes a new agent.
	_, codec := attachStream(t, addr, reattachSession, []string{"echo", "again"}, nil)
	out, _, code := drainStream(t, codec)
	assert.Equal(t, 0, code)
	assert.Equal(t, "again\n", out)
}

// TestDetach_FreshAttachReplaces: a launcher that cannot name the detached
// agent gets a new one — and only after the old one has ended.
func TestDetach_FreshAttachReplaces(t *testing.T) {
	addr, svc := provisionDetachable(t, time.Minute)

	gone := filepath.Join(t.TempDir(), "old-agent-gone")
	old := detachAgent(t, addr, svc, []string{"sh", "-c",
		// Slow to die on purpose: the new agent must wait for it.
		fmt.Sprintf("trap 'sleep 0.5; : > %s; exit 0' TERM; while :; do echo .; sleep 0.05; done", gone)})
	oldPid := old.cmd.Process.Pid
	time.Sleep(400 * time.Millisecond) // let the trap install

	_, codec := attachStream(t, addr, reattachSession,
		[]string{"sh", "-c", fmt.Sprintf("if test -e %s; then echo OLD_GONE; else echo OLD_ALIVE; fi", gone)}, nil)
	out, errOut, code := drainStream(t, codec)
	require.Equal(t, 0, code, "stderr: %s", errOut)
	assert.Equal(t, "OLD_GONE\n", out, "the new agent must not start while the old one is still running")
	assert.Equal(t, execEnded, execState(svc, old))
	assert.False(t, pidAlive(oldPid))
}

// TestDetach_ExitWhileDetachedIsHeldThenReplaced: an agent that exits with no
// launcher keeps its code as an exited exec; a fresh attach drops it and
// starts a new agent.
func TestDetach_ExitWhileDetachedIsHeldThenReplaced(t *testing.T) {
	addr, svc := provisionDetachable(t, time.Minute)

	x := detachAgent(t, addr, svc, []string{"sh", "-c", "for i in 1 2 3 4 5 6 7 8; do echo .; sleep 0.1; done; exit 7"})
	require.Eventually(t, func() bool { return execState(svc, x) == execExited },
		10*time.Second, 20*time.Millisecond)
	assert.Same(t, x, sessionExec(svc), "an exited exec is kept, with its exit code, until delivered, replaced or timed out")
	sums := svc.filtered("", "")
	require.Len(t, sums, 1)
	assert.Equal(t, execExited, sums[0].Exec)

	_, codec := attachStream(t, addr, reattachSession, []string{"echo", "fresh"}, nil)
	out, _, code := drainStream(t, codec)
	assert.Equal(t, 0, code)
	assert.Equal(t, "fresh\n", out)
	assert.Equal(t, execEnded, execState(svc, x))
}

// TestDetach_AttachToAnAttachedAgentIsStillRefused: replace is for an agent
// nobody is attached to.
func TestDetach_AttachToAnAttachedAgentIsStillRefused(t *testing.T) {
	addr, svc := provisionDetachable(t, time.Minute)

	_, _ = attachStream(t, addr, reattachSession, []string{"sh", "-c", "while :; do sleep 0.05; done"}, nil)
	require.Eventually(t, func() bool { return sessionExec(svc) != nil }, 10*time.Second, 10*time.Millisecond)
	first := sessionExec(svc)

	_, second := attachStream(t, addr, reattachSession, []string{"true"}, nil)
	_, errOut, code := drainStream(t, second)
	assert.Equal(t, 125, code)
	assert.Contains(t, errOut, "already has an attached agent")
	assert.Same(t, first, sessionExec(svc))
	assert.Equal(t, execAttached, execState(svc, first))
}

// TestStop_ReapsADetachedAgentBeforeTheFinalCheckpoint: every way a session
// stops goes through the supervisor's StopWork, which ends and reaps the agent
// before the final checkpoint is taken and refuses attaches from then on.
func TestStop_ReapsADetachedAgentBeforeTheFinalCheckpoint(t *testing.T) {
	type env struct {
		addr string
		svc  *Service
		b    *socket.SocketBackend
		ep   execution.Endpoint
	}
	cases := []struct {
		name       string
		checkpoint string // interval; "1h" keeps the watchdog out of the way
		maxRuntime string
		stop       func(t *testing.T, e env)
	}{
		{name: "teardown", checkpoint: "1h", stop: func(t *testing.T, e env) {
			require.NoError(t, e.b.Teardown(context.Background(), e.ep))
		}},
		{name: "shutdown", checkpoint: "1h", stop: func(t *testing.T, e env) {
			nc := rawDial(t, e.addr)
			codec := sockproto.NewCodec(nc)
			require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeAuth, Token: "t0k"}))
			require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeHello, ID: "h", ProtoVersion: sockproto.ProtoVersion}))
			_, err := codec.Recv()
			require.NoError(t, err)
			require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeShutdown, ID: "s", Session: reattachSession}))
			resp, err := codec.Recv()
			require.NoError(t, err)
			require.Equal(t, sockproto.TypeShutdownComplete, resp.Type, "%s: %s", resp.Code, resp.Msg)
		}},
		{name: "shutdownAll", checkpoint: "1h", stop: func(t *testing.T, e env) { e.svc.shutdownAll() }},
		// The cap is checked on a checkpoint tick: the first one, at 4s.
		{name: "max_runtime", checkpoint: "4s", maxRuntime: "4s", stop: func(*testing.T, env) {}},
		// Dead-man window 4x the interval. The control plane goes away:
		// nothing reaches it through the session's relay from here on. (At
		// this interval no checkpoint would get through in any case: the
		// checkpointer's 2s debounce outlasts its 1s operation timeout.)
		{name: "dead-man", checkpoint: "1s", stop: func(t *testing.T, e env) {
			e.svc.mu.Lock()
			relay := e.svc.sessions[reattachSession].relay
			e.svc.mu.Unlock()
			require.NoError(t, relay.Close())
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proxyURL, ca, _ := startProxy(t)
			addr, svc := startService(t, proxyURL, withDetachTimeout(time.Minute))

			type observed struct {
				agentAlive bool
				attach     drainResult
			}
			seen := make(chan observed, 1)
			var agentPid atomic.Int64
			svc.stopWorkHook = func(string) {
				// The supervisor is about to take the final checkpoint.
				svc.mu.Lock()
				sess := svc.sessions[reattachSession]
				svc.mu.Unlock()
				seen <- observed{pidAlive(int(agentPid.Load())), attachDirect(svc, sess, []string{"true"})}
			}

			b := newBackendWith(t, addr, ca, tc.checkpoint, tc.maxRuntime)
			ep, err := b.Provision(context.Background(), polecatSpec())
			require.NoError(t, err)

			// A detached native agent that writes a tracked file continuously.
			x := detachAgent(t, addr, svc, []string{"sh", "-c", "while :; do echo x >> main.go; echo .; sleep 0.02; done"})
			agentPid.Store(int64(x.cmd.Process.Pid))
			require.True(t, pidAlive(x.cmd.Process.Pid))

			tc.stop(t, env{addr, svc, b, ep})

			select {
			case o := <-seen:
				assert.False(t, o.agentAlive, "the agent must be ended and reaped before the final checkpoint")
				require.NoError(t, o.attach.err)
				assert.Equal(t, 125, o.attach.code, "an attach during the final flush must be refused")
			case <-time.After(30 * time.Second):
				t.Fatal("the session never stopped")
			}
			assert.Equal(t, execEnded, execState(svc, x))
		})
	}
}

// TestExec_EndSweepsTheProcessGroupWhereTheLeaderIsHeld: where the worker can
// hold the agent's process unreaped, the end routine kills what the agent left
// behind in its process group — here a child that ignores SIGTERM and outlives
// it. (Before, such leftovers survived the agent.)
func TestExec_EndSweepsTheProcessGroupWhereTheLeaderIsHeld(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("the leader is not held on this platform")
	}
	addr, _ := provisionDetachable(t, 0)

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	_, codec := attachStream(t, addr, reattachSession, []string{"sh", "-c",
		fmt.Sprintf(`(trap "" TERM; exec sleep 300 >/dev/null 2>&1) & echo $! > %s; echo AGENT_DONE; exit 4`, pidFile)}, nil)
	out, _, code := drainStream(t, codec)
	assert.Equal(t, 4, code, "the real exit status survives the deferred reap")
	assert.Equal(t, "AGENT_DONE\n", out)

	raw, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	child, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !pidAlive(child) }, 10*time.Second, 20*time.Millisecond,
		"a process the agent left in its group must be killed when the exec ends")
}

// TestEnd_DoesNotWaitOnAStalledLauncher: with detach timeout 0 the ring makes
// the agent wait for its attached launcher. A launcher that has stopped
// reading holds its frame write for up to frameWriteTimeout, the pump stops
// draining the terminal, and an agent flooding a pty cannot finish exiting
// while its output sits unread. The end routine must free the pump, or it
// gives up before the agent can die and leaves an unreaped process behind a
// failure it then repeats forever.
func TestEnd_DoesNotWaitOnAStalledLauncher(t *testing.T) {
	// Not t.TempDir: a faulted stream can return while its detach is still
	// being persisted, and that late write must not fail the test's cleanup.
	stateDir, err := os.MkdirTemp("", "gt-stalled-launcher-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	svc, err := New(Config{
		WorkerID:   "test-worker",
		Token:      "t0k",
		StateDir:   filepath.Join(stateDir, "state"),
		ProxyURL:   "http://127.0.0.1:1", // never dialed
		ExecBuffer: 4096,
	})
	require.NoError(t, err)

	// The pump waits on the ring once it is full. After the stream has read a
	// chunk (readPos > 0) it is parked writing that chunk to the launcher, so
	// from then on the wait is permanent.
	backedUp := make(chan struct{})
	var backedUpOnce sync.Once
	svc.execHoldHook = func(readPos uint64) {
		if readPos > 0 {
			backedUpOnce.Do(func() { close(backedUp) })
		}
	}

	// A launcher that never reads: net.Pipe has no buffer, so the stream's
	// first frame write parks until its deadline.
	launcher, wk := net.Pipe()
	t.Cleanup(func() { _ = launcher.Close(); _ = wk.Close() })
	c := &connState{codec: sockproto.NewCodec(wk), nc: wk}
	sess := &session{}
	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		_ = svc.streamExec(context.Background(), c, sess,
			&sockproto.Message{Session: "s", Argv: []string{"sh", "-c", "while :; do echo 0123456789012345678901234567890123456789; done"},
				TTY: true, Cols: 80, Rows: 24}, t.TempDir(), "", "")
	}()
	// The stream uses the temporary directories until it returns, so wait for
	// it before they are removed.
	t.Cleanup(func() {
		_ = launcher.Close()
		_ = wk.Close()
		select {
		case <-streamDone:
		case <-time.After(30 * time.Second):
			t.Error("the exec stream never returned")
		}
	})
	select {
	case <-backedUp:
	case <-streamDone:
		t.Fatal("the exec stream returned before the output backed up")
	case <-time.After(30 * time.Second):
		t.Fatal("the agent's output never backed up behind the launcher")
	}
	svc.mu.Lock()
	x := sess.exec
	svc.mu.Unlock()
	require.NotNil(t, x)
	<-x.startDone
	pid := x.cmd.Process.Pid

	done := make(chan error, 1)
	go func() { done <- x.end() }()
	select {
	case err := <-done:
		require.NoError(t, err, "the end routine must not fail because a launcher has stalled")
	case <-time.After(execWaitDelay + ptyWaitGrace + 20*time.Second):
		t.Fatal("the end routine never returned")
	}
	assert.False(t, pidAlive(pid), "the agent must be gone and reaped")
}

// TestExec_OutputBeforeServeIsNotDropped: the agent's output pumps start
// before the launcher's stream begins copying. With detach timeout 0, output
// past the ring's size in that window must wait for the stream: dropping it
// makes the stream fall behind, which cancels the agent.
func TestExec_OutputBeforeServeIsNotDropped(t *testing.T) {
	svc, err := New(Config{
		WorkerID:   "test-worker",
		Token:      "t0k",
		StateDir:   filepath.Join(t.TempDir(), "state"),
		ProxyURL:   "http://127.0.0.1:1", // never dialed
		ExecBuffer: 4096,
	})
	require.NoError(t, err)
	held := make(chan struct{})
	var heldOnce sync.Once
	svc.execHoldHook = func(uint64) { heldOnce.Do(func() { close(held) }) }

	launcher, wk := net.Pipe()
	t.Cleanup(func() { _ = launcher.Close(); _ = wk.Close() })
	c := &connState{codec: sockproto.NewCodec(wk), nc: wk}
	x, err := svc.registerExec(c, &session{}, "s", "")
	require.NoError(t, err)
	st := x.stream
	require.NoError(t, x.start(c, &sockproto.Message{Session: "s", Argv: []string{"sh", "-c", "seq 1 20000"}},
		t.TempDir(), ""))
	t.Cleanup(func() { _ = x.end() })

	// serve is held back until the output has overrun the buffer: the pump is
	// waiting, or (were bytes being dropped) the agent has run to completion.
	select {
	case <-held:
	case <-x.drained:
	case <-time.After(30 * time.Second):
		t.Fatal("the agent's output never filled the buffer")
	}

	got := drainStreamAsync(sockproto.NewCodec(launcher))
	require.NoError(t, x.serve(context.Background(), c, st), "the agent must not be canceled")
	res := <-got
	require.NoError(t, res.err)
	assert.Equal(t, 0, res.code)
	var want strings.Builder
	for i := 1; i <= 20000; i++ {
		fmt.Fprintln(&want, i)
	}
	assert.Equal(t, want.Len(), len(res.stdout), "no output may be lost")
	assert.True(t, want.String() == res.stdout, "the output must arrive intact and in order")
}

// A negative detach timeout means what 0 means, everywhere.
func TestNew_NegativeDetachTimeoutIsZero(t *testing.T) {
	svc, err := New(Config{StateDir: filepath.Join(t.TempDir(), "state"), ProxyURL: "http://127.0.0.1:1",
		DetachTimeout: -time.Second})
	require.NoError(t, err)
	assert.Zero(t, svc.cfg.DetachTimeout)
}
