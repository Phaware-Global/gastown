//go:build !windows

package workerclient

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/execution"
	"github.com/steveyegge/gastown/internal/proxy"
	"github.com/steveyegge/gastown/internal/socket"
	"github.com/steveyegge/gastown/internal/sockproto"
	"github.com/steveyegge/gastown/internal/worker"
)

// Container-mode tests for phase 1 of docs/design/exec-stream-reattach.md,
// against a docker stand-in: the container is addressed by the ID docker
// printed, its end routine runs as queued `docker exec` commands whose outcome
// needs positive evidence, and a stale container is removed before bring-up
// touches the worktree.

// fakeDockerOnPath puts a docker stand-in first on PATH and returns its
// directory. It logs each invocation (one line, space-joined argv) to
// docker.log and is steered by files in that directory:
//
//   - fail: one pattern per line; an invocation whose argv contains one exits 1.
//   - badnonce: the in-container kill prints the wrong nonce.
//   - ignoreterm: the agent outlives kill -TERM -1 (it is still shutting down).
//   - sentinel: a path; each `rm` appends to rm.seen whether it existed.
//   - hold: a pattern; the first invocation after a `run` whose argv contains
//     it renames the file to held and blocks until a file named release exists.
//
// `run` prints a fresh container ID (cid1, cid2, ...). The agent's `docker
// exec -i` client prints AGENT_UP ten times a second; the in-container
// `kill -<SIG> -1` is NEVER executed — the stand-in kills that one client
// instead, as the real command would end the agent, and echoes the nonce.
func fakeDockerOnPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
d="` + dir + `"
all="$*"
printf '%s\n' "$all" >> "$d/docker.log"
if [ -f "$d/hold" ] && grep -q '^run ' "$d/docker.log"; then
  case "$all" in *"$(cat "$d/hold")"*)
    if mv "$d/hold" "$d/held" 2>/dev/null; then
      while [ -d "$d" ] && [ ! -f "$d/release" ]; do sleep 0.05; done
    fi ;;
  esac
fi
if [ -f "$d/fail" ]; then
  while IFS= read -r pat; do
    case "$all" in *"$pat"*) echo "forced failure" >&2; exit 1 ;; esac
  done < "$d/fail"
fi
case "$all" in
  *"command -v gt"*) echo "/opt/gt/gt"; echo "/opt/gt/bd"; exit 0 ;;
  *"kill -TERM -1"*|*"kill -KILL -1"*)
    keep=""
    case "$all" in *"kill -TERM -1"*) if [ -f "$d/ignoreterm" ]; then keep=1; fi ;; esac
    if [ -z "$keep" ] && [ -f "$d/agent.pid" ]; then kill -KILL "$(cat "$d/agent.pid")" 2>/dev/null; fi
    if [ -f "$d/badnonce" ]; then echo "not-the-nonce"; exit 0; fi
    echo "${all##*echo }"; exit 0 ;;
esac
case "$1" in
  run)
    n=$(cat "$d/count" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$d/count"
    echo "cid$n" ;;
  rm)
    if [ -f "$d/sentinel" ]; then
      if [ -e "$(cat "$d/sentinel")" ]; then echo present >> "$d/rm.seen"; else echo absent >> "$d/rm.seen"; fi
    fi ;;
  inspect) echo true ;;
  exec)
    case "$all" in *"-i -w /work"*)
      echo $$ > "$d/agent.pid"
      while :; do echo AGENT_UP; sleep 0.1; done ;;
    esac ;;
esac
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

func fakeDockerLog(t *testing.T, dir string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "docker.log"))
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// indexOf returns the index of the first log line containing sub, or -1.
func indexOf(lines []string, sub string) int {
	for i, l := range lines {
		if strings.Contains(l, sub) {
			return i
		}
	}
	return -1
}

func containerMode(c *Config) {
	c.ExecModes = []string{"native", "container"}
	c.MaxSessions = 3
}

func newContainerBackend(t *testing.T, addr string, ca *proxy.CA) *socket.SocketBackend {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"address": addr, "tls": map[string]string{"mode": "none"}, "token": "t0k",
	})
	require.NoError(t, err)
	b, err := socket.New(&config.ExecutionConfig{
		Backend:       socket.BackendName,
		ExecMode:      config.ExecModeContainer,
		Image:         "registry.example.com/dev:latest",
		CheckpointStr: "1h",
		Extensions:    map[string]json.RawMessage{socket.BackendName: raw},
	})
	require.NoError(t, err)
	b.Signer = &caSigner{ca: ca}
	b.OrchestratorID = "town-test"
	b.GTVersion = "test"
	return b
}

// addRigRepo gives the test proxy a second rig to clone.
func addRigRepo(t *testing.T, townRoot, rig string) {
	t.Helper()
	rigRepo := filepath.Join(townRoot, rig, ".repo.git")
	require.NoError(t, os.MkdirAll(filepath.Dir(rigRepo), 0755))
	git(t, townRoot, "init", "--bare", rigRepo)
	seed := t.TempDir()
	git(t, seed, "clone", rigRepo, filepath.Join(seed, "wt"))
	wt := filepath.Join(seed, "wt")
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v1\n"), 0644))
	git(t, wt, "add", "main.go")
	git(t, wt, "commit", "-m", "initial")
	git(t, wt, "push", "origin", "HEAD")
}

// TestSessionOpen_RefusesAContainerNameHeldByALiveSession: rig "a-b" with
// polecat "c" and rig "a" with polecat "b-c" are different sessions with ONE
// container name. The second must be refused, and the first one's container
// left alone.
func TestSessionOpen_RefusesAContainerNameHeldByALiveSession(t *testing.T) {
	dockerDir := fakeDockerOnPath(t)
	proxyURL, _, _ := startProxy(t)
	addr, svc := startService(t, proxyURL, containerMode)

	closed := make(chan struct{})
	close(closed)
	svc.mu.Lock()
	svc.sessions["gt-a-b-c"] = &session{
		summary:       sockproto.SessionSummary{Session: "gt-a-b-c", Rig: "a-b", Polecat: "c", State: "ready"},
		containerName: worker.WorkContainerName("a-b", "c"),
		done:          closed,
		buildDone:     closed,
	}
	svc.mu.Unlock()

	nc := rawDial(t, addr)
	codec := sockproto.NewCodec(nc)
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeAuth, Token: "t0k"}))
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeHello, ID: "h", ProtoVersion: sockproto.ProtoVersion}))
	_, err := codec.Recv()
	require.NoError(t, err)
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeSessionOpen, ID: "o",
		Session: "gt-a_b-c", Rig: "a", Polecat: "b-c", ExecMode: "container", Image: "img"}))
	resp, err := codec.Recv()
	require.NoError(t, err)
	require.Equal(t, sockproto.TypeSessionError, resp.Type)
	assert.Equal(t, "container_name", resp.Code, resp.Msg)

	assert.Empty(t, fakeDockerLog(t, dockerDir), "nothing may be run against the live session's container")
	svc.mu.Lock()
	_, opened := svc.sessions["gt-a_b-c"]
	svc.mu.Unlock()
	assert.False(t, opened)

	// A native session under the same pair of names has no container to
	// collide with.
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeSessionOpen, ID: "o2",
		Session: "gt-a_b-c", Rig: "a", Polecat: "b-c", ExecMode: "native"}))
	resp, err = codec.Recv()
	require.NoError(t, err)
	assert.Equal(t, sockproto.TypeCSR, resp.Type, "%s: %s", resp.Code, resp.Msg)
}

// TestBringUp_RemovesAStaleContainerBeforeTheWorktree: whatever holds the
// polecat's container name when a session is brought up is stale — here the
// stopped container of an orphan whose different rig/polecat pair maps to the
// same name — and it is removed while the old worktree is still in place.
func TestBringUp_RemovesAStaleContainerBeforeTheWorktree(t *testing.T) {
	dockerDir := fakeDockerOnPath(t)
	proxyURL, ca, townRoot := startProxy(t)
	addRigRepo(t, townRoot, "a-b")
	addr, svc := startService(t, proxyURL, containerMode)

	svc.mu.Lock()
	svc.orphans["gt-a_b-c"] = orphan{
		SessionSummary: sockproto.SessionSummary{Session: "gt-a_b-c", Rig: "a", Polecat: "b-c", State: "orphaned"},
		ContainerID:    "oldcid",
	}
	svc.mu.Unlock()

	// The previous session's worktree, which the stale container has mounted:
	// a clone with nothing unsaved, so the bringup may replace it.
	worktree := filepath.Join(svc.cfg.StateDir, "worktrees", "a-b", "c")
	git(t, townRoot, "clone", "-q", filepath.Join(townRoot, "a-b", ".repo.git"), worktree)
	sentinel := filepath.Join(worktree, ".git", "left-by-the-previous-session")
	require.NoError(t, os.WriteFile(sentinel, []byte("x"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(dockerDir, "sentinel"), []byte(sentinel), 0644))

	b := newContainerBackend(t, addr, ca)
	_, err := b.Provision(context.Background(), execution.PolecatSpec{Rig: "a-b", Polecat: "c", Session: "gt-a-b-c"})
	require.NoError(t, err)

	calls := fakeDockerLog(t, dockerDir)
	rm := indexOf(calls, "rm -f gt-work-a-b-c")
	run := indexOf(calls, "run -d --name gt-work-a-b-c")
	require.GreaterOrEqual(t, rm, 0, "the stale container must be removed: %v", calls)
	require.Greater(t, run, rm, "and before the new one is started: %v", calls)
	seen, err := os.ReadFile(filepath.Join(dockerDir, "rm.seen"))
	require.NoError(t, err)
	assert.Equal(t, "present", strings.Split(strings.TrimSpace(string(seen)), "\n")[0],
		"the removal must run before bring-up touches the worktree")
	_, err = os.Stat(sentinel)
	assert.True(t, os.IsNotExist(err), "bring-up then replaces the worktree")

	svc.mu.Lock()
	sess := svc.sessions["gt-a-b-c"]
	svc.mu.Unlock()
	require.NotNil(t, sess)
	assert.Equal(t, "cid1", sess.workEnv.ContainerID(), "the session records the ID docker printed")
}

// TestBringUp_AbortsWithTheWorktreeUntouchedWhenStaleRemovalFails: a stale
// container that cannot be removed may still be running with the worktree
// mounted, so nothing replaces that worktree.
func TestBringUp_AbortsWithTheWorktreeUntouchedWhenStaleRemovalFails(t *testing.T) {
	dockerDir := fakeDockerOnPath(t)
	proxyURL, ca, _ := startProxy(t)
	addr, svc := startService(t, proxyURL, containerMode)

	worktree := filepath.Join(svc.cfg.StateDir, "worktrees", "demo", "furiosa")
	sentinel := filepath.Join(worktree, "left-by-the-previous-session")
	require.NoError(t, os.MkdirAll(worktree, 0755))
	require.NoError(t, os.WriteFile(sentinel, []byte("x"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(dockerDir, "fail"), []byte("rm -f gt-work-demo-furiosa\n"), 0644))

	b := newContainerBackend(t, addr, ca)
	_, err := b.Provision(context.Background(), polecatSpec())
	require.Error(t, err)

	_, statErr := os.Stat(sentinel)
	assert.NoError(t, statErr, "the worktree must be left exactly as it was")
	assert.Equal(t, -1, indexOf(fakeDockerLog(t, dockerDir), "run -d"), "no container may be started")
	svc.mu.Lock()
	_, live := svc.sessions[reattachSession]
	svc.mu.Unlock()
	assert.False(t, live, "the failed bring-up must not leave a session")
}

// provisionContainer provisions the demo session in container mode against
// the docker stand-in and attaches an agent to it.
func provisionContainer(t *testing.T, dockerDir string, cfgMut ...func(*Config)) (string, *Service, *socket.SocketBackend, execution.Endpoint) {
	t.Helper()
	proxyURL, ca, _ := startProxy(t)
	addr, svc := startService(t, proxyURL, append([]func(*Config){containerMode}, cfgMut...)...)
	b := newContainerBackend(t, addr, ca)
	ep, err := b.Provision(context.Background(), polecatSpec())
	require.NoError(t, err)
	return addr, svc, b, ep
}

// TestContainerExec_EndRoutineAddressesTheContainerByID drives a container
// session's whole life and reads back what was asked of docker: signals and
// the end routine's kills go to the container ID through the exec's queue, the
// kills carry a nonce, and the container is stopped and removed by ID.
func TestContainerExec_EndRoutineAddressesTheContainerByID(t *testing.T) {
	dockerDir := fakeDockerOnPath(t)
	addr, svc, b, ep := provisionContainer(t, dockerDir)

	conn, codec := attachStream(t, addr, reattachSession, []string{"agent"}, nil)
	ft, payload, err := sockproto.ReadFrame(codec.Reader())
	require.NoError(t, err)
	require.Equal(t, sockproto.FrameStdout, ft)
	require.True(t, strings.HasPrefix(string(payload), "AGENT_UP\n"), "%q", payload)
	x := sessionExec(svc)
	require.NotNil(t, x)
	assert.Equal(t, "cid1", x.container)

	require.NoError(t, sockproto.WriteFrame(conn, sockproto.FrameSignal, []byte("SIGINT")))
	require.Eventually(t, func() bool {
		return indexOf(fakeDockerLog(t, dockerDir), "kill --signal SIGINT -- cid1") >= 0
	}, 10*time.Second, 20*time.Millisecond, "a signal frame is delivered to the container by ID")

	require.NoError(t, b.Teardown(context.Background(), ep))

	calls := fakeDockerLog(t, dockerDir)
	term := indexOf(calls, "exec -u 0 cid1 /bin/sh -c kill -TERM -1; echo ")
	kill := indexOf(calls, "exec -u 0 cid1 /bin/sh -c kill -KILL -1; echo ")
	stop := indexOf(calls, "stop -t 30 cid1")
	rm := indexOf(calls, "rm -f cid1")
	require.GreaterOrEqual(t, term, 0, "%v", calls)
	assert.Greater(t, kill, term, "TERM step, then the kill step: %v", calls)
	assert.Greater(t, stop, kill, "the container is stopped only after the exec has ended: %v", calls)
	assert.Greater(t, rm, stop, "%v", calls)
	nonce := func(line string) string { return line[strings.LastIndex(line, "echo ")+len("echo "):] }
	assert.Len(t, nonce(calls[term]), 32)
	assert.NotEqual(t, nonce(calls[term]), nonce(calls[kill]), "each command has a fresh nonce")
	// The name is used to clear a leftover before the container exists, and to
	// create it. After that, nothing that signals, stops or removes may use it.
	for _, c := range calls[indexOf(calls, "run -d")+1:] {
		if strings.HasPrefix(c, "stop ") || strings.HasPrefix(c, "rm ") || strings.HasPrefix(c, "kill ") || strings.Contains(c, "kill -") {
			assert.NotContains(t, c, "gt-work-demo-furiosa", "the container's reusable name must not address it once it is running")
		}
	}
	assert.Equal(t, execEnded, execState(svc, x))
}

// TestContainerExec_UnknownOutcomeStopsTheSession: a kill whose output does not
// carry its nonce proves nothing about what ran. The worker does not reason
// about what may still land: the session is stopped, its container stopped by
// ID, and the orphan record keeps that ID for the teardown.
func TestContainerExec_UnknownOutcomeStopsTheSession(t *testing.T) {
	dockerDir := fakeDockerOnPath(t)
	addr, svc, b, ep := provisionContainer(t, dockerDir, withDetachTimeout(300*time.Millisecond))
	require.NoError(t, os.WriteFile(filepath.Join(dockerDir, "badnonce"), nil, 0644))

	conn, codec := attachStream(t, addr, reattachSession, []string{"agent"}, nil)
	_, _, err := sockproto.ReadFrame(codec.Reader())
	require.NoError(t, err)
	x := sessionExec(svc)
	require.NotNil(t, x)
	require.NoError(t, conn.Close())

	// The worker notices at its next output write; then the detach timeout
	// runs the end routine, whose first command comes back without its nonce.
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		o, orphaned := svc.orphans[reattachSession]
		return orphaned && len(svc.sessions) == 0 && o.ContainerID == "cid1"
	}, 30*time.Second, 50*time.Millisecond, "a failed end routine must stop the session")

	calls := fakeDockerLog(t, dockerDir)
	assert.GreaterOrEqual(t, indexOf(calls, "stop -t 30 cid1"), 0, "the container is stopped by ID: %v", calls)
	assert.Equal(t, -1, indexOf(calls, "kill -KILL -1"), "nothing is retried or continued after an unknown outcome: %v", calls)
	assert.NotEqual(t, execEnded, execState(svc, x), "the exec never reached ended")

	// Orphan teardown removes THAT container, by the ID the record kept.
	require.NoError(t, b.Teardown(context.Background(), ep))
	calls = fakeDockerLog(t, dockerDir)
	assert.Equal(t, "rm -f cid1", calls[len(calls)-1])
}

// TestContainerExec_DroppedStreamStillTermsTheAgent: with detach timeout 0 a
// dropped stream kills the docker exec CLIENT, which says nothing about the
// agent inside the container. The exec's end routine must not read the dead
// client as "the agent exited": the agent gets its SIGTERM and the grace
// before the kill, and the session is free for the next attach only after.
func TestContainerExec_DroppedStreamStillTermsTheAgent(t *testing.T) {
	dockerDir := fakeDockerOnPath(t)
	addr, svc, _, _ := provisionContainer(t, dockerDir)

	conn, codec := attachStream(t, addr, reattachSession, []string{"agent"}, nil)
	_, _, err := sockproto.ReadFrame(codec.Reader())
	require.NoError(t, err)
	x := sessionExec(svc)
	require.NotNil(t, x)
	require.NoError(t, conn.Close())

	logged := func(sub string) func() bool {
		return func() bool { return indexOf(fakeDockerLog(t, dockerDir), sub) >= 0 }
	}
	require.Eventually(t, logged("kill -TERM -1"), 10*time.Second, 20*time.Millisecond,
		"the in-container agent must be told to stop")
	termAt := time.Now()
	assert.Same(t, x, sessionExec(svc), "the exec is not released while its agent may still be running")
	require.Eventually(t, logged("kill -KILL -1"), execWaitDelay+10*time.Second, 50*time.Millisecond)
	assert.GreaterOrEqual(t, time.Since(termAt), execWaitDelay-time.Second, "the agent gets its grace before the kill")
	require.Eventually(t, func() bool { return sessionExec(svc) == nil }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, -1, indexOf(fakeDockerLog(t, dockerDir), "stop -t 30"), "ending the agent leaves the container running")
}

// TestContainerKill_InspectHasItsOwnDeadline: when the in-container kill hangs
// to its deadline, docker may still be able to say that the container is not
// running — which is positive evidence that there is nothing to kill. The
// question must not be asked on the deadline the hung command already spent.
func TestContainerKill_InspectHasItsOwnDeadline(t *testing.T) {
	prev := containerCmdTimeout
	containerCmdTimeout = 2 * time.Second
	t.Cleanup(func() { containerCmdTimeout = prev })

	dir := t.TempDir()
	script := `#!/bin/sh
case "$1" in
  exec) exec sleep 30 ;;
  inspect) echo ` + "`cat " + dir + "/running`" + ` ;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	x := &agentExec{container: "cid1"}

	require.NoError(t, os.WriteFile(filepath.Join(dir, "running"), []byte("false\n"), 0644))
	assert.NoError(t, x.containerKill("KILL"), "a container docker reports as not running has nothing to kill")

	// Still running: a command that timed out is an unknown outcome.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "running"), []byte("true\n"), 0644))
	assert.Error(t, x.containerKill("KILL"))
}

// TestContainerExec_StreamFaultDuringEndKeepsTheGrace: once the end routine
// has sent its TERM, a stream that then faults (the launcher went away, or
// fell behind the output) must not cancel the exec. Cancelling kills the
// docker exec client, the routine would read that as the agent's exit, and
// kill -KILL -1 would land on an agent that is still shutting down.
func TestContainerExec_StreamFaultDuringEndKeepsTheGrace(t *testing.T) {
	dockerDir := fakeDockerOnPath(t)
	addr, _, b, ep := provisionContainer(t, dockerDir)
	require.NoError(t, os.WriteFile(filepath.Join(dockerDir, "ignoreterm"), nil, 0644))

	conn, codec := attachStream(t, addr, reattachSession, []string{"agent"}, nil)
	_, _, err := sockproto.ReadFrame(codec.Reader())
	require.NoError(t, err)
	logged := func(sub string) bool { return indexOf(fakeDockerLog(t, dockerDir), sub) >= 0 }

	torn := make(chan error, 1)
	go func() { torn <- b.Teardown(context.Background(), ep) }()
	require.Eventually(t, func() bool { return logged("kill -TERM -1") }, 10*time.Second, 20*time.Millisecond)
	termAt := time.Now()

	require.NoError(t, conn.Close()) // the stream faults at the agent's next output
	raw, err := os.ReadFile(filepath.Join(dockerDir, "agent.pid"))
	require.NoError(t, err)
	client, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	require.NoError(t, err)
	time.Sleep(3 * time.Second)
	assert.False(t, logged("kill -KILL -1"), "the kill step must wait out the grace")
	assert.True(t, pidAlive(client), "the docker exec client must be left to the end routine")

	select {
	case err := <-torn:
		require.NoError(t, err)
	case <-time.After(execWaitDelay + 30*time.Second):
		t.Fatal("teardown never finished")
	}
	assert.True(t, logged("kill -KILL -1"))
	assert.GreaterOrEqual(t, time.Since(termAt), execWaitDelay-time.Second)
}

// TestContainerExec_CancelledClientIsNotTheAgentsExit: the grace does not
// depend on who killed the docker exec client, or when. A stream fault can
// cancel the exec in the instant before its end routine starts — the launcher
// is killed and the session torn down together — and the client then dies
// DURING the grace. Only a client that returned by itself reports the agent's
// exit; a cancelled one must not end the wait.
func TestContainerExec_CancelledClientIsNotTheAgentsExit(t *testing.T) {
	dockerDir := fakeDockerOnPath(t)
	addr, svc, _, _ := provisionContainer(t, dockerDir)
	require.NoError(t, os.WriteFile(filepath.Join(dockerDir, "ignoreterm"), nil, 0644))

	_, codec := attachStream(t, addr, reattachSession, []string{"agent"}, nil)
	_, _, err := sockproto.ReadFrame(codec.Reader())
	require.NoError(t, err)
	x := sessionExec(svc)
	require.NotNil(t, x)

	// What a faulting stream does with detach timeout 0, then the end routine
	// at once: the client is cancelled but has not been seen to exit yet.
	x.cancel()
	started := time.Now()
	require.NoError(t, x.end())
	assert.GreaterOrEqual(t, time.Since(started), execWaitDelay,
		"the in-container agent must get its whole grace before kill -KILL -1")

	calls := fakeDockerLog(t, dockerDir)
	term := indexOf(calls, "kill -TERM -1")
	require.GreaterOrEqual(t, term, 0, "%v", calls)
	assert.Greater(t, indexOf(calls, "kill -KILL -1"), term, "%v", calls)
}
