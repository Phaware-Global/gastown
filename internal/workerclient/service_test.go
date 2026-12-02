package workerclient

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/constants"
	"github.com/steveyegge/gastown/internal/execution"
	"github.com/steveyegge/gastown/internal/proxy"
	"github.com/steveyegge/gastown/internal/socket"
	"github.com/steveyegge/gastown/internal/sockproto"
	"github.com/steveyegge/gastown/internal/worker"
)

// git runs git in dir, failing the test on error.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// startProxy runs a real proxy server with a rig repo, returning
// (proxyURL, ca, townRoot).
func startProxy(t *testing.T) (string, *proxy.CA, string) {
	t.Helper()
	townRoot := t.TempDir()
	// Host-side rig repo the worker clones through the relay.
	rigRepo := filepath.Join(townRoot, "demo", ".repo.git")
	require.NoError(t, os.MkdirAll(filepath.Dir(rigRepo), 0755))
	git(t, townRoot, "init", "--bare", rigRepo)
	seed := t.TempDir()
	git(t, seed, "clone", rigRepo, filepath.Join(seed, "wt"))
	wt := filepath.Join(seed, "wt")
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v1\n"), 0644))
	git(t, wt, "add", "main.go")
	git(t, wt, "commit", "-m", "initial")
	git(t, wt, "push", "origin", "HEAD")

	ca, err := proxy.GenerateCA(t.TempDir())
	require.NoError(t, err)
	srv, err := proxy.New(proxy.Config{
		ListenAddr:      "127.0.0.1:0",
		AllowedCommands: []string{"echo"},
		TownRoot:        townRoot,
	}, ca)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { srv.Start(ctx) }() //nolint:errcheck

	var addr string
	require.Eventually(t, func() bool {
		if a := srv.Addr(); a != nil {
			addr = a.String()
			return true
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	return "https://" + addr, ca, townRoot
}

// caSigner implements socket.Signer with the real proxy CA (what the daemon
// does in production, via SignPolecatCSR).
type caSigner struct{ ca *proxy.CA }

func (s *caSigner) SignSessionCSR(_ context.Context, csrPEM []byte, rig, polecat string) ([]byte, []byte, time.Time, error) {
	certPEM, err := s.ca.SignPolecatCSR(csrPEM, worker.PolecatCN(rig, polecat), 0)
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	return certPEM, s.ca.CertPEM, time.Now().Add(proxy.DefaultRemoteCertTTL), nil
}

// startService runs the worker service on a short unix socket.
func startService(t *testing.T, proxyURL string, cfgMut ...func(*Config)) (addr string, svc *Service) {
	t.Helper()
	dir, err := os.MkdirTemp("", "gtwc")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "w.sock")

	cfg := Config{
		WorkerID:    "test-worker",
		Token:       "t0k",
		StateDir:    filepath.Join(dir, "state"),
		ProxyURL:    proxyURL,
		ExecModes:   []string{"native"},
		MaxSessions: 2,
	}
	for _, mut := range cfgMut {
		mut(&cfg)
	}
	svc, err = New(cfg)
	require.NoError(t, err)

	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = svc.Serve(ctx, ln) }()
	return "unix://" + sock, svc
}

// newBackend builds a real SocketBackend against the service.
func newBackend(t *testing.T, addr string, ca *proxy.CA) *socket.SocketBackend {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"address": addr,
		"tls":     map[string]string{"mode": "none"},
		"token":   "t0k",
	})
	require.NoError(t, err)
	cfg := &config.ExecutionConfig{
		Backend:  socket.BackendName,
		ExecMode: config.ExecModeNative,
		// Fast enough for the test to observe a checkpoint, slow enough that a
		// loopback mTLS push completes within the derived op timeout and the
		// dead-man window (4× interval) doesn't fire before the first push.
		CheckpointStr: "2s",
		Extensions:    map[string]json.RawMessage{socket.BackendName: raw},
	}
	b, err := socket.New(cfg)
	require.NoError(t, err)
	b.Signer = &caSigner{ca: ca}
	b.OrchestratorID = "town-test"
	b.GTVersion = "test"
	return b
}

func polecatSpec() execution.PolecatSpec {
	return execution.PolecatSpec{Rig: "demo", Polecat: "furiosa", Session: "gt-demo-furiosa"}
}

// TestFullSessionLifecycle drives the REAL SocketBackend against the REAL
// service and REAL proxy: Provision (CSR signed by the real CA, relay up,
// worktree cloned through the relay), checkpointing through the relay to the
// host repo, Discover, and Teardown leaving the machine clean.
func TestFullSessionLifecycle(t *testing.T) {
	proxyURL, ca, townRoot := startProxy(t)
	addr, svc := startService(t, proxyURL)
	b := newBackend(t, addr, ca)

	// ---- Provision ----
	ep, err := b.Provision(context.Background(), polecatSpec())
	require.NoError(t, err)
	assert.Equal(t, "gt-demo-furiosa", ep.ID)

	// The worktree was cloned THROUGH the relay from the host rig repo.
	worktree := filepath.Join(svc.cfg.StateDir, "worktrees", "demo", "furiosa")
	data, err := os.ReadFile(filepath.Join(worktree, "main.go"))
	require.NoError(t, err)
	assert.Equal(t, "v1\n", string(data))

	// ---- Checkpointing: change the worktree, the session's checkpoint loop
	// pushes it through the relay to the host .repo.git ----
	require.NoError(t, os.WriteFile(filepath.Join(worktree, "main.go"), []byte("v2-checkpointed\n"), 0644))
	rigRepo := filepath.Join(townRoot, "demo", ".repo.git")
	require.Eventually(t, func() bool {
		cmd := exec.Command("git", "show", "refs/checkpoints/polecat/furiosa:main.go")
		cmd.Dir = rigRepo
		out, err := cmd.Output()
		return err == nil && string(out) == "v2-checkpointed\n"
	}, 20*time.Second, 200*time.Millisecond, "checkpoint must land in the host repo through the relay")

	// ---- Reattach: a second Provision reuses the live session ----
	// On a loaded host the dead-man window can orphan the session first, and
	// re-opening it is refused while the worktree holds the change above.
	git(t, worktree, "checkout", "--", "main.go")
	ep2, err := b.Provision(context.Background(), polecatSpec())
	require.NoError(t, err)
	assert.Equal(t, ep.ID, ep2.ID)

	// ---- Discover ----
	eps, err := b.Discover(context.Background(), execution.IdentityTags{Rig: "demo"})
	require.NoError(t, err)
	require.Len(t, eps, 1)
	assert.Equal(t, "furiosa", eps[0].Identity.Polecat)

	// ---- Teardown: session gone, worktree removed, identity shredded ----
	require.NoError(t, b.Teardown(context.Background(), ep))
	eps, err = b.Discover(context.Background(), execution.IdentityTags{})
	require.NoError(t, err)
	assert.Empty(t, eps)
	_, err = os.Stat(worktree)
	assert.True(t, os.IsNotExist(err), "worktree must be removed on teardown")
	_, err = os.Stat(filepath.Join(svc.cfg.StateDir, "identity", "gt-demo-furiosa"))
	assert.True(t, os.IsNotExist(err), "session identity must be shredded on teardown")
}

func TestAuth_BadTokenRefused(t *testing.T) {
	proxyURL, ca, _ := startProxy(t)
	addr, _ := startService(t, proxyURL)

	raw, err := json.Marshal(map[string]any{
		"address": addr, "tls": map[string]string{"mode": "none"}, "token": "WRONG",
	})
	require.NoError(t, err)
	cfg := &config.ExecutionConfig{
		Backend:    socket.BackendName,
		ExecMode:   config.ExecModeNative,
		Extensions: map[string]json.RawMessage{socket.BackendName: raw},
	}
	b, err := socket.New(cfg)
	require.NoError(t, err)
	b.Signer = &caSigner{ca: ca}

	_, err = b.Provision(context.Background(), polecatSpec())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "auth")
}

func TestSessionOpen_UnsupportedExecMode(t *testing.T) {
	proxyURL, ca, _ := startProxy(t)
	addr, _ := startService(t, proxyURL) // native only

	raw, err := json.Marshal(map[string]any{
		"address": addr, "tls": map[string]string{"mode": "none"}, "token": "t0k",
	})
	require.NoError(t, err)
	cfg := &config.ExecutionConfig{
		Backend:    socket.BackendName,
		ExecMode:   config.ExecModeContainer,
		Image:      "dev:latest",
		Extensions: map[string]json.RawMessage{socket.BackendName: raw},
	}
	b, err := socket.New(cfg)
	require.NoError(t, err)
	b.Signer = &caSigner{ca: ca}

	_, err = b.Provision(context.Background(), polecatSpec())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exec_mode")
}

func TestRestart_PersistedSessionsReportOrphaned(t *testing.T) {
	proxyURL, ca, _ := startProxy(t)
	addr, svc := startService(t, proxyURL)
	b := newBackend(t, addr, ca)

	_, err := b.Provision(context.Background(), polecatSpec())
	require.NoError(t, err)

	// "Restart": a fresh Service over the same state dir. The persisted
	// session must surface as orphaned (its supervisor/relay are gone), and
	// Provision must NOT reattach to it — it reaps via fresh session_open.
	dir, err := os.MkdirTemp("", "gtwc2")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock2 := filepath.Join(dir, "w.sock")
	svc2, err := New(Config{
		WorkerID: "test-worker", Token: "t0k",
		StateDir: svc.cfg.StateDir, ProxyURL: proxyURL,
		ExecModes: []string{"native"}, MaxSessions: 2,
	})
	require.NoError(t, err)
	ln2, err := net.Listen("unix", sock2)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = svc2.Serve(ctx, ln2) }()

	b2 := newBackend(t, "unix://"+sock2, ca)
	eps, err := b2.Discover(context.Background(), execution.IdentityTags{})
	require.NoError(t, err)
	require.Len(t, eps, 1, "persisted session must be reported")

	// The orphan is replaced by a fresh session on re-provision.
	ep, err := b2.Provision(context.Background(), polecatSpec())
	require.NoError(t, err)
	assert.Equal(t, "gt-demo-furiosa", ep.ID)
}

func TestTeardownFlushesFinalCheckpoint(t *testing.T) {
	proxyURL, ca, townRoot := startProxy(t)
	addr, svc := startService(t, proxyURL)
	b := newBackend(t, addr, ca)

	ep, err := b.Provision(context.Background(), polecatSpec())
	require.NoError(t, err)

	// A change made right before teardown: Teardown's shutdown-then-teardown
	// runs the graceful §9.3 final flush, which must capture it. (The bare
	// shutdown path is covered by TestBareShutdownFlushesFinalCheckpoint.)
	worktree := filepath.Join(svc.cfg.StateDir, "worktrees", "demo", "furiosa")
	require.NoError(t, os.WriteFile(filepath.Join(worktree, "main.go"), []byte("final-words\n"), 0644))

	require.NoError(t, b.Teardown(context.Background(), ep))

	rigRepo := filepath.Join(townRoot, "demo", ".repo.git")
	out := git(t, rigRepo, "show", "refs/checkpoints/polecat/furiosa:main.go")
	assert.Equal(t, "final-words", out)
	assert.NoDirExists(t, svc.checkpointGitDir(worktree), "teardown removes the checkpoint repository too")
}

// silence unused import when worker types are only referenced indirectly.
var _ = worker.CheckpointRefForPolecat

func TestValidate_RejectsPathTraversal(t *testing.T) {
	assert.NoError(t, validateSessionFields("gt-demo-furiosa", "demo", "furiosa"))
	assert.NoError(t, validateSessionFields("a.b_c-1", "r1", "p1"))
	for _, tc := range []struct{ session, rig, polecat string }{
		{"../../etc", "demo", "furiosa"},
		{"gt-demo-furiosa", "../../../etc", "cron.d"},
		{"gt-demo-furiosa", "demo", "../../root/.ssh"},
		{"gt-demo-furiosa", "foo/bar", "furiosa"},
		{"..", "demo", "furiosa"},
		{".", "demo", "furiosa"},
		{"gt demo", "demo", "furiosa"},
		{"", "demo", "furiosa"},
	} {
		assert.Error(t, validateSessionFields(tc.session, tc.rig, tc.polecat),
			"must reject session=%q rig=%q polecat=%q", tc.session, tc.rig, tc.polecat)
	}
}

func TestUnderRoot(t *testing.T) {
	root := t.TempDir()
	assert.NoError(t, underRoot(root, filepath.Join(root, "worktrees", "demo", "furiosa")))
	assert.Error(t, underRoot(root, "/etc/cron.d"))
	assert.Error(t, underRoot(root, filepath.Join(root, "..", "escape")))
}

// rawConn dials the service directly (bypassing the backend) so a test can
// drop the connection at an arbitrary protocol point.
func rawDial(t *testing.T, addr string) net.Conn {
	t.Helper()
	path := strings.TrimPrefix(addr, "unix://")
	nc, err := net.Dial("unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { nc.Close() })
	return nc
}

func TestSessionOpen_RejectsUnsafeIdentity(t *testing.T) {
	proxyURL, _, _ := startProxy(t)
	addr, _ := startService(t, proxyURL)
	nc := rawDial(t, addr)
	codec := sockproto.NewCodec(nc)
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeAuth, Token: "t0k"}))
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeHello, ID: "h", ProtoVersion: sockproto.ProtoVersion}))
	ack, err := codec.Recv()
	require.NoError(t, err)
	require.Equal(t, sockproto.TypeHelloAck, ack.Type)

	require.NoError(t, codec.Send(&sockproto.Message{
		Type: sockproto.TypeSessionOpen, ID: "s1",
		Session: "gt-demo-furiosa", Rig: "../../../etc", Polecat: "cron.d", ExecMode: "native",
	}))
	resp, err := codec.Recv()
	require.NoError(t, err)
	assert.Equal(t, sockproto.TypeSessionError, resp.Type)
	assert.Equal(t, "bad_request", resp.Code)
}

// Agent files are written beside the session identity, which a work container
// does not mount, and the argv is only remapped for native sessions. A
// container session that carried them would start its agent with a settings
// path that is not there: no hooks, no guards, and no error. Refuse it.
func TestSessionOpenRefusesAgentFilesInContainerMode(t *testing.T) {
	proxyURL, _, _ := startProxy(t)
	addr, _ := startService(t, proxyURL)

	nc := rawDial(t, addr)
	codec := sockproto.NewCodec(nc)
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeAuth, Token: "t0k"}))
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeHello, ID: "h", ProtoVersion: sockproto.ProtoVersion}))
	ack, err := codec.Recv()
	require.NoError(t, err)
	require.Equal(t, sockproto.TypeHelloAck, ack.Type)

	require.NoError(t, codec.Send(&sockproto.Message{
		Type: sockproto.TypeSessionOpen, ID: "s1",
		Session: "gt-demo-furiosa", Rig: "demo", Polecat: "furiosa", ExecMode: "container",
		Files: map[string]string{"/host/polecats/.claude/settings.json": "{}"},
	}))
	resp, err := codec.Recv()
	require.NoError(t, err)
	assert.Equal(t, sockproto.TypeSessionError, resp.Type)
	assert.Equal(t, "bad_request", resp.Code)
	assert.Contains(t, resp.Msg, "container")
	assert.Contains(t, resp.Msg, "agent files")
}

func TestDroppedConnFreesSessionSlot(t *testing.T) {
	proxyURL, _, _ := startProxy(t)
	addr, svc := startService(t, proxyURL, func(c *Config) { c.MaxSessions = 1 })

	// Open a session and drop the connection right after session_open, before
	// answering the CSR. The per-connection context must abort the in-flight
	// bringup and free the single slot.
	nc := rawDial(t, addr)
	codec := sockproto.NewCodec(nc)
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeAuth, Token: "t0k"}))
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeHello, ID: "h", ProtoVersion: sockproto.ProtoVersion}))
	_, err := codec.Recv() // hello_ack
	require.NoError(t, err)
	require.NoError(t, codec.Send(&sockproto.Message{
		Type: sockproto.TypeSessionOpen, ID: "s1",
		Session: "gt-demo-furiosa", Rig: "demo", Polecat: "furiosa", ExecMode: "native",
	}))
	_, err = codec.Recv() // the CSR; we don't answer it
	require.NoError(t, err)
	nc.Close() // drop the connection mid-bringup

	// The slot must free promptly (per-conn ctx aborts bringup), well under
	// the 5-minute bringup timeout.
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return len(svc.sessions) == 0
	}, 15*time.Second, 100*time.Millisecond, "dropped connection must free the session slot")
}

func TestMaxSessionsExceeded(t *testing.T) {
	proxyURL, ca, _ := startProxy(t)
	addr, _ := startService(t, proxyURL, func(c *Config) { c.MaxSessions = 1 })
	b := newBackend(t, addr, ca)

	_, err := b.Provision(context.Background(), polecatSpec())
	require.NoError(t, err)

	// A second, different polecat exceeds the limit of 1.
	other := execution.PolecatSpec{Rig: "demo", Polecat: "nux", Session: "gt-demo-nux"}
	_, err = b.Provision(context.Background(), other)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "session limit")
}

func TestTeardownDuringBringup_Race(t *testing.T) {
	proxyURL, _, _ := startProxy(t)
	addr, svc := startService(t, proxyURL)

	// Drive a session to the CSR point, then issue teardown on a SECOND
	// connection while bringUp is blocked awaiting the cert. Under -race this
	// exercises the teardown-vs-bringUp field synchronization.
	nc := rawDial(t, addr)
	codec := sockproto.NewCodec(nc)
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeAuth, Token: "t0k"}))
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeHello, ID: "h", ProtoVersion: sockproto.ProtoVersion}))
	_, err := codec.Recv()
	require.NoError(t, err)
	require.NoError(t, codec.Send(&sockproto.Message{
		Type: sockproto.TypeSessionOpen, ID: "s1",
		Session: "gt-demo-furiosa", Rig: "demo", Polecat: "furiosa", ExecMode: "native",
	}))
	_, err = codec.Recv() // CSR (bringUp is now blocked awaiting the cert)
	require.NoError(t, err)

	nc2 := rawDial(t, addr)
	codec2 := sockproto.NewCodec(nc2)
	require.NoError(t, codec2.Send(&sockproto.Message{Type: sockproto.TypeAuth, Token: "t0k"}))
	require.NoError(t, codec2.Send(&sockproto.Message{Type: sockproto.TypeHello, ID: "h2", ProtoVersion: sockproto.ProtoVersion}))
	_, err = codec2.Recv()
	require.NoError(t, err)
	require.NoError(t, codec2.Send(&sockproto.Message{Type: sockproto.TypeTeardown, ID: "t1", Session: "gt-demo-furiosa"}))
	resp, err := codec2.Recv()
	require.NoError(t, err)
	assert.Equal(t, sockproto.TypeTeardownComplete, resp.Type)

	// Session gone, slot freed, no zombie orphan.
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return len(svc.sessions) == 0 && len(svc.orphans) == 0
	}, 15*time.Second, 100*time.Millisecond)
}

func TestBareShutdownFlushesFinalCheckpoint(t *testing.T) {
	proxyURL, ca, townRoot := startProxy(t)
	addr, svc := startService(t, proxyURL)
	b := newBackend(t, addr, ca)

	ep, err := b.Provision(context.Background(), polecatSpec())
	require.NoError(t, err)

	worktree := filepath.Join(svc.cfg.StateDir, "worktrees", "demo", "furiosa")
	require.NoError(t, os.WriteFile(filepath.Join(worktree, "main.go"), []byte("bare-shutdown\n"), 0644))

	// A bare shutdown (not teardown) via the raw protocol: the session stays
	// but the supervisor's final flush must land.
	nc := rawDial(t, addr)
	codec := sockproto.NewCodec(nc)
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeAuth, Token: "t0k"}))
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeHello, ID: "h", ProtoVersion: sockproto.ProtoVersion}))
	_, err = codec.Recv()
	require.NoError(t, err)
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeShutdown, ID: "sd", Session: ep.ID}))
	resp, err := codec.Recv()
	require.NoError(t, err)
	assert.Equal(t, sockproto.TypeShutdownComplete, resp.Type)

	rigRepo := filepath.Join(townRoot, "demo", ".repo.git")
	out := git(t, rigRepo, "show", "refs/checkpoints/polecat/furiosa:main.go")
	assert.Equal(t, "bare-shutdown", out)
}

func TestShutdownBeforeCert_DoesNotWedge(t *testing.T) {
	proxyURL, _, _ := startProxy(t)
	addr, svc := startService(t, proxyURL)

	// On ONE connection: session_open, receive the CSR, then send shutdown
	// WITHOUT answering the cert. handleShutdown must abort the in-flight
	// bringup (not wait ~5 min for the bringup timeout) and reply promptly,
	// keeping the connection's read loop responsive.
	nc := rawDial(t, addr)
	codec := sockproto.NewCodec(nc)
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeAuth, Token: "t0k"}))
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeHello, ID: "h", ProtoVersion: sockproto.ProtoVersion}))
	_, err := codec.Recv()
	require.NoError(t, err)
	require.NoError(t, codec.Send(&sockproto.Message{
		Type: sockproto.TypeSessionOpen, ID: "s1",
		Session: "gt-demo-furiosa", Rig: "demo", Polecat: "furiosa", ExecMode: "native",
	}))
	_, err = codec.Recv() // CSR (bringUp now parked awaiting the cert)
	require.NoError(t, err)

	// Send shutdown, then a ping, and read until we see the pong. If the read
	// loop had wedged (~5 min), no reply would arrive within the deadline.
	// Aborting the bringup legitimately emits a stray session_error and a
	// no_session shutdown reply (the session was dropped) before the pong —
	// the orchestrator ignores id-mismatched replies, so the test just drains
	// to the pong.
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypeShutdown, ID: "sd", Session: "gt-demo-furiosa"}))
	require.NoError(t, codec.Send(&sockproto.Message{Type: sockproto.TypePing, ID: "p"}))

	gotPong := make(chan struct{})
	go func() {
		for {
			m, err := codec.Recv()
			if err != nil {
				return
			}
			if m.Type == sockproto.TypePong && m.ID == "p" {
				close(gotPong)
				return
			}
		}
	}()
	select {
	case <-gotPong:
		// Read loop stayed responsive through the shutdown-before-cert.
	case <-time.After(20 * time.Second):
		t.Fatal("shutdown-before-cert wedged the connection read loop")
	}

	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return len(svc.sessions) == 0
	}, 15*time.Second, 100*time.Millisecond)
}

// newBackendWithMaxRuntime is newBackend but with an explicit short
// max_runtime so the session's watchdog self-releases (orphans) quickly.
func newBackendWithMaxRuntime(t *testing.T, addr string, ca *proxy.CA, maxRuntime string) *socket.SocketBackend {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"address": addr, "tls": map[string]string{"mode": "none"}, "token": "t0k",
	})
	require.NoError(t, err)
	cfg := &config.ExecutionConfig{
		Backend:       socket.BackendName,
		ExecMode:      config.ExecModeNative,
		CheckpointStr: "300ms",
		MaxRuntimeStr: maxRuntime,
		Extensions:    map[string]json.RawMessage{socket.BackendName: raw},
	}
	b, err := socket.New(cfg)
	require.NoError(t, err)
	b.Signer = &caSigner{ca: ca}
	b.OrchestratorID = "town-test"
	b.GTVersion = "test"
	return b
}

func TestWatchdogOrphanThenTeardown_NoZombie(t *testing.T) {
	proxyURL, ca, _ := startProxy(t)
	addr, svc := startService(t, proxyURL)
	// Short max_runtime: the session's watchdog self-releases and orphans it.
	b := newBackendWithMaxRuntime(t, addr, ca, "800ms")

	_, err := b.Provision(context.Background(), polecatSpec())
	require.NoError(t, err)

	// Wait for the watchdog to orphan the session (moved to s.orphans).
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		_, orphaned := svc.orphans["gt-demo-furiosa"]
		return len(svc.sessions) == 0 && orphaned
	}, 15*time.Second, 100*time.Millisecond, "watchdog must orphan the session")

	// Teardown of the orphaned session must leave NO phantom orphan behind.
	require.NoError(t, b.Teardown(context.Background(), execution.Endpoint{
		Backend: socket.BackendName, ID: "gt-demo-furiosa", Address: addr,
	}))
	svc.mu.Lock()
	defer svc.mu.Unlock()
	assert.Empty(t, svc.sessions)
	assert.Empty(t, svc.orphans, "teardown of an orphaned session must remove the orphan record")
}

// TestOrphanTearingDownBranch_Concurrent deterministically drives the
// watchdog's orphanSession CONCURRENTLY with an operator teardown, via the
// orphanHook seam, so orphanSession's tearingDown branch is provably taken —
// and asserts the machine still ends clean.
func TestOrphanTearingDownBranch_Concurrent(t *testing.T) {
	proxyURL, ca, _ := startProxy(t)
	addr, svc := startService(t, proxyURL)

	entered := make(chan struct{})
	release := make(chan struct{})
	svc.orphanHook = func() {
		// The watchdog has decided to orphan; the session is still live and we
		// hold here until the test has started a concurrent teardown.
		close(entered)
		<-release
	}

	b := newBackendWithMaxRuntime(t, addr, ca, "200ms") // watchdog fires quickly
	ep, err := b.Provision(context.Background(), polecatSpec())
	require.NoError(t, err)
	worktree := filepath.Join(svc.cfg.StateDir, "worktrees", "demo", "furiosa")

	<-entered // orphanSession is parked at the hook, session still in s.sessions

	// Start teardown: it sets tearingDown and reaches <-sess.done (blocked
	// until orphanSession returns), so when we release the hook orphanSession
	// observes tearingDown==true and takes the tearingDown branch.
	tdDone := make(chan error, 1)
	go func() { tdDone <- b.Teardown(context.Background(), ep) }()
	time.Sleep(300 * time.Millisecond) // let teardown set tearingDown + block on done
	close(release)

	require.NoError(t, <-tdDone)

	svc.mu.Lock()
	ns, no := len(svc.sessions), len(svc.orphans)
	svc.mu.Unlock()
	assert.Zero(t, ns)
	assert.Zero(t, no, "tearingDown branch must not leave an orphan")
	_, wErr := os.Stat(worktree)
	assert.True(t, os.IsNotExist(wErr), "worktree must be removed")
	_, iErr := os.Stat(filepath.Join(svc.cfg.StateDir, "identity", "gt-demo-furiosa"))
	assert.True(t, os.IsNotExist(iErr), "identity must be shredded")
}

// TestSessionOpen_ChecksOutPolecatBranch: a slung polecat's work belongs on
// its own branch, which the host creates in the rig repo before the session
// starts. The worker must land the worktree on that branch — a plain clone
// leaves it on the default branch, so the agent's commits would have no
// polecat branch to be pushed to.
func TestSessionOpen_ChecksOutPolecatBranch(t *testing.T) {
	const branch = "polecat/furiosa/gt-abc12@mv3cxv4t"
	proxyURL, ca, townRoot := startProxy(t)
	rigRepo := filepath.Join(townRoot, "demo", ".repo.git")
	git(t, rigRepo, "branch", branch, "HEAD")
	addr, svc := startService(t, proxyURL)
	b := newBackend(t, addr, ca)

	spec := polecatSpec()
	spec.Branch = branch
	ep, err := b.Provision(context.Background(), spec)
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Teardown(context.Background(), ep) })

	worktree := filepath.Join(svc.cfg.StateDir, "worktrees", "demo", "furiosa")
	assert.Equal(t, branch, git(t, worktree, "rev-parse", "--abbrev-ref", "HEAD"))
	assert.Equal(t, "origin/"+branch, git(t, worktree, "rev-parse", "--abbrev-ref", "@{upstream}"),
		"the branch must track the host's, so a bare `git push` targets it")
}

// A branch the host repo does not have yet is created locally from the clone's
// HEAD rather than failing the session.
func TestSessionOpen_CreatesMissingPolecatBranch(t *testing.T) {
	const branch = "polecat/furiosa-mv3cxv4t"
	proxyURL, ca, _ := startProxy(t)
	addr, svc := startService(t, proxyURL)
	b := newBackend(t, addr, ca)

	spec := polecatSpec()
	spec.Branch = branch
	ep, err := b.Provision(context.Background(), spec)
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Teardown(context.Background(), ep) })

	worktree := filepath.Join(svc.cfg.StateDir, "worktrees", "demo", "furiosa")
	assert.Equal(t, branch, git(t, worktree, "rev-parse", "--abbrev-ref", "HEAD"))
}

// The host can ask for the branch the fresh clone is already on (its worktree
// was sitting on the default branch). That must land on the branch, not fail
// because a branch of that name already exists.
func TestSessionOpen_BranchTheCloneIsAlreadyOn(t *testing.T) {
	proxyURL, ca, townRoot := startProxy(t)
	rigRepo := filepath.Join(townRoot, "demo", ".repo.git")
	branch := git(t, rigRepo, "symbolic-ref", "--short", "HEAD")
	addr, svc := startService(t, proxyURL)
	b := newBackend(t, addr, ca)

	spec := polecatSpec()
	spec.Branch = branch
	ep, err := b.Provision(context.Background(), spec)
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Teardown(context.Background(), ep) })

	worktree := filepath.Join(svc.cfg.StateDir, "worktrees", "demo", "furiosa")
	assert.Equal(t, branch, git(t, worktree, "rev-parse", "--abbrev-ref", "HEAD"))
}

// TestSessionOpen_OriginTracksTheHostsUpstreamRefs: in the rig repo the
// up-to-date base branch is the remote-tracking ref refs/remotes/origin/<base>,
// which host fetches advance; the local head refs/heads/<base> stays where the
// rig was created. The worker's origin/<base> must be the former, at bring-up
// and after any later fetch, while the polecat's own branch (a host head,
// here also present upstream at an older commit) still resolves to the host's.
func TestSessionOpen_OriginTracksTheHostsUpstreamRefs(t *testing.T) {
	const branch = "polecat/furiosa/gt-abc12@mv3cxv4t"
	proxyURL, ca, townRoot := startProxy(t)
	rigRepo := filepath.Join(townRoot, "demo", ".repo.git")
	base := git(t, rigRepo, "symbolic-ref", "--short", "HEAD")
	stale := git(t, rigRepo, "rev-parse", "refs/heads/"+base)
	commit := func(msg string) string {
		return git(t, rigRepo, "commit-tree", "-m", msg, "-p", stale, stale+"^{tree}")
	}
	fresh, work := commit("upstream moved on"), commit("polecat branch")
	git(t, rigRepo, "update-ref", "refs/remotes/origin/"+base, fresh)
	git(t, rigRepo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/"+base)
	git(t, rigRepo, "update-ref", "refs/remotes/origin/feature", fresh)
	git(t, rigRepo, "update-ref", "refs/heads/"+branch, work)
	git(t, rigRepo, "update-ref", "refs/remotes/origin/"+branch, stale)

	worktree := provisionOn(t, proxyURL, ca, branch)
	check := func(when string) {
		assert.Equal(t, fresh, git(t, worktree, "rev-parse", "origin/"+base), "%s: origin/%s must be the host's origin/%s, not its stale local head", when, base, base)
		assert.Equal(t, fresh, git(t, worktree, "rev-parse", "origin/feature"), "%s: upstream branches the host has no head for must resolve", when)
		assert.Equal(t, work, git(t, worktree, "rev-parse", "origin/"+branch), "%s: the polecat's branch must be the host's head", when)
	}
	check("after bring-up")
	assert.Equal(t, work, git(t, worktree, "rev-parse", "HEAD"))
	// The clone's local base branch must not stay on the stale head.
	assert.Equal(t, fresh, git(t, worktree, "rev-parse", base))
	assert.Equal(t, "origin/"+base, git(t, worktree, "rev-parse", "--abbrev-ref", base+"@{upstream}"))

	// Upstream moves again and the host fetches it; a plain fetch on the
	// worker must follow, not fall back to the host's local head.
	fresh = git(t, rigRepo, "commit-tree", "-m", "upstream moved again", "-p", fresh, fresh+"^{tree}")
	git(t, rigRepo, "update-ref", "refs/remotes/origin/"+base, fresh)
	git(t, rigRepo, "update-ref", "refs/remotes/origin/feature", fresh)
	git(t, worktree, "fetch", "origin")
	check("after a later fetch")
	git(t, worktree, "pull", "--ff-only")
	check("after a pull")
	git(t, worktree, "checkout", base)
	git(t, worktree, "pull", "--ff-only")
	assert.Equal(t, fresh, git(t, worktree, "rev-parse", "HEAD"), "a pull on the base branch must follow origin/%s", base)
}

// Without a polecat branch the worktree stays on the default branch, which
// must then be the host's origin/<default> too.
func TestSessionOpen_DefaultBranchFollowsTheHostsUpstreamRef(t *testing.T) {
	proxyURL, ca, townRoot := startProxy(t)
	rigRepo := filepath.Join(townRoot, "demo", ".repo.git")
	base := git(t, rigRepo, "symbolic-ref", "--short", "HEAD")
	stale := git(t, rigRepo, "rev-parse", "refs/heads/"+base)
	fresh := git(t, rigRepo, "commit-tree", "-m", "upstream moved on", "-p", stale, stale+"^{tree}")
	git(t, rigRepo, "update-ref", "refs/remotes/origin/"+base, fresh)

	worktree := provisionOn(t, proxyURL, ca, "")
	assert.Equal(t, base, git(t, worktree, "rev-parse", "--abbrev-ref", "HEAD"))
	assert.Equal(t, fresh, git(t, worktree, "rev-parse", "HEAD"))
	assert.Equal(t, "origin/"+base, git(t, worktree, "rev-parse", "--abbrev-ref", "@{upstream}"))
	assert.Empty(t, git(t, worktree, "status", "--porcelain"))
}

// A rig repo with no refs/remotes/origin/<default> (re-cloned, not fetched
// since) has only its heads to offer. The clone must stay as git made it:
// origin/<default> and origin/HEAD resolve and the default branch has its
// upstream, so `git rebase origin/<default>` still has a base.
func TestSessionOpen_HostWithoutUpstreamRefsKeepsThePlainClone(t *testing.T) {
	const branch = "polecat/furiosa/gt-abc12@mv3cxv4t"
	proxyURL, ca, townRoot := startProxy(t)
	rigRepo := filepath.Join(townRoot, "demo", ".repo.git")
	base := git(t, rigRepo, "symbolic-ref", "--short", "HEAD")
	head := git(t, rigRepo, "rev-parse", "HEAD")
	git(t, rigRepo, "branch", branch, "HEAD")

	worktree := provisionOn(t, proxyURL, ca, branch)
	assert.Equal(t, head, git(t, worktree, "rev-parse", "origin/"+base))
	assert.Equal(t, "origin/"+base, git(t, worktree, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"))
	assert.Equal(t, "origin/"+base, git(t, worktree, "rev-parse", "--abbrev-ref", base+"@{upstream}"))
	assert.Equal(t, "origin/"+branch, git(t, worktree, "rev-parse", "--abbrev-ref", "@{upstream}"))
	git(t, worktree, "fetch", "origin")
	git(t, worktree, "rebase", "origin/"+base)
}

// The default branch's name comes from the host. One that git would read as
// an option (`git branch ... -m origin/-m` renames the current branch) must
// not reach git's argv: bring-up succeeds and leaves that branch alone.
func TestSessionOpen_UnsafeDefaultBranchNameIsLeftAlone(t *testing.T) {
	const branch = "polecat/furiosa/gt-abc12@mv3cxv4t"
	proxyURL, ca, townRoot := startProxy(t)
	rigRepo := filepath.Join(townRoot, "demo", ".repo.git")
	head := git(t, rigRepo, "rev-parse", "HEAD")
	git(t, rigRepo, "update-ref", "refs/heads/"+branch, head)
	git(t, rigRepo, "update-ref", "refs/heads/-m", head)
	git(t, rigRepo, "update-ref", "refs/remotes/origin/-m", head)
	git(t, rigRepo, "symbolic-ref", "HEAD", "refs/heads/-m")

	worktree := provisionOn(t, proxyURL, ca, branch)
	assert.Equal(t, "origin/-m", git(t, worktree, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"))
	assert.Equal(t, branch, git(t, worktree, "rev-parse", "--abbrev-ref", "HEAD"))
	assert.Equal(t, "origin/"+branch, git(t, worktree, "rev-parse", "--abbrev-ref", "@{upstream}"))
}

// TestProvision_NewBranchReplacesTheLiveSession: the session id names the
// polecat, so a polecat started on its next bead finds its previous session
// still live here. Provisioning it for another branch must give it a worktree
// on that branch; provisioning it again for the same one must not re-clone.
func TestProvision_NewBranchReplacesTheLiveSession(t *testing.T) {
	const first, second = "polecat/furiosa/gt-abc12@mv3cxv4t", "polecat/furiosa/gt-def34@mv3cxv4u"
	proxyURL, ca, townRoot := startProxy(t)
	rigRepo := filepath.Join(townRoot, "demo", ".repo.git")
	git(t, rigRepo, "branch", first, "HEAD")
	git(t, rigRepo, "branch", second, "HEAD")
	addr, svc := startService(t, proxyURL)
	b := newBackend(t, addr, ca)
	worktree := filepath.Join(svc.cfg.StateDir, "worktrees", "demo", "furiosa")

	spec := polecatSpec()
	spec.Branch = first
	ep, err := b.Provision(context.Background(), spec)
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Teardown(context.Background(), ep) })
	eps, err := b.Discover(context.Background(), execution.IdentityTags{})
	require.NoError(t, err)
	require.Len(t, eps, 1)

	// Same branch: the live session and its uncommitted work are kept.
	scratch := filepath.Join(worktree, "uncommitted.txt")
	require.NoError(t, os.WriteFile(scratch, []byte("wip\n"), 0644))
	_, err = b.Provision(context.Background(), spec)
	require.NoError(t, err)
	assert.FileExists(t, scratch, "a reattach must not replace the worktree")

	require.NoError(t, os.Remove(scratch))
	spec.Branch = second
	_, err = b.Provision(context.Background(), spec)
	require.NoError(t, err)
	assert.Equal(t, second, git(t, worktree, "rev-parse", "--abbrev-ref", "HEAD"))
}

func TestValidBranch(t *testing.T) {
	for _, ok := range []string{"polecat/furiosa/gt-abc12@mv3cxv4t", "polecat/furiosa-mv3cxv4t", "main"} {
		assert.True(t, validBranch(ok), "%q must be accepted", ok)
	}
	// "HEAD" is what a detached worktree reports as its branch; git refuses to
	// create a branch of that name.
	for _, bad := range []string{"", "-f", "--upload-pack=x", "a..b", "/abs", "a//b", "a/", "a b", "a;b", "a.lock", "refs/heads/@{-1}", "HEAD"} {
		assert.False(t, validBranch(bad), "%q must be rejected", bad)
	}
}

func TestSessionOpen_RejectsUnsafeBranch(t *testing.T) {
	proxyURL, ca, _ := startProxy(t)
	addr, _ := startService(t, proxyURL)
	b := newBackend(t, addr, ca)

	spec := polecatSpec()
	spec.Branch = "--upload-pack=evil"
	_, err := b.Provision(context.Background(), spec)
	// The session_open guard's own message: git would also reject this name
	// later, at checkout, so a bare "some error" would pass without the guard.
	require.ErrorContains(t, err, "not a safe branch name")
}

// plantedHook is a pre-push hook a worker could commit under the rig's hooks
// path. If the host ever runs it, it leaves the marker file behind.
func plantedHook(marker string) string {
	return "#!/bin/sh\ntouch '" + marker + "'\n"
}

// requireHostHooksRun is the control for the planted-hook assertions: a hook in
// the host worktree itself must run on the same kind of push, or "never ran"
// means nothing.
func requireHostHooksRun(t *testing.T, hostWT string) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "control-ran")
	hooks := filepath.Join(hostWT, ".githooks")
	require.NoError(t, os.MkdirAll(hooks, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(hooks, "pre-push"), []byte(plantedHook(marker)), 0755))
	upstream := filepath.Join(t.TempDir(), "control.git")
	git(t, hostWT, "init", "--bare", upstream)
	git(t, hostWT, "push", upstream, "HEAD:refs/heads/control")
	require.FileExists(t, marker, "control: a hook in the host worktree must run")
	require.NoError(t, os.RemoveAll(hooks))
}

// remoteHost sets up the host side of a remote polecat as polecat.Manager
// does: the rig repo resolves hooks from the worktree, and the polecat's
// worktree is checked out on its work branch.
func remoteHost(t *testing.T, townRoot, branch string) (rigRepo, hostWT string) {
	t.Helper()
	rigRepo = filepath.Join(townRoot, "demo", ".repo.git")
	hostWT = filepath.Join(townRoot, "demo", "polecats", "furiosa", "demo")
	require.NoError(t, os.MkdirAll(filepath.Dir(hostWT), 0755))
	git(t, rigRepo, "config", "core.hooksPath", ".githooks") // as the refinery configures every rig repo
	git(t, rigRepo, "worktree", "add", "-b", branch, hostWT, "HEAD")
	return rigRepo, hostWT
}

// provisionOn provisions a session for branch and returns the worker's worktree.
func provisionOn(t *testing.T, proxyURL string, ca *proxy.CA, branch string) string {
	t.Helper()
	addr, svc := startService(t, proxyURL)
	b := newBackend(t, addr, ca)
	spec := polecatSpec()
	spec.Branch = branch
	ep, err := b.Provision(context.Background(), spec)
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Teardown(context.Background(), ep) })
	return filepath.Join(svc.cfg.StateDir, "worktrees", "demo", "furiosa")
}

// commitWorkWithPlantedHook commits a change plus a .githooks/pre-push on the
// worker and returns the new HEAD.
func commitWorkWithPlantedHook(t *testing.T, worktree, marker string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(worktree, "main.go"), []byte("v2-remote-work\n"), 0644))
	require.NoError(t, os.MkdirAll(filepath.Join(worktree, ".githooks"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(worktree, ".githooks", "pre-push"), []byte(plantedHook(marker)), 0755))
	git(t, worktree, "add", "-A")
	git(t, worktree, "commit", "-m", "remote work")
	return git(t, worktree, "rev-parse", "HEAD")
}

// gitFails runs git and reports whether it failed.
func gitFails(dir string, args ...string) bool {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	return cmd.Run() != nil
}

// TestRemotePolecatPushLandsOnTheWorkRefOnly is the remote work loop up to gt
// done. The agent commits on the worker and pushes through the relay. The
// commits must land in refs/remote-work/<branch> in the rig repo, and nothing
// the worker authored may reach the host worktree: the rig resolves git hooks
// from the worktree, so a pushed tree checked out there would hand the worker
// code execution on the host.
func TestRemotePolecatPushLandsOnTheWorkRefOnly(t *testing.T) {
	const branch = "polecat/furiosa/gt-abc12@mv3cxv4t"
	proxyURL, ca, townRoot := startProxy(t)
	rigRepo, hostWT := remoteHost(t, townRoot, branch)
	before := git(t, hostWT, "rev-parse", "HEAD")

	worktree := provisionOn(t, proxyURL, ca, branch)
	marker := filepath.Join(t.TempDir(), "hook-ran")
	head := commitWorkWithPlantedHook(t, worktree, marker)
	// A plain push: the session is configured to send the branch to its work ref.
	git(t, worktree, "push", "origin")

	assert.Equal(t, head, git(t, rigRepo, "rev-parse", constants.RemoteWorkRef(branch)), "the work ref must hold the pushed commit")
	assert.Equal(t, before, git(t, rigRepo, "rev-parse", "refs/heads/"+branch), "the host's branch must not move")
	assert.Equal(t, before, git(t, hostWT, "rev-parse", "HEAD"), "the host worktree's HEAD must not move")
	assert.Empty(t, git(t, hostWT, "status", "--porcelain"), "the host worktree must stay clean")
	assert.NoFileExists(t, filepath.Join(hostWT, ".githooks", "pre-push"), "a pushed hook must never be checked out on the host")
	data, err := os.ReadFile(filepath.Join(hostWT, "main.go"))
	require.NoError(t, err)
	assert.NotEqual(t, "v2-remote-work\n", string(data), "pushed file content must never be checked out on the host")

	// What the host does with the work next: push the work ref on, from the
	// polecat's worktree. The worker's hook is in the pushed commits but not
	// in this tree, so it must not run.
	upstream := filepath.Join(t.TempDir(), "upstream.git")
	git(t, townRoot, "init", "--bare", upstream)
	git(t, hostWT, "push", upstream, constants.RemoteWorkRef(branch)+":refs/heads/"+branch)
	assert.NoFileExists(t, marker, "host-side git must not run a hook the worker pushed")
	requireHostHooksRun(t, hostWT)
}

// TestRelayPushNeverWritesIntoAHostWorktree: a worker that ignores the work
// ref and pushes straight at the branch the host has checked out is refused,
// and the host worktree is left exactly as it was.
func TestRelayPushNeverWritesIntoAHostWorktree(t *testing.T) {
	const branch = "polecat/furiosa/gt-abc12@mv3cxv4t"
	proxyURL, ca, townRoot := startProxy(t)
	rigRepo, hostWT := remoteHost(t, townRoot, branch)
	before := git(t, hostWT, "rev-parse", "HEAD")

	worktree := provisionOn(t, proxyURL, ca, branch)
	commitWorkWithPlantedHook(t, worktree, filepath.Join(t.TempDir(), "hook-ran"))

	assert.True(t, gitFails(worktree, "push", "origin", "HEAD:refs/heads/"+branch), "a push to the checked-out branch must be refused")
	assert.Equal(t, before, git(t, rigRepo, "rev-parse", "refs/heads/"+branch))
	assert.Equal(t, before, git(t, hostWT, "rev-parse", "HEAD"), "the host worktree's HEAD must not move")
	assert.Empty(t, git(t, hostWT, "status", "--porcelain"))
	assert.NoFileExists(t, filepath.Join(hostWT, ".githooks", "pre-push"), "a pushed hook must never be checked out on the host")
	requireHostHooksRun(t, hostWT)
}

// TestRemoteSessionResumesFromItsWorkRef: a session that is provisioned again
// (a worker restart replaces the clone) starts from the work it already
// pushed, not from the branch's start point.
func TestRemoteSessionResumesFromItsWorkRef(t *testing.T) {
	const branch = "polecat/furiosa/gt-abc12@mv3cxv4t"
	proxyURL, ca, townRoot := startProxy(t)
	remoteHost(t, townRoot, branch)

	first := provisionOn(t, proxyURL, ca, branch)
	require.NoError(t, os.WriteFile(filepath.Join(first, "main.go"), []byte("v2-remote-work\n"), 0644))
	git(t, first, "commit", "-am", "remote work")
	head := git(t, first, "rev-parse", "HEAD")
	git(t, first, "push", "origin")

	second := provisionOn(t, proxyURL, ca, branch)
	assert.Equal(t, head, git(t, second, "rev-parse", "HEAD"), "the new clone must start from the pushed work")
	assert.Equal(t, branch, git(t, second, "rev-parse", "--abbrev-ref", "HEAD"))
	// And it can keep pushing: a rewritten history replaces its own work ref.
	git(t, second, "commit", "--amend", "-m", "remote work, reworded")
	git(t, second, "push", "--force-with-lease", "origin")
}

// A polecat's name must not make its worktree another polecat's checkpoint
// repository.
func TestCheckpointGitDirIsOutsideTheWorktreeNamespace(t *testing.T) {
	state := t.TempDir()
	s := &Service{cfg: Config{StateDir: state}}
	worktrees := filepath.Join(state, "worktrees")
	x := s.checkpointGitDir(filepath.Join(worktrees, "demo", "x"))

	rel, err := filepath.Rel(worktrees, x)
	require.NoError(t, err)
	assert.False(t, filepath.IsLocal(rel), "%s is inside the worktrees directory", x)
	for _, name := range []string{"x.checkpoint.git", "x.git", "X.GIT"} {
		assert.NotEqual(t, x, filepath.Join(worktrees, "demo", name))
		assert.Error(t, validateSessionFields("gt-demo-"+name, "demo", name), name)
	}
	assert.NoError(t, validateSessionFields("gt-demo-x", "demo", "x"))
}
