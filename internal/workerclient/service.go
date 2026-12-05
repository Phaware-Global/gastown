// Package workerclient implements the worker side of the socket execution
// provider (docs/design/remote-polecat-execution-socket.md): the persistent
// gt-worker-client service that accepts orchestrator control connections,
// opens polecat sessions (CSR over the connection, local relay, worktree,
// work container), runs each session's checkpoint loop + watchdog, and ends
// sessions on shutdown/teardown. It is the socket packaging of the same
// internal/worker building blocks gt-worker-agent uses.
//
// This increment covers the session service plus exec streaming (§4.3): a
// launcher attaches to a ready session, and the agent's stdio is piped over
// binary frames (see exec.go). The offline spool and container re-adoption
// after a service restart are later phases; sessions found in persisted state
// at startup are reported as "orphaned" for the daemon to reap and
// re-provision.
package workerclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/steveyegge/gastown/internal/constants"
	"github.com/steveyegge/gastown/internal/sockproto"
	"github.com/steveyegge/gastown/internal/version"
	"github.com/steveyegge/gastown/internal/worker"
)

// Config configures the worker service. TLS termination for TCP listeners is
// the caller's job (pass an already-TLS net.Listener to Serve); the service
// itself only implements the §3.3 unix pre-shared-token check.
type Config struct {
	// WorkerID is this machine's enrolled name, reported in hello_ack.
	WorkerID string
	// Token is the §3.3 pre-shared token. When non-empty, every connection
	// must open with an auth message carrying it (unix-socket mode).
	Token string
	// StateDir holds per-session state: worktrees/<rig>/<polecat>, identity
	// material, and sessions.json.
	StateDir string
	// ProxyURL is the host proxy base URL each session's relay dials.
	ProxyURL string
	// GTDir is the injected-gastown-bits dir bind-mounted into containers
	// (container mode only).
	GTDir string
	// MaxSessions caps concurrent sessions (§12 decision 1; default 1).
	MaxSessions int
	// ExecModes lists the modes this worker supports (default ["native"];
	// add "container" where docker exists).
	ExecModes []string
	// Docker reports a usable docker daemon (capabilities.docker).
	Docker bool
	// AgentEnvFile is an operator-managed KEY=VALUE file supplying worker-local
	// agent credentials (§8) — this provider's form of the externalized
	// agent-auth contract (core §7.1). Injected into the agent process
	// worker-side; never transmitted over the socket.
	AgentEnvFile string

	// CodesignIdentity names a keychain code-signing identity (macOS). When
	// set, a pushed binary for this machine is re-signed with it, under the
	// identifier com.gastown.<name>, before it replaces the installed one — so
	// the signature macOS privacy (TCC) grants are keyed to stays the same
	// across pushes. A push whose signing fails is refused. Empty: pushed
	// binaries are installed as received.
	CodesignIdentity string

	// DetachTimeout is how long an agent may run with no launcher attached
	// before it is ended (design exec-stream-reattach §4). 0 keeps the agent's
	// lifetime tied to its exec stream: a dropped stream cancels it.
	DetachTimeout time.Duration
	// ExecBuffer is how many bytes of an agent's most recent output the worker
	// keeps in memory per session (default 1 MiB).
	ExecBuffer int

	// RestartHook replaces the process exit that applies a pushed worker
	// binary. nil means os.Exit(0) — the supervisor (launchd KeepAlive,
	// systemd Restart) brings the new binary up. Tests set it so a test binary
	// does not exit.
	RestartHook func()

	Log *slog.Logger
}

// session is one live polecat session. All mutable fields below are guarded
// by Service.mu; bringUp runs on its own goroutine while the connection's
// read loop keeps serving, so writes here and reads in teardown/shutdown must
// hold the lock.
type session struct {
	summary sockproto.SessionSummary // State mutated under s.mu

	cancel      context.CancelFunc // stops the supervisor (graceful §9.3)
	buildCancel context.CancelFunc // aborts an in-flight bringUp (dropped conn / early teardown)
	relay       *worker.Relay
	workEnv     *worker.WorkEnv // nil in native mode
	worktree    string
	argvPaths   map[string]string // orchestrator path -> delivered local copy (agent files)
	exec        *agentExec        // the session's agent (nil when none); see agentexec.go
	replacing   bool              // a fresh attach is ending the previous exec: refuse other fresh attaches
	certWanted  bool              // SignCSR is awaiting a cert
	certTaken   bool              // a cert has been claimed for this session
	certID      string            // request id of the claimed cert message
	replaced    *orphan           // the orphan record this session's open replaced
	releasing   bool              // release_idle is judging the worktree: refuse new attaches
	tearingDown bool              // the session is ending (teardown or graceful shutdown): suppress a racing orphan insert and refuse new attaches
	stopping    bool              // the supervisor is stopping the session (any reason): refuse new attaches. Not tearingDown, which orphanSession reads as "teardown owns the cleanup"
	gone        bool              // the session has left s.sessions (teardown, orphan, failed bringup)

	// containerName is the work container's name in container mode, held from
	// session_open on so that no second live session can claim it.
	containerName string
	// stop asks the supervisor to end the session for a reason of the
	// service's own (capacity 1; see stopSession).
	stop chan worker.StopReason

	done      chan struct{} // closed when the supervisor has finished
	buildDone chan struct{} // closed when bringUp returns (success or fail)

	// certCh feeds the signed cert back into the in-flight bringup when the
	// orchestrator answers our csr message.
	certCh chan *sockproto.Message
}

// Service accepts control connections and manages sessions.
type Service struct {
	cfg Config
	log *slog.Logger

	mu       sync.Mutex
	sessions map[string]*session // by session id
	orphans  map[string]orphan
	// removing counts, by session id, the cleanups still removing an ended
	// session's resources. session_open refuses such an id: it would clone into
	// the same paths. A count, because a teardown of a restored orphan can
	// overlap the failed bringup that restored it. Guarded by mu.
	removing map[string]int
	// removeIdentity removes a failed bringup's identity directory. A field so
	// that tests can hold that cleanup open.
	removeIdentity func(dir string) error

	// persistMu serializes sessions.json writes so concurrent persists can't
	// rename out of order and strand a stale snapshot.
	persistMu sync.Mutex

	// containerPlatformCache memoizes the docker daemon's platform; it cannot
	// change without the daemon restarting. containerPlatformProbed records
	// that the probe RAN, so a failure is not retried on every handshake —
	// the probe is inline on the read loop and a hung daemon costs its full
	// timeout. Guarded by mu.
	containerPlatformCache    string
	containerPlatformProbedAt time.Time

	// restarting is set while a staged worker binary is being applied: the
	// process is about to exit for the supervisor, so no new session may start
	// and be abandoned mid-bringup. Guarded by mu.
	restarting bool

	// restartHook, when set, replaces the process exit that applies a pushed
	// worker binary — a test seam, since a test binary must not exit.
	restartHook func()

	// orphanHook, when set, is called at the very top of orphanSession before
	// it takes any lock — a test seam for driving the watchdog-vs-teardown
	// race deterministically. nil in production.
	orphanHook func()
	// orphanedHook, when set, is called as soon as orphanSession has released
	// s.mu, the first point at which the session id can be re-opened. Tests only.
	orphanedHook func()

	// stopWorkHook, when set, is called with the session id once a stopping
	// session's agent has been ended, before the supervisor takes the final
	// checkpoint — a test seam for observing that window. nil in production.
	stopWorkHook func(session string)

	// execHoldHook, when set, becomes every new exec's ring.onHold — a test
	// seam for observing output backing up behind a reader. nil in production.
	execHoldHook func(readPos uint64)
}

// orphan is the record of a session that stopped itself. ContainerID is the
// work container it left behind, so that tearing the orphan down removes that
// container and not whichever one now carries the polecat's name; a record
// written before the field existed has none.
type orphan struct {
	sockproto.SessionSummary
	ContainerID string `json:"container_id,omitempty"`
}

// New builds a Service and loads persisted session state: sessions recorded
// by a previous process are reported as orphaned (§7 — the daemon reaps and
// re-provisions; live re-adoption is a later phase).
func New(cfg Config) (*Service, error) {
	if cfg.StateDir == "" {
		return nil, fmt.Errorf("workerclient: state dir is required")
	}
	if cfg.ProxyURL == "" {
		return nil, fmt.Errorf("workerclient: proxy url is required")
	}
	if strings.HasPrefix(cfg.CodesignIdentity, "-") {
		return nil, fmt.Errorf("workerclient: codesign identity must name a keychain identity; %q is ad-hoc signing and does not keep privacy grants", cfg.CodesignIdentity)
	}
	// The host git runner takes absolute paths only.
	stateDir, err := filepath.Abs(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	cfg.StateDir = stateDir
	if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
		return nil, fmt.Errorf("workerclient: create state dir: %w", err)
	}
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = 1
	}
	if cfg.DetachTimeout < 0 {
		cfg.DetachTimeout = 0
	}
	if len(cfg.ExecModes) == 0 {
		cfg.ExecModes = []string{"native"}
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.RestartHook == nil {
		// Default: exit and let the supervisor restart us on the new binary.
		cfg.RestartHook = func() { os.Exit(0) }
	}
	s := &Service{
		cfg:         cfg,
		log:         cfg.Log,
		restartHook: cfg.RestartHook,
		sessions:    map[string]*session{},
		orphans:     map[string]orphan{},
		removing:    map[string]int{},

		removeIdentity: os.RemoveAll,
	}
	s.loadPersisted()
	return s, nil
}

// Serve accepts control connections until ctx is canceled. The listener is
// caller-supplied so TCP callers wrap it in mTLS (tls.NewListener with
// RequireAndVerifyClientCert) and unix callers pass the raw listener plus a
// Token.
func (s *Service) Serve(ctx context.Context, ln net.Listener) error {
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		nc, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				s.shutdownAll()
				return nil
			}
			return err
		}
		go s.handle(ctx, nc)
	}
}

// connState is per-connection: the codec plus a write mutex, because session
// bringup completes on a goroutine while the read loop keeps serving.
type connState struct {
	codec  *sockproto.Codec
	nc     net.Conn
	sendMu sync.Mutex
	// writeFailed is sticky: once a frame write has failed (a launcher that
	// stopped draining, a dead peer), every later write short-circuits instead
	// of burning another frameWriteTimeout. Guarded by sendMu.
	writeFailed bool

	// push is the in-flight push_binaries transfer on THIS connection, so two
	// orchestrators (or a retry after a drop) cannot interleave chunks into one
	// file. Touched only from the connection's own read loop.
	push     *pushState
	pushHash hash.Hash
}

func (c *connState) send(m *sockproto.Message) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	return c.codec.Send(m)
}

// frameWriteTimeout bounds a single frame write. A launcher that stops draining
// (killed pane, partition with no FIN/RST, full recv buffer) fills the socket
// send buffer; without a deadline the pump would block inside WriteFrame while
// HOLDING sendMu, the agent would block on its own stdout pipe, cmd.Wait would
// never return, and the session — the whole worker at MaxSessions=1 — would
// wedge permanently. A unix socket has no keepalive backstop, so this deadline
// is the only bound.
const frameWriteTimeout = 60 * time.Second

// writeFrame writes one §4.3 frame under the same lock as message sends, so a
// frame's header and payload can never interleave with another writer's.
func (c *connState) writeFrame(t sockproto.FrameType, payload []byte) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	return c.writeLocked(func() error { return sockproto.WriteFrame(c.nc, t, payload) })
}

// writeExit writes the terminal exit frame.
func (c *connState) writeExit(code int) error {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	return c.writeLocked(func() error { return sockproto.WriteExitFrame(c.nc, code) })
}

// writeLocked runs one deadline-bounded write. sendMu must be held.
func (c *connState) writeLocked(write func() error) error {
	if c.writeFailed {
		return errWriteFailed
	}
	_ = c.nc.SetWriteDeadline(time.Now().Add(frameWriteTimeout))
	defer func() { _ = c.nc.SetWriteDeadline(time.Time{}) }()
	err := write()
	if err != nil {
		c.writeFailed = true
	}
	return err
}

// errWriteFailed reports a write attempted after this connection's outbound
// half was already known dead.
var errWriteFailed = errors.New("exec stream: outbound half is dead")

// expireReads pushes the connection's read deadline into the past, unblocking
// a goroutine parked in a socket read. Writes are unaffected.
func (c *connState) expireReads() error {
	return c.nc.SetReadDeadline(time.Now().Add(-time.Second))
}

// frameReader returns the reader an exec stream must read frames from: the
// codec's BUFFERED reader, since bytes past the attach preamble line may
// already be buffered and would be lost by reading the raw conn.
func (c *connState) frameReader() io.Reader { return c.codec.Reader() }

func (s *Service) handle(ctx context.Context, nc net.Conn) {
	defer nc.Close()
	// A per-connection context: a dropped connection cancels its in-flight
	// bringups immediately (freeing the session slot) instead of leaving them
	// blocked for the full bringup timeout waiting for a cert that can never
	// arrive on the dead connection.
	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()
	c := &connState{codec: sockproto.NewCodec(nc), nc: nc}
	// A dropped connection mid-push leaves a .part file; drop it rather than
	// leave staging to grow with every retry.
	//
	// Connection close is also the moment a staged worker binary can be
	// applied: the orchestrator is no longer holding this connection, so
	// exiting for the supervisor costs nothing. (A teardown that empties the
	// worker is the other trigger.) Without this, a worker that is idle the
	// whole time — the operator `gt worker push-binaries` case — would sit on a
	// staged upgrade until its next session happened to end.
	defer func() {
		if c.push != nil {
			c.push.abort()
		}
		s.applyPendingIfIdle()
	}()

	authed := s.cfg.Token == ""
	helloed := false

	for {
		m, err := c.codec.Recv()
		if err != nil {
			return
		}
		// §3.3: in token mode, auth must be the first message.
		if !authed {
			if m.Type != sockproto.TypeAuth || m.Token != s.cfg.Token {
				_ = c.send(&sockproto.Message{Type: sockproto.TypeError, Code: "auth", Msg: "authentication required"})
				return
			}
			authed = true
			continue
		}
		if !helloed && m.Type != sockproto.TypeHello {
			_ = c.send(&sockproto.Message{Type: sockproto.TypeError, ID: m.ID, Code: "proto", Msg: "hello required first"})
			return
		}

		switch m.Type {
		case sockproto.TypeHello:
			if m.ProtoVersion != sockproto.ProtoVersion {
				_ = c.send(&sockproto.Message{Type: sockproto.TypeError, Code: "proto_version",
					Msg: fmt.Sprintf("worker speaks proto %d", sockproto.ProtoVersion)})
				return
			}
			helloed = true
			// Resolve the container platform ONCE: it probes docker, and the
			// digest below needs the same answer.
			containerPlatform := s.containerPlatform()
			_ = c.send(&sockproto.Message{
				Type:         sockproto.TypeHelloAck,
				ProtoVersion: sockproto.ProtoVersion,
				// The orchestrator compares this against its own to decide
				// whether to push binaries (§4.1). Without it there is nothing
				// to compare, and a worker drifts silently.
				GTVersion: version.GTVersion,
				WorkerID:  s.cfg.WorkerID,
				OS:        runtime.GOOS,
				Arch:      runtime.GOARCH,
				Capabilities: &sockproto.Capabilities{
					Docker:      s.cfg.Docker,
					ExecModes:   s.cfg.ExecModes,
					MaxSessions: s.cfg.MaxSessions,
					// The work container is a Linux container even here, so the
					// orchestrator must know which binaries to send for it —
					// and whether we already hold them, since an up-to-date
					// worker would otherwise never be sent any.
					ContainerPlatform: containerPlatform,
					ContainerClient:   s.containerClientDigest(containerPlatform),
					AgentFiles:        true,
				},
				Sessions: s.summaries(),
			})
		case sockproto.TypePing:
			_ = c.send(&sockproto.Message{Type: sockproto.TypePong, ID: m.ID})
		case sockproto.TypeDiscover:
			_ = c.send(&sockproto.Message{Type: sockproto.TypeSessions, ID: m.ID, Sessions: s.filtered(m.Rig, m.Polecat)})
		case sockproto.TypePushBinary:
			s.handlePushBinary(c, m)
		case sockproto.TypeSessionOpen:
			s.handleSessionOpen(connCtx, c, m)
		case sockproto.TypeCert:
			s.handleCert(c, m)
		case sockproto.TypeShutdown:
			s.handleShutdown(c, m)
		case sockproto.TypeAttach:
			// An exec stream takes over this connection (§4.3): after the ack
			// it carries only binary frames, so the control loop must not read
			// from it again.
			s.handleAttach(connCtx, c, m)
			return
		case sockproto.TypeTeardown:
			s.handleTeardown(c, m)
		case sockproto.TypeReleaseIdle:
			s.handleReleaseIdle(c, m)
		default:
			_ = c.send(&sockproto.Message{Type: sockproto.TypeError, ID: m.ID, Code: sockproto.CodeUnknown, Msg: "unknown message type " + m.Type})
		}
	}
}

// handleSessionOpen validates and starts session bringup. The reply to
// session_open is our csr (echoing its id); the cert message that follows
// feeds certCh, and bringup completes async, answering the CERT's id with
// session_ready or session_error.
func (s *Service) handleSessionOpen(ctx context.Context, c *connState, m *sockproto.Message) {
	// Validate the orchestrator-supplied identity fields BEFORE they reach any
	// filesystem or URL sink (the worker is a separate trust domain — HIGH).
	if err := validateSessionFields(m.Session, m.Rig, m.Polecat); err != nil {
		_ = c.send(&sockproto.Message{Type: sockproto.TypeSessionError, ID: m.ID, Session: m.Session, Code: "bad_request", Msg: err.Error()})
		return
	}
	if err := validateAgentFiles(m.Files); err != nil {
		_ = c.send(&sockproto.Message{Type: sockproto.TypeSessionError, ID: m.ID, Session: m.Session, Code: "bad_request", Msg: err.Error()})
		return
	}
	// Agent files land beside the session identity, which a work container
	// does not mount, and only a native session's argv is remapped to them.
	// A container session would start its agent on a settings path that does
	// not exist there, with no hooks and no error, so it is refused until the
	// files are delivered somewhere the container can read.
	if m.ExecMode == "container" && len(m.Files) > 0 {
		_ = c.send(&sockproto.Message{Type: sockproto.TypeSessionError, ID: m.ID, Session: m.Session, Code: "bad_request", Msg: "agent files are not delivered to a container session yet: the agent would start without its settings and hooks. Use exec_mode native where the rig allows it (network.mode sandboxed requires container mode, so such a rig cannot run this agent on a remote worker yet)"})
		return
	}
	if m.Branch != "" && !validBranch(m.Branch) {
		_ = c.send(&sockproto.Message{Type: sockproto.TypeSessionError, ID: m.ID, Session: m.Session, Code: "bad_request", Msg: fmt.Sprintf("branch %q is not a safe branch name", m.Branch)})
		return
	}
	modeOK := false
	for _, em := range s.cfg.ExecModes {
		if em == m.ExecMode {
			modeOK = true
		}
	}
	if !modeOK {
		_ = c.send(&sockproto.Message{Type: sockproto.TypeSessionError, ID: m.ID, Session: m.Session, Code: "exec_mode",
			Msg: fmt.Sprintf("exec_mode %q not supported (worker supports %v)", m.ExecMode, s.cfg.ExecModes)})
		return
	}

	s.mu.Lock()
	if s.restarting {
		// A staged worker binary is being applied: this process is about to
		// exit for its supervisor. Accepting a session now would abandon it
		// mid-bringup, so refuse with a code the orchestrator can retry against
		// the restarted worker.
		s.mu.Unlock()
		_ = c.send(&sockproto.Message{Type: sockproto.TypeSessionError, ID: m.ID, Session: m.Session,
			Code: "restarting", Msg: "worker is restarting onto a new binary; retry"})
		return
	}
	if _, live := s.sessions[m.Session]; live {
		s.mu.Unlock()
		_ = c.send(&sockproto.Message{Type: sockproto.TypeSessionError, ID: m.ID, Session: m.Session, Code: "exists", Msg: "session already live"})
		return
	}
	if s.removing[m.Session] > 0 {
		s.mu.Unlock()
		_ = c.send(&sockproto.Message{Type: sockproto.TypeSessionError, ID: m.ID, Session: m.Session, Code: "exists", Msg: "session is still being torn down; retry"})
		return
	}
	if len(s.sessions) >= s.cfg.MaxSessions {
		s.mu.Unlock()
		_ = c.send(&sockproto.Message{Type: sockproto.TypeSessionError, ID: m.ID, Session: m.Session, Code: "max_sessions",
			Msg: fmt.Sprintf("worker is at its session limit (%d)", s.cfg.MaxSessions)})
		return
	}
	// The work container's name is built from rig and polecat with "-", which
	// is legal in both, so two different session ids can map to one name. A
	// live session holding it must not have its container replaced; with this
	// check, whatever holds the name when bringup removes it is stale.
	containerName := ""
	if m.ExecMode == "container" {
		containerName = worker.WorkContainerName(m.Rig, m.Polecat)
		for _, other := range s.sessions {
			if other.containerName == containerName {
				s.mu.Unlock()
				_ = c.send(&sockproto.Message{Type: sockproto.TypeSessionError, ID: m.ID, Session: m.Session, Code: "container_name",
					Msg: fmt.Sprintf("work container name %s is held by live session %s", containerName, other.summary.Session)})
				return
			}
		}
	}
	sess := &session{
		summary: sockproto.SessionSummary{
			Session: m.Session, Rig: m.Rig, Polecat: m.Polecat,
			State: "starting", StartedAt: time.Now().UTC(),
			Branch: m.Branch,
		},
		containerName: containerName,
		stop:          make(chan worker.StopReason, 1),
		certCh:        make(chan *sockproto.Message, 1),
		done:          make(chan struct{}),
		buildDone:     make(chan struct{}),
	}
	s.sessions[m.Session] = sess
	if o, ok := s.orphans[m.Session]; ok {
		sess.replaced = &o
		delete(s.orphans, m.Session) // a re-opened identity replaces its orphan record
	}
	s.mu.Unlock()

	// nolint is reported here, on the goroutine: bringUp's teardown path uses a
	// context.Background deadline on purpose (see the comment at that call) —
	// deriving it from ctx would make container teardown a no-op exactly when it
	// is needed, because the session ending is what cancels ctx.
	go s.bringUp(ctx, c, m, sess) //nolint:gosec // G118: deliberate detached teardown context
}

// handleCert routes the signed cert to the in-flight bringup. The claim
// (certTaken) is made UNDER the lock before delivery, so exactly one cert is
// ever accepted for a session — a duplicate always gets unexpected_cert, with
// no receive→set-flag window for a second cert to slip through.
func (s *Service) handleCert(c *connState, m *sockproto.Message) {
	s.mu.Lock()
	sess := s.sessions[m.Session]
	ok := sess != nil && sess.certWanted && !sess.certTaken
	if ok {
		sess.certTaken = true // claim it now, under the lock
		sess.certID = m.ID
	}
	s.mu.Unlock()
	if !ok {
		_ = c.send(&sockproto.Message{Type: sockproto.TypeError, ID: m.ID, Session: m.Session, Code: "unexpected_cert", Msg: "session is not awaiting a cert"})
		return
	}
	// certWanted means SignCSR is at (or about to reach) the receive; certCh
	// has cap 1, so this send never blocks the read loop.
	sess.certCh <- m
}

// connSigner adapts the §4.2 CSR-over-the-connection exchange to the
// worker.Signer interface: SignCSR sends our csr (echoing the session_open
// id) and blocks until handleCert feeds the orchestrator's answer.
type connSigner struct {
	svc    *Service
	c      *connState
	sess   *session
	openID string
}

func (cs *connSigner) SignCSR(ctx context.Context, csrPEM []byte) (certPEM, caPEM []byte, err error) {
	// Mark the session as awaiting a cert BEFORE emitting the CSR, so any cert
	// that arrives is delivered here (handleCert gates delivery on certWanted).
	cs.svc.mu.Lock()
	cs.sess.certWanted = true
	cs.svc.mu.Unlock()

	if err := cs.c.send(&sockproto.Message{
		Type:    sockproto.TypeCSR,
		ID:      cs.openID,
		Session: cs.sess.summary.Session,
		CSRPEM:  string(csrPEM),
	}); err != nil {
		return nil, nil, err
	}
	select {
	case m := <-cs.sess.certCh:
		if m.CertPEM == "" || m.CAPEM == "" {
			return nil, nil, fmt.Errorf("workerclient: cert message missing cert or ca")
		}
		return []byte(m.CertPEM), []byte(m.CAPEM), nil
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
}

// bringUp is the §4.2 session bringup, run off the read loop: identity (CSR
// over the conn) → relay → worktree clone through the relay → work container
// (container mode) → checkpoint supervisor → session_ready.
func (s *Service) bringUp(ctx context.Context, c *connState, open *sockproto.Message, sess *session) {
	defer close(sess.buildDone)

	// Bringup is bounded (a stalled orchestrator or slow clone must not pin a
	// half-built session) AND cancelable by teardown/dropped-conn: ctx is the
	// per-connection context, and buildCancel lets an external teardown abort
	// this bringup immediately.
	buCtx, buCancel := context.WithTimeout(ctx, 5*time.Minute)
	defer buCancel()
	s.mu.Lock()
	sess.buildCancel = buCancel
	s.mu.Unlock()

	idDir := filepath.Join(s.cfg.StateDir, "identity", sess.summary.Session)
	var relayCancel context.CancelFunc

	// fail cleans up whatever this bringup started (it holds the only refs)
	// and drops the session — WITHOUT going through teardownSession, which
	// waits on buildDone and would deadlock here. Idempotent with a racing
	// external teardown, which returns early once it sees the session gone.
	fail := func(id, code string, err error) {
		s.log.Warn("session bringup failed", "session", sess.summary.Session, "code", code, "err", err)
		if relayCancel != nil {
			relayCancel()
		}
		s.mu.Lock()
		worktree := sess.worktree
		we := sess.workEnv
		// Once a cert has been claimed the orchestrator awaits the reply to
		// that request, and drops one to any other.
		if sess.certID != "" {
			id = sess.certID
		}
		// Before the session id is free: a re-open enrolls into this directory.
		_ = os.RemoveAll(idDir)
		delete(s.sessions, sess.summary.Session)
		sess.gone = true
		s.removing[sess.summary.Session]++
		// A bringup that never took the worktree leaves the orphan's as it was.
		// Restored in the same lock that drops the session, so that a teardown
		// arriving during this cleanup finds one of the two.
		if worktree == "" && sess.replaced != nil {
			s.orphans[sess.summary.Session] = *sess.replaced
		}
		s.mu.Unlock()
		if we != nil {
			// Deliberately detached from ctx: this teardown runs BECAUSE the
			// session ended, which usually means ctx is already canceled. A
			// ctx-derived deadline here would make Teardown a no-op and leak
			// the work container.
			tctx, tcancel := context.WithTimeout(context.Background(), time.Minute)
			_ = we.Teardown(tctx)
			tcancel()
		}
		if worktree != "" {
			s.removeWorktree(worktree)
		}
		_ = s.removeIdentity(idDir)
		s.doneRemoving(sess.summary.Session)
		s.persist()
		_ = c.send(&sockproto.Message{Type: sockproto.TypeSessionError, ID: id, Session: sess.summary.Session, Code: code, Msg: err.Error()})
	}

	// One definition of the CN, shared with the orchestrator that signs it: the
	// two must agree byte for byte or enrollment breaks (or worse, issues a
	// cert the authz layer reads as a different polecat).
	cn := worker.PolecatCN(sess.summary.Rig, sess.summary.Polecat)
	signer := &connSigner{svc: s, c: c, sess: sess, openID: open.ID}
	id, err := worker.EnsureIdentity(buCtx, idDir, cn, signer)
	if err != nil {
		fail(open.ID, "identity", err)
		return
	}

	// The final session_ready/session_error must echo the id of the LAST
	// request the orchestrator is awaiting a reply to: the cert message when a
	// CSR exchange happened, or the session_open itself when EnsureIdentity
	// reused an existing cert (no CSR). Getting this wrong hangs the backend,
	// which drops any reply whose id doesn't match its in-flight request.
	replyID := open.ID
	s.mu.Lock()
	if sess.certID != "" {
		replyID = sess.certID
	}
	s.mu.Unlock()

	relay, err := worker.NewRelay(s.cfg.ProxyURL, id)
	if err != nil {
		fail(replyID, "relay", err)
		return
	}
	s.mu.Lock()
	sess.relay = relay
	s.mu.Unlock()
	relayCtx, rc := context.WithCancel(context.Background())
	relayCancel = rc
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		if err := relay.Serve(relayCtx, "127.0.0.1:0"); err != nil {
			s.log.Warn("session relay", "session", sess.summary.Session, "err", err)
		}
	}()
	var relayAddr net.Addr
	for i := 0; i < 100 && relayAddr == nil; i++ {
		relayAddr = relay.Addr()
		if relayAddr == nil {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if relayAddr == nil {
		fail(replyID, "relay", fmt.Errorf("relay did not bind"))
		return
	}
	relayURL := "http://" + relayAddr.String()

	// Worktree: cloned THROUGH the relay from the host .repo.git, so origin
	// already points at the control plane for checkpoint pushes (§5, §7). The
	// identity fields were validated at session_open; underRoot is defense in
	// depth so the join can never escape the state dir.
	worktree := filepath.Join(s.cfg.StateDir, "worktrees", sess.summary.Rig, sess.summary.Polecat)
	if err := underRoot(s.cfg.StateDir, worktree); err != nil {
		fail(replyID, "worktree", err)
		return
	}
	// Container mode: remove whatever still holds this polecat's container
	// name BEFORE the worktree is replaced. A container left by an earlier
	// session whose stop failed may still be running with that directory
	// mounted, and must not write into the new clone. If it cannot be removed
	// the bringup stops here, with the worktree as it was (sess.worktree is
	// still unset, so fail does not remove it).
	if open.ExecMode == "container" {
		if err := worker.RemoveWorkContainer(buCtx, "", sess.summary.Rig, sess.summary.Polecat); err != nil {
			fail(replyID, "workenv", err)
			return
		}
	}
	// The clone replaces what is there, which is the only copy of anything an
	// earlier session of this polecat never pushed. Refuse while it holds any;
	// sess.worktree is still unset, so fail leaves it alone.
	checkCtx, checkCancel := context.WithTimeout(buCtx, unsavedCheckTimeout)
	unsaved, err := worker.UnsavedWork(checkCtx, worktree)
	checkCancel()
	if err != nil {
		unsaved = "worktree state unknown: " + err.Error()
	}
	if unsaved != "" {
		code := sockproto.CodeUnsavedWork
		if sess.replaced != nil {
			code = sockproto.CodeOrphanedUnsavedWork
		}
		fail(replyID, code, fmt.Errorf("%s in %s", unsaved, worktree))
		return
	}
	s.mu.Lock()
	sess.worktree = worktree
	s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(worktree), 0755); err != nil {
		fail(replyID, "worktree", err)
		return
	}
	s.removeWorktree(worktree) // replace any stale tree (re-adoption is a later phase)
	cloneURL := relayURL + "/v1/git/" + url.PathEscape(sess.summary.Rig)
	if out, err := exec.CommandContext(buCtx, "git", "clone", "--", cloneURL, worktree).CombinedOutput(); err != nil {
		fail(replyID, "clone", fmt.Errorf("git clone via relay: %v: %s", err, strings.TrimSpace(string(out))))
		return
	}
	// Land the worktree on the polecat's work branch. The host creates it in
	// the rig repo before the session starts, so it is normally a remote
	// branch to track; one the host repo does not have is created here. -B
	// rather than -b: the clone has no work of its own, and the branch asked
	// for can be the one the clone is already on (its default branch).
	if open.Branch != "" {
		args := []string{"-C", worktree, "checkout", "-B", open.Branch}
		if exec.CommandContext(buCtx, "git", "-C", worktree, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+open.Branch).Run() == nil {
			args = append(args, "--track", "origin/"+open.Branch)
		}
		if out, err := exec.CommandContext(buCtx, "git", args...).CombinedOutput(); err != nil {
			fail(replyID, "checkout", fmt.Errorf("git checkout %s: %v: %s", open.Branch, err, strings.TrimSpace(string(out))))
			return
		}
	}
	// After the checkout: git will not set up tracking against a ref that a
	// negative refspec names.
	if err := useUpstreamTrackingRefs(buCtx, worktree, open.Branch); err != nil {
		fail(replyID, "upstream refs", err)
		return
	}
	if open.Branch != "" {
		if err := useRemoteWorkRef(buCtx, worktree, open.Branch); err != nil {
			fail(replyID, "work ref", err)
			return
		}
	}

	// Agent files (the agent's settings): stored beside the session identity,
	// so every path that drops the identity drops them too. The orchestrator's
	// path is only ever a lookup key — the file name on disk is ours.
	if len(open.Files) > 0 {
		filesDir := filepath.Join(idDir, "agent-files")
		if err := os.MkdirAll(filesDir, 0700); err != nil {
			fail(replyID, "files", err)
			return
		}
		argvPaths := make(map[string]string, len(open.Files))
		keys := make([]string, 0, len(open.Files))
		for k := range open.Files {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for i, k := range keys {
			local := filepath.Join(filesDir, fmt.Sprintf("%d.json", i))
			if err := os.WriteFile(local, []byte(open.Files[k]), 0600); err != nil {
				fail(replyID, "files", err)
				return
			}
			argvPaths[k] = local
		}
		s.mu.Lock()
		sess.argvPaths = argvPaths
		s.mu.Unlock()
	}

	// Container mode: prepare the idle work container (§6.1.2 via the shared
	// WorkEnv). Native mode has nothing to prepare here.
	if open.ExecMode == "container" {
		_, portStr, _ := net.SplitHostPort(relayAddr.String())
		port := 0
		fmt.Sscanf(portStr, "%d", &port)
		gtDir, proxyClient, err := s.containerInject()
		if err != nil {
			fail(replyID, "inject", err)
			return
		}
		we, err := worker.NewWorkEnv(worker.WorkEnvConfig{
			Rig:         sess.summary.Rig,
			Polecat:     sess.summary.Polecat,
			Session:     sess.summary.Session,
			Image:       open.Image,
			Worktree:    worktree,
			GTDir:       gtDir,
			ProxyClient: proxyClient,
			Sandboxed:   open.NetworkMode == "sandboxed",
			RelayPort:   port,
		})
		if err == nil {
			s.mu.Lock()
			sess.workEnv = we
			s.mu.Unlock()
			err = we.Prepare(buCtx)
		}
		if err != nil {
			fail(replyID, "workenv", err)
			return
		}
	}

	// Checkpoint supervisor (§9.2, §9.5). The relay must outlive the
	// supervisor (its final flush pushes through it) — relayCancel runs after
	// sup.Run returns, mirroring gt-worker-agent's ordering.
	interval := 5 * time.Minute
	if open.CheckpointInterval != "" {
		if d, err := time.ParseDuration(open.CheckpointInterval); err == nil && d > 0 {
			interval = d
		}
	}
	var maxRuntime time.Duration
	if open.MaxRuntime != "" {
		if d, err := time.ParseDuration(open.MaxRuntime); err == nil && d > 0 {
			maxRuntime = d
		}
	}
	supCfg := worker.SupervisorConfig{
		Checkpointer: &worker.Checkpointer{
			Worktree:  worktree,
			GitDir:    s.checkpointGitDir(worktree),
			Ref:       worker.CheckpointRefForPolecat(sess.summary.Polecat),
			RemoteURL: cloneURL,
			Debounce:  2 * time.Second,
			Log:       s.log.With("session", sess.summary.Session),
		},
		Interval:   interval,
		MaxRuntime: maxRuntime,
		StopWork:   func(ctx context.Context) error { return s.stopWork(ctx, sess) },
		Stop:       sess.stop,
		Log:        s.log,
	}
	sup := worker.NewSupervisor(supCfg)
	// supCancel is not deferred on purpose: the supervisor outlives this call.
	// It is stored in sess.cancel under the lock below and invoked by teardown /
	// shutdown, which is the only thing that may stop a running session.
	supCtx, supCancel := context.WithCancel(context.Background()) //nolint:gosec // G118: cancel is stored in sess.cancel and called by teardown
	s.mu.Lock()
	sess.cancel = supCancel
	s.mu.Unlock()
	go func() {
		defer close(sess.done)
		reason := sup.Run(supCtx)
		relayCancel()
		<-relayDone
		s.log.Info("session supervisor stopped", "session", sess.summary.Session, "reason", reason)
		// A watchdog stop (max-runtime / dead-man) orphans the session (§7):
		// the machine keeps running, the daemon reaps on next contact. A
		// StopInterrupted came from teardown/shutdown, which do their own
		// cleanup — don't re-insert an orphan for a session being torn down.
		if reason != worker.StopInterrupted {
			s.orphanSession(sess)
		}
	}()

	s.mu.Lock()
	sess.summary.State = "ready"
	sess.summary.IdleSince = time.Now().UTC()
	s.mu.Unlock()
	s.persist()

	_ = c.send(&sockproto.Message{
		Type:      sockproto.TypeSessionReady,
		ID:        replyID,
		Session:   sess.summary.Session,
		RelayAddr: relayAddr.String(),
	})
}

// handleShutdown runs the graceful §9.3 sequence for a session: cancel the
// supervisor (StopWork → final flush) and confirm.
func (s *Service) handleShutdown(c *connState, m *sockproto.Message) {
	s.mu.Lock()
	sess := s.sessions[m.Session]
	s.mu.Unlock()
	if sess == nil {
		_ = c.send(&sockproto.Message{Type: sockproto.TypeError, ID: m.ID, Session: m.Session, Code: "no_session", Msg: "no live session"})
		return
	}
	// Abort an in-flight bringup rather than wait for it: handleShutdown runs
	// synchronously on the connection read loop, and a still-enrolling bringup
	// is parked in SignCSR waiting for a cert that only THIS read loop can
	// deliver — waiting here would deadlock the whole connection until the
	// bringup timeout. A session that never reached ready has no worktree to
	// flush anyway. (Matches teardownSession's cancel-then-wait.)
	s.mu.Lock()
	if sess.buildCancel != nil {
		sess.buildCancel()
	}
	s.mu.Unlock()
	<-sess.buildDone
	s.mu.Lock()
	cancel := sess.cancel
	_, live := s.sessions[m.Session]
	s.mu.Unlock()
	if !live || cancel == nil {
		_ = c.send(&sockproto.Message{Type: sockproto.TypeError, ID: m.ID, Session: m.Session, Code: "no_session", Msg: "no live session"})
		return
	}
	// The session's agent must stop BEFORE the supervisor's final flush, or the
	// checkpoint captures a tree the agent is still writing to. That is the
	// supervisor's StopWork (stopWork), which ends and reaps the agent before
	// the flush. tearingDown makes an attach refused from here on: a graceful
	// shutdown ends the session, so there is nothing left to attach to.
	s.mu.Lock()
	sess.tearingDown = true
	s.mu.Unlock()
	cancel()
	<-sess.done
	_ = c.send(&sockproto.Message{
		Type:          sockproto.TypeShutdownComplete,
		ID:            m.ID,
		Session:       m.Session,
		CheckpointRef: worker.CheckpointRefForPolecat(sess.summary.Polecat),
	})
}

// handleTeardown ends the session and leaves the machine as if it never ran
// (§6): stop everything, remove the worktree (by default), shred identity,
// drop state.
func (s *Service) handleTeardown(c *connState, m *sockproto.Message) {
	clean := m.CleanWorktree == nil || *m.CleanWorktree

	s.mu.Lock()
	sess := s.sessions[m.Session]
	orphan, wasOrphan := s.orphans[m.Session]
	delete(s.orphans, m.Session)
	if sess == nil && wasOrphan {
		s.removing[m.Session]++
	}
	s.mu.Unlock()

	if sess == nil {
		if wasOrphan {
			// Tearing down an already-orphaned session: its relay is stopped
			// and identity shredded, but an orphan KEEPS its worktree and (in
			// container mode) its stopped work container — the watchdog dropped
			// the WorkEnv handle. Remove the container by the ID the orphan
			// record kept — the polecat's container NAME may by now belong to a
			// later session — and the worktree by its deterministic path. A
			// record without an ID leaves its container to the next bringup.
			if orphan.ContainerID != "" {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				if err := worker.RemoveContainer(ctx, "", orphan.ContainerID); err != nil {
					s.log.Warn("remove orphaned work container", "session", m.Session, "err", err)
				}
				cancel()
			}
			if clean {
				wt := filepath.Join(s.cfg.StateDir, "worktrees", orphan.Rig, orphan.Polecat)
				if err := underRoot(s.cfg.StateDir, wt); err == nil {
					s.removeWorktree(wt)
				} else {
					s.log.Warn("refusing to remove worktree outside state dir", "session", m.Session, "err", err)
				}
			}
			_ = os.RemoveAll(filepath.Join(s.cfg.StateDir, "identity", m.Session))
			s.persist()
			// Before the reply: the caller may re-open as soon as it has it.
			s.doneRemoving(m.Session)
			_ = c.send(&sockproto.Message{Type: sockproto.TypeTeardownComplete, ID: m.ID, Session: m.Session})
			return
		}
		_ = c.send(&sockproto.Message{Type: sockproto.TypeError, ID: m.ID, Session: m.Session, Code: "no_session", Msg: "no such session"})
		return
	}
	s.teardownSession(sess, clean)
	_ = c.send(&sockproto.Message{Type: sockproto.TypeTeardownComplete, ID: m.ID, Session: m.Session})
}

// doneRemoving ends one cleanup counted in s.removing. The id can be opened
// again once none is left.
func (s *Service) doneRemoving(id string) {
	s.mu.Lock()
	if s.removing[id]--; s.removing[id] <= 0 {
		delete(s.removing, id)
	}
	s.mu.Unlock()
}

// teardownSession is the §6 cleanup: supervisor down, container removed,
// relay stopped, worktree (optionally) removed, identity shredded, state
// dropped. It first ABORTS any in-flight bringup and waits for it to finish,
// so it never races bringUp's field writes or cleans up mid-build.
// applyPendingIfIdle is called after a session ends: a worker binary staged
// while work was in flight lands at the first safe moment, rather than waiting
// for the orchestrator to push again.
func (s *Service) applyPendingIfIdle() { s.ApplyPendingWorkerClient() }

func (s *Service) teardownSession(sess *session, cleanWorktree bool) {
	// tearingDown suppresses a racing watchdog orphanSession insert; buildCancel
	// aborts an in-flight bringup so we never race its field writes.
	s.mu.Lock()
	sess.tearingDown = true
	if sess.buildCancel != nil {
		sess.buildCancel()
	}
	s.mu.Unlock()
	<-sess.buildDone

	// bringUp has returned; read its now-stable fields under the lock. If it
	// failed OR the watchdog orphaned it concurrently, the session is gone from
	// s.sessions — remove any orphan record it left so no phantom remains.
	s.mu.Lock()
	_, live := s.sessions[sess.summary.Session]
	cancel := sess.cancel
	workEnv := sess.workEnv
	relay := sess.relay
	worktree := sess.worktree
	s.mu.Unlock()
	if !live {
		// bringUp failed (it cleaned up its own partial state) OR the watchdog
		// orphaned the session while we waited on buildDone. Either way finish
		// the cleanup: remove any orphan record and its resources so nothing
		// leaks and no phantom survives on disk.
		s.mu.Lock()
		_, orphaned := s.orphans[sess.summary.Session]
		delete(s.orphans, sess.summary.Session)
		if orphaned {
			s.removing[sess.summary.Session]++
		}
		s.mu.Unlock()
		if orphaned {
			defer s.doneRemoving(sess.summary.Session)
			if workEnv != nil {
				ctx, c := context.WithTimeout(context.Background(), time.Minute)
				_ = workEnv.Teardown(ctx)
				c()
			}
			if cleanWorktree && worktree != "" {
				s.removeWorktree(worktree)
			}
			_ = os.RemoveAll(filepath.Join(s.cfg.StateDir, "identity", sess.summary.Session))
			s.persist()
		}
		return
	}

	// Stopping the supervisor ends the session's agent first (stopWork):
	// otherwise a native agent keeps running while we RemoveAll its worktree
	// out from under it.
	if cancel != nil {
		cancel()
		<-sess.done
	}
	if workEnv != nil {
		ctx, c := context.WithTimeout(context.Background(), time.Minute)
		if err := workEnv.Teardown(ctx); err != nil {
			s.log.Warn("work container teardown", "session", sess.summary.Session, "err", err)
		}
		c()
	}
	if relay != nil {
		_ = relay.Close()
	}
	if cleanWorktree && worktree != "" {
		s.removeWorktree(worktree)
	}
	_ = os.RemoveAll(filepath.Join(s.cfg.StateDir, "identity", sess.summary.Session))

	s.mu.Lock()
	delete(s.sessions, sess.summary.Session)
	sess.gone = true
	// Also drop any orphan the watchdog's orphanSession inserted while we were
	// blocked on <-sess.done above: the supervisor goroutine calls
	// orphanSession BEFORE closing done, so by now its insert (if any) has
	// happened and this delete deterministically removes the phantom.
	delete(s.orphans, sess.summary.Session)
	s.mu.Unlock()
	s.persist()
	// A worker binary staged while this session was running can land now.
	s.applyPendingIfIdle()
}

// stopWork is every session's StopWork: what the supervisor runs, for any stop
// reason, before its final checkpoint flush. It fences the session against
// new attaches, runs the exec's end routine to completion, and in container
// mode then stops the work container. An error tells the supervisor the
// worktree may still have a writer, so the flush keeps its debounce.
func (s *Service) stopWork(ctx context.Context, sess *session) error {
	s.mu.Lock()
	sess.stopping = true
	x := sess.exec
	workEnv := sess.workEnv
	s.mu.Unlock()

	var err error
	if x != nil {
		// A routine that already failed is not rerun: end returns its error.
		err = x.end()
		s.releaseExec(x, err)
	}
	if workEnv != nil {
		// docker stop escalates to KILL, so a stopped container has no writer
		// whatever the end routine could establish.
		err = workEnv.StopWork(ctx)
	}
	if s.stopWorkHook != nil {
		s.stopWorkHook(sess.summary.Session)
	}
	return err
}

// stopSession asks the session's supervisor to stop it with reason: StopWork,
// final flush, then the orphan path. A session that is already stopping is
// left to it.
func (s *Service) stopSession(sess *session, reason worker.StopReason) {
	select {
	case sess.stop <- reason:
	default:
	}
}

// orphanSession moves a self-stopped session (watchdog) into the orphan set.
// Called from the supervisor goroutine after bringUp has published its fields,
// so a plain locked read is safe. The relay is stopped and the session cert
// shredded: an orphan is dead (re-adoption is a later phase), so a
// re-provision of the same identity re-enrolls with a fresh cert.
func (s *Service) orphanSession(sess *session) {
	if s.orphanHook != nil {
		s.orphanHook()
	}
	// The tearingDown check and the session→orphan move happen in ONE critical
	// section so a concurrent teardown cannot observe live==true and then have
	// this insert land behind its back. If a teardown is in progress it OWNS
	// the full cleanup — leave the session in place (do NOT delete it) so
	// teardown's live-read still sees it and removes worktree/container/state;
	// deleting here would route teardown into its no-op !live path and leak
	// those resources.
	s.mu.Lock()
	if sess.tearingDown {
		s.mu.Unlock()
		return
	}
	relay := sess.relay
	// Shred the session cert so a re-provision re-enrolls with a fresh one.
	// Before the session id is free: a re-open enrolls into this directory.
	_ = os.RemoveAll(filepath.Join(s.cfg.StateDir, "identity", sess.summary.Session))
	delete(s.sessions, sess.summary.Session)
	sess.gone = true
	o := orphan{SessionSummary: sess.summary}
	o.State = "orphaned"
	o.Exec, o.ExecStartedAt = "", time.Time{}
	if sess.workEnv != nil {
		o.ContainerID = sess.workEnv.ContainerID()
	}
	s.orphans[o.Session] = o
	s.mu.Unlock()
	if s.orphanedHook != nil {
		s.orphanedHook()
	}

	// An orphan is dead (re-adoption is a later phase): stop its relay.
	if relay != nil {
		_ = relay.Close()
	}
	s.persist()
}

// shutdownAll flushes every live session on service stop (§7: local SIGTERM
// triggers the same flush across all sessions).
func (s *Service) shutdownAll() {
	s.mu.Lock()
	var live []*session
	for _, sess := range s.sessions {
		live = append(live, sess)
	}
	s.mu.Unlock()
	for _, sess := range live {
		<-sess.buildDone // let an in-flight bringup finish before stopping it
		s.mu.Lock()
		cancel := sess.cancel
		s.mu.Unlock()
		if cancel != nil {
			cancel()
			<-sess.done
		}
	}
	s.persist()
}

// summaries returns all sessions (live + orphaned) for hello_ack.
func (s *Service) summaries() []sockproto.SessionSummary {
	return s.filtered("", "")
}

// filtered returns sessions matching the discover filters.
func (s *Service) filtered(rig, polecat string) []sockproto.SessionSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []sockproto.SessionSummary
	add := func(sum sockproto.SessionSummary) {
		if rig != "" && sum.Rig != rig {
			return
		}
		if polecat != "" && sum.Polecat != polecat {
			return
		}
		out = append(out, sum)
	}
	for _, sess := range s.sessions {
		add(sess.summary)
	}
	for _, o := range s.orphans {
		add(o.SessionSummary)
	}
	return out
}

// ---- persisted state (sessions.json) ----

func (s *Service) stateFile() string {
	return filepath.Join(s.cfg.StateDir, "sessions.json")
}

// persist writes the current session set. Sessions are persisted so a
// service restart can report them (as orphans, until re-adoption lands).
//
// The whole snapshot-and-write is serialized under persistMu: two concurrent
// persists must not rename out of order (which could leave a stale snapshot
// on disk even after the in-memory maps are empty). Because the snapshot is
// taken WHEN persist runs (not when it was called), the last persist to run
// always reflects the latest map state.
func (s *Service) persist() {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	s.mu.Lock()
	all := []orphan{} // non-nil → empty marshals as [] not null
	for _, sess := range s.sessions {
		o := orphan{SessionSummary: sess.summary}
		if sess.workEnv != nil {
			o.ContainerID = sess.workEnv.ContainerID()
		}
		all = append(all, o)
	}
	for _, o := range s.orphans {
		all = append(all, o)
	}
	s.mu.Unlock()
	data, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return
	}
	tmp := s.stateFile() + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		s.log.Warn("persist sessions", "err", err)
		return
	}
	if err := os.Rename(tmp, s.stateFile()); err != nil {
		s.log.Warn("persist sessions", "err", err)
	}
}

// loadPersisted reads sessions.json; anything recorded by a previous process
// is orphaned (its supervisor/relay/container handles are gone).
func (s *Service) loadPersisted() {
	data, err := os.ReadFile(s.stateFile())
	if err != nil {
		return
	}
	var all []orphan
	if err := json.Unmarshal(data, &all); err != nil {
		s.log.Warn("corrupt sessions.json ignored", "err", err)
		return
	}
	for _, o := range all {
		o.State = "orphaned"
		o.Exec, o.ExecStartedAt = "", time.Time{}
		s.orphans[o.Session] = o
	}
}

// checkpointGitDir is the host-owned repository for the checkpoints of the
// worktree at <state>/worktrees/<rig>/<polecat>. It is kept under
// <state>/checkpoints, which no polecat's worktree path reaches and no work
// container mounts.
func (s *Service) checkpointGitDir(worktree string) string {
	rig, polecat := filepath.Base(filepath.Dir(worktree)), filepath.Base(worktree)
	return filepath.Join(s.cfg.StateDir, "checkpoints", rig, polecat+".git")
}

// removeWorktree removes a session's worktree and its checkpoint repository.
func (s *Service) removeWorktree(worktree string) {
	_ = os.RemoveAll(worktree)
	_ = os.RemoveAll(s.checkpointGitDir(worktree))
}

// useUpstreamTrackingRefs makes the clone's origin/* the host's own origin/*
// (refs/remotes/origin/* in the rig repo) instead of the host's local heads.
//
// Host fetches keep the rig repo's remote-tracking refs current; nothing
// advances its local heads, so refs/heads/<default> there is as old as the
// rig. A plain clone maps those heads to origin/*, and an agent that diffs
// or rebases against origin/<default> would work against that old commit.
//
// The one host head the clone still needs is branch, the polecat's own, which
// the host creates locally before the session starts. It keeps its place at
// origin/<branch>; a negative refspec keeps an upstream copy of the same name
// from being fetched to the same ref, which git refuses. origin/HEAD is
// left out too: the clone's is a symref, and a fetch would write through it.
//
// The clone also made a local default branch from the host's head, tracking
// refs/heads/<default>, which no refspec maps any more. It is moved to
// origin/<default> and set to track it, so `git rebase <default>` or a pull
// on it uses the same commit as origin/<default>. When the polecat's branch
// is the default branch it tracks the host's head and is left alone.
//
// All of this depends on the host having refs/remotes/origin/<default>. A rig
// repo without it (one re-cloned and not fetched since) has only its heads to
// offer, so the clone is left exactly as git made it. So is one whose default
// branch cannot be read or has a name that is unsafe in git's argv.
func useUpstreamTrackingRefs(ctx context.Context, worktree, branch string) error {
	out, err := exec.CommandContext(ctx, "git", "-C", worktree, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD").Output()
	def := strings.TrimPrefix(strings.TrimSpace(string(out)), "origin/")
	if err != nil || !validBranch(def) {
		return nil
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", worktree, "ls-remote", "--quiet", "--exit-code", "origin", "refs/remotes/origin/"+def).CombinedOutput(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 2 { // no such ref
			return nil
		}
		return fmt.Errorf("git ls-remote: %v: %s", err, strings.TrimSpace(string(out)))
	}
	steps := [][]string{
		{"config", "remote.origin.fetch", "+refs/remotes/origin/*:refs/remotes/origin/*"},
		{"config", "--add", "remote.origin.fetch", "^refs/remotes/origin/HEAD"},
	}
	// After the clone, origin/<branch> exists exactly when the host has the head.
	if branch != "" && exec.CommandContext(ctx, "git", "-C", worktree, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch).Run() == nil {
		steps = append(steps,
			[]string{"config", "--add", "remote.origin.fetch", "+refs/heads/" + branch + ":refs/remotes/origin/" + branch},
			[]string{"config", "--add", "remote.origin.fetch", "^refs/remotes/origin/" + branch},
		)
	}
	// --prune drops the origin/* refs the clone made from other host heads,
	// which no later fetch would update.
	steps = append(steps, []string{"fetch", "--quiet", "--prune", "origin"})
	for _, args := range steps {
		if out, err := exec.CommandContext(ctx, "git", append([]string{"-C", worktree}, args...)...).CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(string(out)))
		}
	}
	if def == branch {
		return nil
	}
	args := []string{"branch", "--quiet", "--force", "--track", def, "origin/" + def}
	if branch == "" { // no polecat branch: the worktree is on the default branch
		args = []string{"checkout", "--quiet", "-B", def, "--track", "origin/" + def}
	}
	if out, err := exec.CommandContext(ctx, "git", append([]string{"-C", worktree}, args...)...).CombinedOutput(); err != nil {
		return fmt.Errorf("git %s %s: %v: %s", args[0], def, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// useRemoteWorkRef points the clone's pushes for branch at the host's work ref
// (constants.RemoteWorkRef) and resumes from it when it already exists.
//
// The host has branch checked out in the polecat's host worktree, so a push to
// refs/heads/<branch> is refused there — and must be: a push that updated
// that worktree would put this machine's files, hooks included, onto the host.
// With the push refspec set, a plain `git push origin` sends the branch to
// its work ref instead. The matching fetch refspec gives the work ref a
// remote-tracking ref, which is what --force-with-lease checks against.
//
// A work ref that already exists holds what an earlier session of this
// polecat pushed (the clone is replaced on every bringup), so the branch
// starts from it rather than from the branch's start point.
func useRemoteWorkRef(ctx context.Context, worktree, branch string) error {
	workRef := constants.RemoteWorkRef(branch)
	tracking := "refs/remotes/origin-work/" + branch
	for _, args := range [][]string{
		{"config", "remote.origin.push", "refs/heads/" + branch + ":" + workRef},
		// A pattern, not the one ref: fetching a named ref that does not
		// exist yet is an error, a pattern that matches nothing is not.
		{"config", "--add", "remote.origin.fetch", "+" + constants.RemoteWorkRefPrefix + "*:refs/remotes/origin-work/*"},
		{"fetch", "--quiet", "origin"},
	} {
		if out, err := exec.CommandContext(ctx, "git", append([]string{"-C", worktree}, args...)...).CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(string(out)))
		}
	}
	if exec.CommandContext(ctx, "git", "-C", worktree, "rev-parse", "--verify", "--quiet", tracking).Run() != nil {
		return nil // nothing pushed yet
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", worktree, "reset", "--hard", "--quiet", tracking).CombinedOutput(); err != nil {
		return fmt.Errorf("resuming from %s: %v: %s", workRef, err, strings.TrimSpace(string(out)))
	}
	return nil
}
