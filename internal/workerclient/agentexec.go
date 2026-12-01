package workerclient

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/steveyegge/gastown/internal/sockproto"
	"github.com/steveyegge/gastown/internal/worker"
)

// Exec states (design exec-stream-reattach §3.1). ended is terminal: the end
// routine has finished and the exec is no longer the session's.
const (
	execAttached = "attached"
	execDetached = "detached"
	execExited   = "exited"
	execEnded    = "ended"
)

// containerCmdTimeout bounds one docker command of an exec's queue. A var so
// tests can drive the unknown-outcome path without waiting.
var containerCmdTimeout = 30 * time.Second

// signalQueueCap is how many signal frames may wait behind a docker command
// that is in flight; one that arrives beyond it is dropped and logged.
const signalQueueCap = 8

// errExecNotCurrent reports an end routine dropped by the currency check: the
// session left s.sessions, or the exec is no longer the session's exec.
var errExecNotCurrent = errors.New("exec is no longer the session's exec")

// agentExec is one agent process of a session: the command, its pty or pipes,
// its output ring and, once it has exited, its exit code. It belongs to the
// session, not to a connection: a stream (serve) only copies ring contents to
// frames and forwards input, and a stream fault ends the stream, never — with
// a non-zero detach timeout — the agent.
//
// Ownership (§3.5): signals and kills reach only this exec's target (its
// process group while that is safe, its container by ID), are dropped when the
// exec is not current, and a session starts a new agent only when it has no
// exec or its exec has ended. The end routine (end) is the only code that
// kills an agent, with one exception: with detach timeout 0 a dropped stream
// cancels ctx, as the code did before the exec outlived the stream.
type agentExec struct {
	s         *Service
	sess      *session
	name      string // session id, for logs
	container string // work container ID; "" in native mode

	ring   *outRing
	ctx    context.Context
	cancel context.CancelFunc

	// Written by start; stable once startDone is closed.
	started   bool
	cmd       *exec.Cmd
	tty       *ptySession
	stdin     io.WriteCloser
	outFiles  []*os.File // pipe-mode read ends
	detach    *detachFilter
	startDone chan struct{}

	leaderExited chan struct{} // the agent's own process (container: the docker exec client) has exited
	drained      chan struct{} // its output is in the ring and the ring is closed

	// Guarded by s.mu.
	state    string
	stream   *execStream // nil when no launcher is attached
	ending   bool        // the end routine was requested: no more signal frames
	timer    *time.Timer // detach timeout
	exitCode int

	// sigMu orders process-group signals against the reap. reaped is set
	// before the reap when the leader is held, and once Wait has returned
	// when it is not; after that only the leader's own handle may be used.
	sigMu  sync.Mutex
	held   bool
	reaped bool

	stdinOnce sync.Once
	endOnce   sync.Once
	endErr    error

	// Container mode: every docker command for this exec — signal deliveries
	// and the end routine's own steps — runs on one goroutine, in order, so a
	// hung docker daemon holds at most one client per exec and ended implies
	// that no command for this exec is in flight.
	sigq      chan syscall.Signal
	endReq    chan struct{}
	queueDone chan struct{}
}

// execStream is one launcher connection's attachment to an exec.
type execStream struct{ c *connState }

func (s *Service) newExec(sess *session, name, container string) *agentExec {
	ctx, cancel := context.WithCancel(context.Background())
	ring := newOutRing(s.cfg.ExecBuffer, s.cfg.DetachTimeout == 0)
	ring.onHold = s.execHoldHook
	return &agentExec{
		s: s, sess: sess, name: name, container: container,
		ring: ring,
		ctx:  ctx, cancel: cancel,
		startDone:    make(chan struct{}),
		leaderExited: make(chan struct{}),
		drained:      make(chan struct{}),
		state:        execAttached,
		stream:       &execStream{},
		exitCode:     -1,
		sigq:         make(chan syscall.Signal, signalQueueCap),
		endReq:       make(chan struct{}),
		queueDone:    make(chan struct{}),
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// current is the currency check (§3.5): the session is still in s.sessions
// and this exec is still its exec. s.mu must be held.
func (x *agentExec) currentLocked() bool {
	return !x.sess.gone && x.sess.exec == x
}

func (x *agentExec) current() bool {
	x.s.mu.Lock()
	defer x.s.mu.Unlock()
	return x.currentLocked()
}

// start builds and starts the agent and the goroutines that own it. A failure
// is reported to the launcher on c as a non-zero exit, so the pane terminates
// rather than hanging on a stream that never produces frames.
func (x *agentExec) start(c *connState, m *sockproto.Message, worktree, proxyURL string) error {
	defer close(x.startDone)
	s := x.s
	refuse := func(err error) error {
		_ = c.writeFrame(sockproto.FrameStderr, []byte("gt-worker-client: "+err.Error()+"\n"))
		_ = c.writeExit(126)
		return err
	}

	cmd, err := s.execCommand(x.ctx, m, worktree, x.container, proxyURL)
	if err != nil {
		return refuse(err)
	}
	if x.container == "" {
		// The same graceful SIGTERM to the whole group as execCommand sets up,
		// but never after the reap: by then the group id may be someone else's.
		cmd.Cancel = func() error {
			x.sigMu.Lock()
			defer x.sigMu.Unlock()
			if cmd.Process == nil || x.reaped {
				return os.ErrProcessDone
			}
			return signalProcessGroup(cmd.Process.Pid, syscall.SIGTERM)
		}
	}

	// A TTY is what an interactive agent needs to start at all (see pty.go), so
	// the launcher asks for one and the worker allocates it. Without the
	// request — a non-tty pane, a scripted attach — plain pipes keep the
	// separate stdout/stderr the framing can carry.
	var stdout, stderr io.Reader
	if m.TTY {
		initial := &sockproto.Resize{Cols: m.Cols, Rows: m.Rows}
		// container != "" means the pty is plumbing to the docker client rather
		// than the agent's own terminal.
		tty, err := startPTY(cmd, initial, x.container != "")
		if err != nil && x.container != "" {
			// startPTY killed what it started — but in container mode that is the
			// docker CLIENT, not the agent, and the in-container process survives
			// its client. Terminate everything in the container except PID 1 (the
			// same move its idle entrypoint makes on TERM), or the session slot is
			// released while an agent still runs on the worktree.
			kctx, kcancel := context.WithTimeout(context.Background(), containerCmdTimeout)
			if _, kerr := exec.CommandContext(kctx, "docker", "exec", "-u", "0", x.container,
				"/bin/sh", "-c", "kill -TERM -1").CombinedOutput(); kerr != nil {
				s.log.Warn("could not terminate in-container processes after a failed pty start",
					"session", x.name, "container", x.container, "err", kerr)
			}
			kcancel()
		}
		if err != nil {
			return refuse(err)
		}
		// One stream in both directions: a terminal has a single output, so
		// stderr arrives interleaved as FrameStdout by construction.
		x.tty, x.stdin, stdout = tty, tty, tty
	} else {
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return fmt.Errorf("stdin pipe: %w", err)
		}
		// NOT cmd.StdoutPipe/StderrPipe: those are closed by cmd.Wait the moment
		// the process exits, and os/exec documents it as incorrect to call Wait
		// before the reads finish. Doing so drops whatever is still sitting in
		// the pipe — CI caught exactly that, truncating a 5000-line burst at
		// ~2000. Owning the pipes decouples reaping from draining: Wait touches
		// neither, and each read end sees EOF when the CHILD's write end closes.
		stdoutR, stdoutW, perr := os.Pipe()
		if perr != nil {
			return fmt.Errorf("stdout pipe: %w", perr)
		}
		stderrR, stderrW, perr := os.Pipe()
		if perr != nil {
			_ = stdoutR.Close()
			_ = stdoutW.Close()
			return fmt.Errorf("stderr pipe: %w", perr)
		}
		cmd.Stdout, cmd.Stderr = stdoutW, stderrW

		startErr := cmd.Start()
		// The child holds its own dup of each write end now, so drop ours: the
		// read ends must see EOF when the CHILD exits, not when this returns.
		_ = stdoutW.Close()
		_ = stderrW.Close()
		if startErr != nil {
			_ = stdoutR.Close()
			_ = stderrR.Close()
			return refuse(fmt.Errorf("start agent: %w", startErr))
		}
		x.stdin, stdout, stderr = stdin, stdoutR, stderrR
		x.outFiles = []*os.File{stdoutR, stderrR}
	}
	x.cmd = cmd
	// Container stdin is filtered for the docker detach sequence; a native pty
	// has no client in the middle to detach from.
	x.detach = newDetachFilter(x.tty, x.container)
	x.started = true
	s.log.Info("agent started", "session", x.name, "pid", cmd.Process.Pid,
		"container", x.container, "tty", m.TTY)

	// The launcher that started this exec reads from offset 0, so it counts as
	// attached before the first byte is read: a holding ring must not drop
	// output that arrives before serve begins copying it.
	x.ring.attachReader(0)

	// One goroutine per output stream reads the master (or pipe) into the
	// ring, for as long as the agent lives and whether or not a launcher is
	// attached.
	var pumps sync.WaitGroup
	pump := func(r io.Reader, t sockproto.FrameType) {
		defer pumps.Done()
		buf := make([]byte, 32<<10)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				x.ring.append(t, buf[:n])
			}
			if err != nil {
				return
			}
		}
	}
	// ptyPumpExited closes when the OUTPUT pump returns — the moment nothing is
	// reading the master any more, which is the release valve's real premise.
	ptyPumpExited := make(chan struct{})
	pumps.Add(1)
	go func() {
		defer close(ptyPumpExited)
		pump(stdout, sockproto.FrameStdout)
	}()
	if stderr != nil {
		pumps.Add(1)
		go pump(stderr, sockproto.FrameStderr)
	}
	go x.wait(&pumps, ptyPumpExited)
	if x.container != "" {
		go x.serveQueue()
	}
	return nil
}

// wait observes the agent's exit, lets its output drain into the ring, and
// settles an exec that has no launcher to deliver to.
func (x *agentExec) wait(pumps *sync.WaitGroup, ptyPumpExited <-chan struct{}) {
	s := x.s
	// Native: observe the exit WITHOUT reaping where the platform allows it, so
	// the end routine can signal the whole group before the pid is released.
	held := false
	if x.container == "" {
		pid := x.cmd.Process.Pid
		err := releasing(x.ctx, func() error { return awaitExitUnreaped(pid) },
			x.tty, ptyPumpExited, ptyWaitGrace, s.log, x.name)
		held = err == nil
		if err != nil && !errors.Is(err, errors.ErrUnsupported) {
			s.log.Warn("could not hold the agent's process unreaped; its process group will not be signaled after it exits",
				"session", x.name, "err", err)
		}
	}
	var waitErr error
	if !held {
		// Wait, but never unconditionally: see waitReleasing.
		waitErr = waitReleasing(x.ctx, x.cmd, x.tty, ptyPumpExited, ptyWaitGrace, s.log, x.name)
	}
	x.sigMu.Lock()
	x.held = held
	x.reaped = !held
	x.sigMu.Unlock()
	if !held {
		s.mu.Lock()
		x.exitCode = exitCode(waitErr)
		s.mu.Unlock()
	}
	close(x.leaderExited)

	// Let the output drain BEFORE declaring it complete.
	//
	// A pipe's read end sees EOF when the last holder of its write end closes.
	//
	// A pty master is nobody's pipe, and any descendant that outlived the agent
	// still holds the slave open, so the pump's read does not return on its
	// own. Closing the master IS the remedy — but only because startPTY made it
	// pollable. The wait stays bounded: the invariant that matters is that the
	// exit is ALWAYS reported and the slot released.
	if x.tty == nil {
		pumps.Wait()
	} else if !waitOrTimeout(pumps, ptyDrainGrace) {
		// Drain BEFORE closing. The agent's last output can still sit in the
		// pty queue when it exits, and closing the master discards it. With no
		// descendant holding the slave, the pump reads that queue and then
		// hits EIO on its own; only a lingering holder needs the close.
		_ = x.tty.Close() // pollable, so this unblocks the pump's read
		if !waitOrTimeout(pumps, ptyDrainGrace) {
			s.log.Warn("pty output pump did not drain; reporting the exit anyway",
				"session", x.name, "grace", ptyDrainGrace)
		}
	}
	x.ring.close()
	close(x.drained)

	// An attached stream sees the end of the ring and delivers the exit. With
	// no stream the exec keeps its code until the detach timeout or a replace
	// — or, when a drop cancels (timeout 0), ends here.
	s.mu.Lock()
	unattended := x.stream == nil
	if unattended && x.state == execDetached {
		x.setStateLocked(execExited)
	}
	s.mu.Unlock()
	if unattended {
		if s.cfg.DetachTimeout == 0 {
			x.finish()
		} else {
			s.persist()
		}
	}
}

// setStateLocked records the exec state and mirrors it into the session
// summary while this exec is the session's. s.mu must be held.
func (x *agentExec) setStateLocked(state string) {
	x.state = state
	if x.sess.exec == x {
		x.sess.summary.Exec = state
	}
}

// signal delivers a signal frame from stream st: under s.mu it checks that the
// exec is current and st is still its stream, then signals a native agent's
// group in the same critical section, or queues the delivery for a container.
func (x *agentExec) signal(st *execStream, name string) {
	sig := parseSignal(name)
	if sig == 0 {
		return
	}
	s := x.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if !x.currentLocked() || x.stream != st || x.ending {
		return
	}
	if x.container != "" {
		select {
		case x.sigq <- sig:
		default:
			s.log.Warn("signal queue full; dropping a signal frame", "session", x.name, "signal", signalName(sig))
		}
		return
	}
	// Reaches the agent's whole process group (see setProcessGroup).
	x.sigMu.Lock()
	if !x.reaped {
		_ = signalProcessGroup(x.cmd.Process.Pid, sig)
	}
	x.sigMu.Unlock()
}

// serveQueue is the one goroutine that runs docker commands for a container
// exec. The end routine goes to the front: signal frames still waiting when it
// is requested are never delivered.
func (x *agentExec) serveQueue() {
	defer close(x.queueDone)
	for {
		select {
		case <-x.endReq:
			x.endErr = x.endContainer()
			return
		default:
		}
		select {
		case <-x.endReq:
			x.endErr = x.endContainer()
			return
		case sig := <-x.sigq:
			// docker kill needs a canonical name; the wire form may be descriptive.
			ctx, cancel := context.WithTimeout(context.Background(), containerCmdTimeout)
			if out, err := exec.CommandContext(ctx, "docker", "kill", "--signal", signalName(sig), "--", x.container).CombinedOutput(); err != nil {
				x.s.log.Warn("signal delivery to the work container failed", "session", x.name,
					"signal", signalName(sig), "err", err, "output", strings.TrimSpace(string(out)))
			}
			cancel()
		}
	}
}

// end runs the exec's end routine (§3.5): single-flight and idempotent, it
// returns nil once the exec's target has been swept and its process reaped,
// and the same error on every call when that could not be established.
func (x *agentExec) end() error {
	x.endOnce.Do(func() {
		<-x.startDone
		if !x.started {
			return // nothing was ever running
		}
		x.s.mu.Lock()
		x.ending = true
		x.s.mu.Unlock()
		// From here the output pumps must never wait for a launcher: one that
		// has stalled holds its write for up to frameWriteTimeout, longer than
		// the routine waits for the agent to go.
		x.ring.release()
		if x.container != "" {
			close(x.endReq)
			<-x.queueDone
		} else {
			x.endErr = x.endNative()
		}
		if x.endErr == nil {
			x.closeOutput()
		}
	})
	return x.endErr
}

// endNative is the end routine for a native agent. The TERM step and the grace
// are the cancel of ctx: SIGTERM to the process group, then os/exec kills the
// leader's own process after execWaitDelay. Where the leader is held unreaped
// the kill step is SIGKILL to the whole group before the reap; elsewhere no
// group signal is sent once the leader is gone.
func (x *agentExec) endNative() error {
	if !x.current() {
		return errExecNotCurrent
	}
	if !isClosed(x.leaderExited) {
		x.cancel()
	}
	select {
	case <-x.leaderExited:
	case <-time.After(execWaitDelay + ptyWaitGrace):
		return fmt.Errorf("agent not reaped %s after it was told to stop", execWaitDelay+ptyWaitGrace)
	}
	x.sigMu.Lock()
	held := x.held && !x.reaped
	if held {
		_ = signalProcessGroup(x.cmd.Process.Pid, syscall.SIGKILL)
		x.reaped = true
	}
	x.sigMu.Unlock()
	if !held {
		x.s.log.Info("agent's process was not held unreaped; skipped the kill of its process group",
			"session", x.name)
		return nil
	}
	code := exitCode(x.cmd.Wait())
	x.s.mu.Lock()
	x.exitCode = code
	x.s.mu.Unlock()
	return nil
}

// endContainer is the end routine for a container agent, run on the queue
// goroutine: kill -TERM -1 as root in the container unless the agent has
// already exited, a grace of execWaitDelay for the docker exec client to
// return, kill -KILL -1 (which spares PID 1, so the container keeps running),
// and the reap of the client. Any step whose outcome is unknown fails the
// routine; nothing is retried.
func (x *agentExec) endContainer() error {
	if !x.current() {
		return errExecNotCurrent
	}
	// The docker exec client is how the agent's exit is observed, and only a
	// client that returned BY ITSELF reports it. One that was killed — a
	// faulting stream with detach timeout 0 cancels ctx, before this routine
	// or in the instant it starts — says nothing about the agent, which
	// outlives its client. So the grace does not depend on who killed the
	// client or when: unless the client is seen to exit with ctx intact, the
	// agent gets the TERM step and all of execWaitDelay.
	if !isClosed(x.leaderExited) || x.ctx.Err() != nil {
		if err := x.containerKill("TERM"); err != nil {
			return err
		}
		grace := time.After(execWaitDelay)
		select {
		case <-x.leaderExited:
			if x.ctx.Err() != nil {
				<-grace
			}
		case <-grace:
		}
	}
	if !x.current() {
		return errExecNotCurrent
	}
	if err := x.containerKill("KILL"); err != nil {
		return err
	}
	x.cancel() // the docker exec client, should it have outlived its processes
	select {
	case <-x.leaderExited:
	case <-time.After(ptyWaitGrace):
		return fmt.Errorf("docker exec client not reaped %s after the kill", ptyWaitGrace)
	}
	return nil
}

// containerKill signals every process in the work container but PID 1 and the
// shell that runs the kill. The outcome is known only on positive evidence:
// the client returned by itself and printed this command's nonce after the
// kill ran — or docker positively reports the container as not running, in
// which case there is nothing to kill. Everything else is an error.
func (x *agentExec) containerKill(sig string) error {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return fmt.Errorf("nonce: %w", err)
	}
	nonce := hex.EncodeToString(raw)
	ctx, cancel := context.WithTimeout(context.Background(), containerCmdTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "exec", "-u", "0", x.container,
		"/bin/sh", "-c", "kill -"+sig+" -1; echo "+nonce).CombinedOutput()
	if err == nil && bytes.Contains(out, []byte(nonce)) {
		return nil
	}
	// Its own deadline: the one above is spent when the exec timed out.
	ictx, icancel := context.WithTimeout(context.Background(), containerCmdTimeout)
	defer icancel()
	if running, ierr := worker.ContainerRunning(ictx, "", x.container); ierr == nil && !running {
		return nil
	}
	return fmt.Errorf("kill -%s in work container %s: outcome unknown: %v: %s", sig, x.container, err, strings.TrimSpace(string(out)))
}

// closeOutput releases the exec's terminal or pipes once it has ended. Output
// a lingering holder of the slave or a pipe could still produce is given a
// short drain first and is otherwise lost with the exec.
func (x *agentExec) closeOutput() {
	select {
	case <-x.drained:
	case <-time.After(2 * ptyDrainGrace):
	}
	if x.tty != nil {
		_ = x.tty.Close()
	}
	for _, f := range x.outFiles {
		_ = f.Close()
	}
	x.closeStdin()
	x.ring.close()
	x.cancel()
}

// closeStdin closes a pipe-mode agent's stdin. Never a pty: stdin and stdout
// are the same master there, and closing it hangs up the line.
func (x *agentExec) closeStdin() {
	if x.tty == nil {
		x.stdinOnce.Do(func() { _ = x.stdin.Close() })
	}
}

// finish ends the exec and releases it from the session.
func (x *agentExec) finish() {
	x.s.releaseExec(x, x.end())
}

// releaseExec records the outcome of an exec's end routine. Success frees the
// session for the next agent. A failure leaves the exec in place — its target
// may still be running — and stops the session at once: there is no state in
// which a session holds a failed exec and waits (§3.5).
func (s *Service) releaseExec(x *agentExec, err error) {
	s.mu.Lock()
	if x.timer != nil {
		x.timer.Stop()
	}
	if err == nil {
		if x.sess.exec == x {
			x.sess.exec = nil
			x.sess.summary.Exec = ""
			x.sess.summary.ExecStartedAt = time.Time{}
		}
		x.state = execEnded
	}
	s.mu.Unlock()
	if err != nil {
		s.log.Warn("could not end the session's agent; stopping the session", "session", x.name, "err", err)
		s.stopSession(x.sess, worker.StopExecFailed)
	}
	s.persist()
}

// detachStream ends stream st's attachment after a fault. With a non-zero
// detach timeout the agent keeps running and the timeout is armed; with 0 the
// drop cancels the agent, as it always has.
func (s *Service) detachStream(x *agentExec, st *execStream, msg string, err error) {
	timeout := s.cfg.DetachTimeout
	s.mu.Lock()
	if x.stream != st {
		s.mu.Unlock()
		return
	}
	x.stream = nil
	exited := isClosed(x.drained)
	if x.state == execAttached {
		if exited {
			x.setStateLocked(execExited)
		} else {
			x.setStateLocked(execDetached)
		}
	}
	x.sess.summary.IdleSince = time.Now().UTC()
	// An exec that is already being ended is left to its end routine, which
	// terminates and reaps on its own schedule: a cancel here would kill a
	// container agent's docker exec client and with it the agent's grace.
	ending := x.ending
	if timeout > 0 && !ending {
		x.timer = time.AfterFunc(timeout, func() { s.detachTimeout(x) })
	}
	s.mu.Unlock()
	x.ring.detachReader()

	if ending {
		s.log.Warn(msg+"; the agent is already being ended", "session", x.name, "err", err)
	} else if timeout > 0 {
		s.log.Warn(msg+"; the agent stays, detached", "session", x.name, "err", err, "detach_timeout", timeout)
	} else {
		s.log.Warn(msg+"; canceling the attached agent", "session", x.name, "err", err)
		if exited {
			go x.finish()
		} else {
			x.cancel()
		}
	}
	s.persist()
}

// detachTimeout ends an exec nobody re-attached to. It is dropped when the
// exec is no longer current or a stream is attached.
func (s *Service) detachTimeout(x *agentExec) {
	s.mu.Lock()
	due := x.currentLocked() && x.stream == nil && (x.state == execDetached || x.state == execExited)
	s.mu.Unlock()
	if !due {
		return
	}
	s.log.Info("detach timeout reached; ending the session's agent", "session", x.name, "timeout", s.cfg.DetachTimeout)
	x.finish()
}

// serve runs one launcher's stream on c until the agent's exit has been
// delivered or the stream faults. It copies ring contents to frames, forwards
// stdin, resize and signal frames to the exec, and probes the launcher.
func (x *agentExec) serve(ctx context.Context, c *connState, st *execStream) error {
	s := x.s
	faulted := make(chan struct{})
	var faultOnce sync.Once
	fault := func(msg string, err error) {
		faultOnce.Do(func() {
			close(faulted)
			x.ring.wake()
			s.detachStream(x, st, msg, err)
		})
	}
	// finishing marks the stream's own wind-down, when a read error is expected
	// rather than a lost launcher.
	finishing := make(chan struct{})

	// Copy the ring into frames. connState serializes writers, so frames never
	// interleave. start has already attached this reader to the ring.
	delivered := make(chan struct{})
	go func() {
		var pos uint64
		for {
			t, b, lost := x.ring.next(pos, func() bool { return isClosed(faulted) })
			if lost > 0 {
				fault("launcher fell behind the output buffer", fmt.Errorf("%d bytes no longer held", lost))
				return
			}
			if b == nil {
				if !isClosed(faulted) {
					close(delivered)
				}
				return
			}
			if werr := c.writeFrame(t, b); werr != nil {
				// The launcher stopped draining (or died).
				fault("output frame write failed", werr)
				return
			}
			pos += uint64(len(b))
		}
	}()

	// Read inbound frames: stdin, signals, resize. Ends when the launcher
	// closes the stream (agent stdin then sees EOF).
	inboundDone := make(chan struct{})
	go func() {
		defer close(inboundDone)
		for {
			t, payload, err := sockproto.ReadFrame(c.frameReader())
			if err != nil {
				// A clean io.EOF is AMBIGUOUS: a launcher legitimately
				// half-closes its write side to hand the agent stdin EOF (that
				// is how `cat` terminates), so EOF alone is not a fault —
				// closing a pipe's stdin is the whole response, and a truly
				// dead launcher is caught by the liveness prober. Not a pty's:
				// stdin and stdout are the same master, so closing it would
				// hang up the line. The terminal's own EOF is ^D, which a
				// launcher can send as ordinary input if it means it.
				//
				// The detach filter's held bytes are deliberately NOT delivered
				// when input ends: they can only be a strict prefix of the
				// detach sequence, and 0x1c is VQUIT on the line discipline
				// `docker exec -t` gives the agent — writing them would SIGQUIT
				// the agent a half-close exists to keep alive.
				//
				// A hard error is unambiguous: the connection broke.
				if errors.Is(err, io.EOF) {
					if !isClosed(faulted) {
						x.closeStdin()
					}
				} else if !isClosed(finishing) {
					fault("exec stream read failed", err)
				}
				return
			}
			if isClosed(faulted) {
				return // nothing reaches a detached agent
			}
			switch t {
			case sockproto.FrameStdin:
				if werr := writeAgentStdin(x.stdin, x.detach, payload); werr != nil {
					return
				}
			case sockproto.FrameSignal:
				x.signal(st, string(payload))
			case sockproto.FrameResize:
				// A TUI rendered to the wrong geometry is unusable, so this is
				// applied rather than accepted-and-ignored. Without a pty there
				// is nothing to resize, and the frame stays a no-op.
				if x.tty == nil {
					break
				}
				r, err := sockproto.UnmarshalResize(payload)
				if err != nil {
					s.log.Warn("bad resize frame", "session", x.name, "err", err)
					break
				}
				if err := x.tty.resize(r); err != nil {
					s.log.Warn("resize", "session", x.name, "err", err)
				}
			default:
				// stdout/stderr/exit are worker→launcher only; ignore.
			}
		}
	}()

	// Liveness prober: an EMPTY stdout frame is a no-op for the launcher (it
	// writes zero bytes) but a real write on the socket, so it detects a dead
	// peer even for an agent that produces no output — the case no output
	// write would ever catch.
	proberDone := make(chan struct{})
	go func() {
		defer close(proberDone)
		tick := time.NewTicker(execProbeInterval)
		defer tick.Stop()
		for {
			select {
			case <-finishing:
				return
			case <-faulted:
				return
			case <-tick.C:
				if err := c.writeFrame(sockproto.FrameStdout, nil); err != nil {
					fault("exec stream liveness probe failed", err)
					return
				}
			}
		}
	}()

	select {
	case <-delivered:
	case <-faulted:
	case <-ctx.Done():
		fault("exec stream's connection is ending", ctx.Err())
	}
	close(finishing)
	<-proberDone // no prober write may race the terminal exit frame
	// The inbound goroutine is parked in a blocking socket read — expire the
	// READ deadline to unblock it (writes are untouched, so the exit frame
	// below still goes out).
	_ = c.expireReads()
	<-inboundDone
	if isClosed(faulted) {
		return fmt.Errorf("exec stream for session %s ended before its agent did", x.name)
	}

	// The agent exited and all of its output has been written. End the exec —
	// the sweep of whatever it left behind — and release it BEFORE the
	// terminal exit frame: a launcher that sees the exit frame may immediately
	// attach again (the pane restarts the agent), and must find the session
	// free.
	err := x.end()
	s.mu.Lock()
	code := x.exitCode
	if x.stream == st {
		x.stream = nil
		x.sess.summary.IdleSince = time.Now().UTC()
	}
	s.mu.Unlock()
	s.releaseExec(x, err)

	if err := c.writeExit(code); err != nil {
		return fmt.Errorf("write exit frame: %w", err)
	}
	s.log.Info("agent exited", "session", x.name, "code", code)
	return nil
}
