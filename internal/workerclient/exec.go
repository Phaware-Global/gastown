package workerclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/steveyegge/gastown/internal/sockproto"
	"github.com/steveyegge/gastown/internal/worker"
)

// execWaitDelay bounds the interval between canceling an exec and forcibly
// killing it: long enough for an agent to handle SIGTERM and flush, short
// enough that a wedged agent cannot pin the session (MaxSessions=1 means one
// wedged session is the whole worker).
const execWaitDelay = 10 * time.Second

// containerDetachKeys replaces docker's ctrl-p,ctrl-q detach sequence for
// `docker exec -t`. Empty does NOT disable detach (the CLI reads it as
// "unset"), so a sequence must be chosen rather than cleared.
//
// ctrl-\ three times, not the NULs an earlier version used: NUL is what
// Ctrl+Space sends, which is set-mark in readline and Emacs — an ordinary
// editing keystroke inside the very agent this protects. Ctrl+\ is SIGQUIT on a
// normal terminal, so it is close to never typed, let alone three times running.
const containerDetachKeys = `ctrl-\,ctrl-\,ctrl-\`

// containerDetachBytes is that sequence on the wire, stripped from container
// stdin as defense in depth: the CLI always installs SOME escape proxy, so the
// only way to make detach unreachable is for those bytes never to arrive.
var containerDetachBytes = []byte{0x1c, 0x1c, 0x1c}

// writeAgentStdin forwards one stdin frame to the agent, through the detach
// filter when there is one. It exists as a named function so the APPLICATION of
// the filter is testable: inlined in streamExec, deleting it left every test
// green, because no test drives a container+tty session's stdin.
func writeAgentStdin(w io.Writer, detach *detachFilter, payload []byte) error {
	if detach != nil {
		payload = detach.filter(payload)
	}
	if len(payload) == 0 {
		return nil
	}
	_, err := w.Write(payload)
	return err
}

// newDetachFilter returns a filter for container stdin, or nil when there is no
// docker client in the middle to detach from. Separated from streamExec so the
// WIRING — not just the byte logic — is testable: an earlier test asserted
// bytes.ReplaceAll's behavior and would have stayed green if the filter had been
// applied to native stdin instead, or dropped entirely.
func newDetachFilter(tty *ptySession, container string) *detachFilter {
	if tty == nil || container == "" {
		return nil
	}
	return &detachFilter{seq: containerDetachBytes}
}

// detachFilter removes the detach sequence from a byte stream ACROSS frames.
//
// Per-frame filtering was useless: the launcher reads its terminal in raw mode
// (VMIN=1), so a typed sequence arrives as three separate one-byte frames and a
// per-frame scan never sees it. Split delivery is the normal case, not an edge
// one.
//
// A trailing partial prefix is held back until the next input decides it. That
// costs a keystroke's latency only for ^\ — SIGQUIT on a normal terminal, and
// close to never typed — and never for anything else.
type detachFilter struct {
	seq     []byte
	pending []byte
}

// filter returns the bytes safe to forward, holding back any trailing prefix of
// the sequence.
func (d *detachFilter) filter(in []byte) []byte {
	buf := append(d.pending, in...)
	d.pending = nil

	var out []byte
	for len(buf) > 0 {
		i := bytes.Index(buf, d.seq)
		if i >= 0 {
			out = append(out, buf[:i]...)
			buf = buf[i+len(d.seq):]
			continue
		}
		// No complete sequence: forward everything except a trailing run that
		// could still become one.
		keep := len(buf)
		for n := len(d.seq) - 1; n > 0; n-- {
			if n <= len(buf) && bytes.Equal(buf[len(buf)-n:], d.seq[:n]) {
				keep = len(buf) - n
				break
			}
		}
		out = append(out, buf[:keep]...)
		d.pending = append([]byte(nil), buf[keep:]...)
		break
	}
	return out
}

// ptyWaitGrace is the floor on how long a CANCELED agent has before the pty
// master may be closed to release it. It never applies to a running agent, and
// it is deliberately LONGER than execWaitDelay: that is the window the code
// promises an agent for handling SIGTERM and flushing, and closing the master
// mid-flush does not merely time it out — it hangs up the line, SIGHUPs the
// agent, discards its last output and turns a clean exit into a signal death.
var ptyWaitGrace = execWaitDelay + 5*time.Second

// ptyDrainGrace is how long the output pump may keep reading a pty master after
// the agent exits, before the master is closed to unblock it. Long enough to
// flush a final screen, short enough that a lingering descendant cannot wedge
// the session.
var ptyDrainGrace = 2 * time.Second

// execProbeInterval is how often an attached stream probes the launcher's
// liveness. A var so tests can drive the dead-peer path without waiting.
var execProbeInterval = 30 * time.Second

// handleAttach services an exec-stream connection (§4.3, §5): validate the
// attach preamble against a ready session, ack it, then switch this connection
// to binary frames — piping the agent's stdio and returning its real exit code.
//
// The caller must NOT keep using the control codec afterward: this connection
// is an exec stream from the ack onward.
func (s *Service) handleAttach(ctx context.Context, c *connState, m *sockproto.Message) {
	if len(m.Argv) == 0 {
		_ = c.send(&sockproto.Message{Type: sockproto.TypeError, ID: m.ID, Session: m.Session,
			Code: "bad_request", Msg: "attach requires argv"})
		return
	}
	// Re-validate wire env against the shared allowlist before it can reach the
	// agent. The launcher already filtered, but this side must not TRUST that:
	// the env is orchestrator-supplied input, and in native mode the agent runs
	// on the worker host where a wire LD_PRELOAD or PATH would be code
	// execution (sockproto.EnvAllowed documents the reasoning).
	for k := range m.Env {
		if !sockproto.EnvAllowed(k) {
			_ = c.send(&sockproto.Message{Type: sockproto.TypeError, ID: m.ID, Session: m.Session,
				Code: "bad_request",
				Msg: fmt.Sprintf("env %q is not permitted from the wire (allowed: %s); agent credentials come from the worker's agent env file (§7.1/§8)",
					k, sockproto.EnvAllowedDescription())})
			return
		}
	}

	s.mu.Lock()
	sess := s.sessions[m.Session]
	var worktree, container, proxyURL string
	var ready bool
	if sess != nil {
		worktree = sess.worktree
		// Point argv tokens that name a delivered agent file at the local
		// copy. Whole-token match only; native mode only (a container does
		// not see the worker's state dir).
		if len(sess.argvPaths) > 0 && sess.workEnv == nil {
			argv := append([]string(nil), m.Argv...)
			for i, tok := range argv {
				if local, ok := sess.argvPaths[tok]; ok {
					argv[i] = local
				}
			}
			m.Argv = argv
		}
		ready = sess.summary.State == "ready"
		if sess.workEnv != nil {
			// The ID docker printed for THIS session's container, never the
			// per-polecat name, which every later session of the polecat reuses.
			container = sess.workEnv.ContainerID()
		}
		// The agent's control-plane URL is the worker's OWN session relay — the
		// only endpoint that carries this polecat's identity to the proxy. The
		// worker sets it; the orchestrator cannot (its own value would name a
		// host the worker may not even be able to reach). In container mode the
		// container already has it from creation (WorkEnv), and docker exec
		// inherits it.
		if sess.relay != nil && container == "" {
			if addr := sess.relay.Addr(); addr != nil {
				proxyURL = "http://" + addr.String()
			}
		}
	}
	s.mu.Unlock()

	if sess == nil || !ready {
		_ = c.send(&sockproto.Message{Type: sockproto.TypeError, ID: m.ID, Session: m.Session,
			Code: "no_session", Msg: "no ready session to attach to"})
		return
	}

	if err := c.send(&sockproto.Message{Type: sockproto.TypeAttachAck, ID: m.ID, Session: m.Session}); err != nil {
		return
	}

	// From here the connection is a frame stream. Read frames from the codec's
	// BUFFERED reader: bytes past the preamble line may already be buffered,
	// and reading the raw conn would drop them.
	if err := s.streamExec(ctx, c, sess, m, worktree, container, proxyURL); err != nil {
		s.log.Warn("exec stream", "session", m.Session, "err", err)
	}
}

// streamExec attaches this connection to the session's agent: it registers a
// new exec with the session (ending a detached predecessor first), starts the
// agent, and serves the stream until the agent's exit is delivered or the
// stream faults.
func (s *Service) streamExec(ctx context.Context, c *connState, sess *session, m *sockproto.Message, worktree, container, proxyURL string) error {
	x, err := s.registerExec(c, sess, m.Session, container)
	if err != nil {
		return err
	}
	st := x.stream
	if err := x.start(c, m, worktree, proxyURL); err != nil {
		s.mu.Lock()
		if sess.exec == x {
			sess.exec = nil
			sess.summary.Exec = ""
			sess.summary.ExecStartedAt = time.Time{}
			sess.summary.IdleSince = time.Now().UTC()
		}
		s.mu.Unlock()
		return err
	}
	s.persist()
	return x.serve(ctx, c, st)
}

// registerExec makes a new exec the session's exec, or refuses the attach with
// exit 125. Registration is what a concurrent teardown or shutdown on ANOTHER
// connection ends before it touches the worktree (§6), and it serializes
// attaches: one agent per session.
//
// Every decision is taken under s.mu; the one wait — a detached or exited
// predecessor's end routine — happens outside it behind the replacing mark,
// which refuses other fresh attaches meanwhile.
func (s *Service) registerExec(c *connState, sess *session, name, container string) (*agentExec, error) {
	s.mu.Lock()
	for {
		switch {
		case sess.tearingDown || sess.stopping || sess.releasing:
			s.mu.Unlock()
			_ = c.writeExit(125)
			return nil, fmt.Errorf("session %s is being torn down", name)
		case sess.replacing || (sess.exec != nil && sess.exec.state == execAttached):
			s.mu.Unlock()
			_ = c.writeFrame(sockproto.FrameStderr, []byte("gt-worker-client: session already has an attached agent\n"))
			_ = c.writeExit(125)
			return nil, fmt.Errorf("session %s already has an attached exec", name)
		}
		old := sess.exec
		if old == nil {
			break
		}
		// Replace: nobody is attached to the old agent and this launcher cannot
		// name it, so it is ended first. A new agent starts only once the old
		// exec has ended.
		sess.replacing = true
		state, code := old.state, old.exitCode
		s.mu.Unlock()
		if state == execExited {
			s.log.Info("dropping the undelivered exit code of the agent being replaced", "session", name, "code", code)
		}
		s.log.Info("a fresh attach replaces the session's agent", "session", name, "exec", state)
		err := old.end()
		s.releaseExec(old, err)
		s.mu.Lock()
		sess.replacing = false
		if err != nil {
			s.mu.Unlock()
			_ = c.writeFrame(sockproto.FrameStderr, []byte("gt-worker-client: the session's previous agent could not be ended; the session is being stopped\n"))
			_ = c.writeExit(125)
			return nil, fmt.Errorf("session %s: ending the previous agent: %w", name, err)
		}
	}
	x := s.newExec(sess, name, container)
	x.stream.c = c
	sess.exec = x
	sess.summary.Exec = execAttached
	sess.summary.ExecStartedAt = time.Now().UTC()
	sess.summary.IdleSince = time.Time{}
	s.mu.Unlock()
	return x, nil
}

// execCommand builds the agent command for the session's exec mode (§5):
// `docker exec` into the prepared work container, or a direct exec on the
// worker for native mode.
func (s *Service) execCommand(ctx context.Context, m *sockproto.Message, worktree, container, proxyURL string) (*exec.Cmd, error) {
	tty := m.TTY
	env, err := s.agentEnv(m.Env, proxyURL, container != "")
	if err != nil {
		return nil, err
	}
	if m.TTY {
		// A terminal with no TERM is a terminal every termcap consumer treats as
		// dumb — no color, no cursor movement — which is worse than the pipe it
		// replaced. The worker's own environment cannot supply it (a supervised
		// service has a stripped env: the launchd job sets PATH and nothing
		// else), and TERM is not on the wire env allowlist, so the launcher sends
		// it in the attach preamble instead of the allowlist being widened for it.
		env = append(env, "TERM="+ttyTerm(m.Term))
	}

	if container != "" {
		args := []string{"exec", "-i", "-w", "/work"}
		if tty {
			// -t gives the AGENT a terminal inside the container. The worker's own
			// pty is still allocated around the docker client, because `docker
			// exec -it` requires its stdin to be a terminal — so there are two
			// line disciplines in series, and the client propagates our SIGWINCH
			// to the container's tty. (An earlier comment here claimed the worker
			// does not wrap this; it does, and it must.)
			//
			// Move the CLI's detach sequence out of reach. -t enables it, the
			// launcher forwards raw bytes, and an operator pressing the default
			// ctrl-p ctrl-q makes the client exit 0 while the in-container agent
			// keeps running — an orphan the one-agent-per-session fence then lets
			// a second launcher double.
			//
			// An EMPTY value does not disable it: docker/cli reads "" as "flag not
			// supplied", falls through to the config file, and installs the escape
			// proxy with the ctrl-p,ctrl-q default. Verified against the binary —
			// an invalid value is rejected client-side ("Unknown character"),
			// while an empty one sails through. So a sequence is CHOSEN
			// (containerDetachKeys) rather than cleared, and the worker also
			// strips those bytes from container stdin (detachFilter) so they do
			// not reach the client at all.
			args = append(args, "-t", "--detach-keys="+containerDetachKeys)
		}
		for _, kv := range env {
			args = append(args, "-e", kv)
		}
		// The exec channel is a string interface (§6.2): the argv is rendered
		// as a single shell-quoted command line and run via /bin/sh, which the
		// image contract requires.
		// Same prefix the container preflight verified with, expanding the same
		// base: the injected gt/bd must be what the AGENT resolves, not merely
		// what a bare shell would have found.
		args = append(args, "--", container, "/bin/sh", "-c", worker.AgentPathPrefix+shellJoin(m.Argv))
		cmd := exec.CommandContext(ctx, "docker", args...)
		// Canceling kills the `docker exec` CLIENT only. What ends the
		// in-container processes is the exec's end routine (agentexec.go).
		cmd.WaitDelay = execWaitDelay
		return cmd, nil
	}

	// Native: exec directly, argv passed as argv (no shell involved at all).
	cmd := exec.CommandContext(ctx, m.Argv[0], m.Argv[1:]...)
	cmd.Dir = worktree
	cmd.Env = env
	// Own process group so a signal reaches the agent's whole tree.
	//
	// NOT under a pty: allocating one makes the child a SESSION leader
	// (Setsid + Setctty), and Setsid with Setpgid is rejected outright — the
	// exec fails with EINVAL before the agent ever runs. A session leader is
	// already a process-group leader, so signaling -pid still reaches the whole
	// tree either way.
	if !tty {
		setProcessGroup(cmd)
	}
	// Cancellation is a graceful SIGTERM to the whole group — an agent killed
	// with SIGKILL cannot flush its own state — with WaitDelay as the hard
	// bound: after it, Go SIGKILLs the process and closes the pipes, so
	// cmd.Wait and the output pumps always unwind even if the agent ignores
	// SIGTERM.
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return signalProcessGroup(cmd.Process.Pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = execWaitDelay
	return cmd, nil
}

// agentEnv assembles the agent's environment: a minimal base, the worker's
// operator-provisioned agent env file (§8 — the ONLY sanctioned source of
// agent credentials), then the non-secret session env from the wire.
func (s *Service) agentEnv(wireEnv map[string]string, proxyURL string, container bool) ([]string, error) {
	env := []string{}
	// NOT the worker host's PATH for a container: inside one it names
	// directories that do not exist, and `docker exec -e PATH=…` would override
	// the image's own — so the agent runtime the image preflight just verified
	// against the IMAGE's PATH could become unfindable. HOME and TMPDIR are
	// likewise host paths. The image supplies all of them
	// (containerExcludedEnv).
	for _, key := range []string{"HOME", "PATH", "LANG", "TERM", "TMPDIR"} {
		if container && containerExcludedEnv[key] {
			continue
		}
		if v := os.Getenv(key); v != "" {
			env = append(env, key+"="+v)
		}
	}
	// A native agent runs as the worker's own account and expects to be told
	// which: Claude Code on macOS finds its login in the keychain by USER.
	// Taken from the process rather than the environment, which a service
	// manager need not populate. A container's user is the image's.
	if !container {
		if name := workerUserName(); name != "" {
			env = append(env, "USER="+name, "LOGNAME="+name)
		}
	}
	// Endpoints are worker-local: the wire cannot carry them
	// (sockproto.EnvEndpointKey), so the worker supplies the agent's
	// control-plane URL from its own session relay.
	if proxyURL != "" {
		env = append(env, "GT_PROXY_URL="+proxyURL)
	}
	// Wire env BEFORE the operator's file: os/exec dedups keeping the LAST
	// value, so the file wins for every key it sets. Note the limit of that
	// guarantee — it holds only for keys the file actually sets, which is why
	// anything that could redirect a credential (ANTHROPIC_BASE_URL) is barred
	// from the wire outright in sockproto.EnvAllowed rather than relying on the
	// file to shadow it.
	for k, v := range wireEnv {
		env = append(env, k+"="+v)
	}
	if s.cfg.AgentEnvFile != "" {
		fileEnv, err := readEnvFile(s.cfg.AgentEnvFile)
		if err != nil {
			return nil, fmt.Errorf("agent env file: %w", err)
		}
		for _, kv := range fileEnv {
			// The same exclusion as the host env above, and for the same reason:
			// a PATH line in the operator's file would ride `docker exec -e` and
			// override the IMAGE's PATH, so the agent runtime that the image
			// preflight verified could become unfindable. The file exists for
			// credentials and model config (§8), not for relocating the
			// container's view of its own filesystem.
			if container && isHostPathKey(kv) {
				s.log.Warn("ignoring a host-path variable from the agent env file for a container session",
					"entry", strings.SplitN(kv, "=", 2)[0], "file", s.cfg.AgentEnvFile)
				continue
			}
			env = append(env, kv)
		}
	}
	return env, nil
}

// workerUserName is the login name of the account this worker runs as, or ""
// when it cannot be determined.
func workerUserName() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	return u.Username
}

// containerExcludedEnv are variables a container must take from its image, not
// from the worker.
var containerExcludedEnv = map[string]bool{"PATH": true, "HOME": true, "TMPDIR": true}

// isHostPathKey reports whether a KEY=VALUE entry names one of them.
func isHostPathKey(kv string) bool {
	key, _, _ := strings.Cut(kv, "=")
	return containerExcludedEnv[key]
}

// parseSignal maps the signals a launcher may forward. It accepts BOTH the
// canonical names ("SIGINT"/"INT") and Go's descriptive os.Signal.String()
// forms ("interrupt", "terminated", "hangup", "quit") — a launcher built
// against an older gt may still send the latter, and silently dropping them
// would mean the pane's Ctrl-C never reaches the agent.
func parseSignal(name string) syscall.Signal {
	switch strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(name)), "SIG") {
	case "INT", "INTERRUPT":
		return syscall.SIGINT
	case "TERM", "TERMINATED":
		return syscall.SIGTERM
	case "HUP", "HANGUP":
		return syscall.SIGHUP
	case "QUIT":
		return syscall.SIGQUIT
	default:
		return 0
	}
}

// signalName renders a signal for docker kill, which needs a canonical name.
func signalName(sig syscall.Signal) string {
	switch sig {
	case syscall.SIGINT:
		return "SIGINT"
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGHUP:
		return "SIGHUP"
	case syscall.SIGQUIT:
		return "SIGQUIT"
	default:
		return ""
	}
}

// waitReleasing reaps cmd, closing the pty master if a CANCELED agent will not
// die.
//
// A pty child blocked writing into a stalled output queue is unreapable while
// nobody drains the master — SIGKILL included — so the close is the release
// valve. It fires only after cancellation, never on elapsed time: an agent is
// supposed to run for hours, and an earlier version keyed the grace off the
// start of the wait, which killed healthy long-running sessions (caught by the
// resize test, whose agent lives six seconds).
//
// Without a tty this is a plain Wait: cmd.Wait closes the pipes it created.
func waitReleasing(ctx context.Context, cmd *exec.Cmd, tty *ptySession, pumpExited <-chan struct{}, grace time.Duration, log *slog.Logger, session string) error {
	return releasing(ctx, cmd.Wait, tty, pumpExited, grace, log, session)
}

// releasing is waitReleasing for any blocking wait on the agent's exit: the
// reap itself, or the observation of an exit that is reaped later.
func releasing(ctx context.Context, wait func() error, tty *ptySession, pumpExited <-chan struct{}, grace time.Duration, log *slog.Logger, session string) error {
	if tty == nil {
		return wait()
	}
	done := make(chan error, 1)
	go func() { done <- wait() }()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}

	// Canceled. The valve exists for ONE state: a child blocked writing into a
	// terminal that nobody is reading, which is unreapable even by SIGKILL. So
	// the condition is exactly that — the output pump has EXITED — rather than a
	// proxy for it.
	//
	// Two proxies were tried and both were wrong. A plain timer hung up healthy
	// agents mid-flush on the graceful-shutdown path. Read progress was no
	// better: a pump that is waiting for a slow launcher does not call Read, so
	// a stalled LAUNCHER — the peer-reachable trigger — made a draining
	// terminal look idle.
	//
	// While the pump lives the terminal is being drained into the exec's ring,
	// so the right answer is to keep waiting: cmd.WaitDelay SIGKILLs the agent,
	// and a killed agent stops producing. The pump reads for as long as the
	// master can be read, so in practice this fires only when that read itself
	// has failed.
	select {
	case err := <-done:
		return err
	case <-pumpExited:
	}
	// No reader remains. Give the agent the window it was promised, then release
	// the terminal so it can be reaped.
	select {
	case err := <-done:
		return err
	case <-time.After(grace):
		log.Warn("canceled agent not reaped and nothing is draining its terminal; closing the master",
			"session", session, "grace", grace)
		_ = tty.Close()
		return <-done
	}
}

// waitOrTimeout waits for wg, reporting whether it finished within d.
//
// It exists because a blocked pty read cannot be assumed interruptible: waiting
// on it forever is what turns one lingering descendant into a wedged worker.
func waitOrTimeout(wg *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// ttyTerm picks the terminal type for a pty session: the launcher's, when it
// sent one that looks like a terminfo name, else a widely-supported default.
// Validated because it becomes an env var in the agent's environment.
func ttyTerm(requested string) string {
	if requested != "" && len(requested) <= 64 && validTerm.MatchString(requested) {
		return requested
	}
	return "xterm-256color"
}

// validTerm is the terminfo name charset: letters, digits, and -+._
var validTerm = regexp.MustCompile(`^[A-Za-z0-9._+-]+$`)

// exitCode extracts a process exit status; a signal death has no exit status,
// so it is reported as -1 and encoded as 255 on the wire.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ee.Exited() {
			return ee.ExitCode()
		}
		return -1
	}
	return 1
}

// shellJoin renders argv as a single shell command line, quoting every token —
// the same discipline BuildStartupCommand uses (core §6.1.2): config-derived
// parts (model flags, custom agent args, a free-form initial prompt) are
// untrusted DATA to be quoted, never interpolated raw.
func shellJoin(argv []string) string {
	quoted := make([]string, len(argv))
	for i, tok := range argv {
		quoted[i] = "'" + strings.ReplaceAll(tok, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}

// readEnvFile parses a KEY=VALUE env file (blank lines and #-comments
// skipped). Values are taken verbatim after the first '='.
func readEnvFile(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.Contains(line, "=") {
			continue
		}
		out = append(out, line)
	}
	return out, nil
}

var _ = worker.CheckpointRefForPolecat // keep the worker import meaningful across builds
