// gt-worker-client is the persistent worker service for the socket execution
// provider (docs/design/remote-polecat-execution-socket.md): it listens for
// the orchestrator's control connections and runs polecat sessions on this
// machine — per-session CSR over the connection, local mTLS relay, worktree
// cloned through the relay, optional work container, checkpoint loop and
// watchdog.
//
// Listeners: a unix socket gated by filesystem permissions + a pre-shared
// token (-token), or a TCP address with MANUAL mutual TLS (-tls-cert/-tls-key
// present this machine's cert; -tls-client-ca verifies the orchestrator).
// Enrollment-managed TLS (gt worker enroll) is a later increment.
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/steveyegge/gastown/internal/workerclient"
)

func main() {
	var (
		listen      = flag.String("listen", "", "unix:///path/to.sock or TCP host:port (required)")
		token       = flag.String("token", "", "pre-shared token for unix listeners (visible in ps; prefer GT_WORKER_TOKEN)")
		tlsCert     = flag.String("tls-cert", "", "this machine's TLS cert (TCP)")
		tlsKey      = flag.String("tls-key", "", "this machine's TLS key (TCP)")
		tlsClientCA = flag.String("tls-client-ca", "", "CA that signs orchestrator client certs (TCP)")
		stateDir    = flag.String("state-dir", "/var/lib/gt-worker", "session state directory")
		proxyURL    = flag.String("proxy-url", "", "host proxy base URL, e.g. https://gt-host.example:9876 (required)")
		gtDir       = flag.String("gt-dir", "", "injected gastown bits dir for container mode")
		workerID    = flag.String("worker-id", "", "enrolled machine name reported in hello_ack")
		maxSessions = flag.Int("max-sessions", 1, "concurrent session cap")
		execModes   = flag.String("exec-modes", "native", "comma-separated supported exec modes (native,container)")
		docker      = flag.Bool("docker", false, "advertise a usable docker daemon")
		codesignID  = flag.String("codesign-identity", "", "keychain code-signing identity (macOS): re-sign pushed binaries with it before installing, so privacy grants survive a push")
		agentEnvGT  = flag.String("agent-env-file", "", "operator-managed KEY=VALUE file supplying worker-local agent credentials (§8); injected into the agent, never transmitted")
		detachTO    = flag.Duration("detach-timeout", 0, "how long an agent may keep running after its exec stream is lost before it is ended; 0 ends it when the stream drops")
		execBuffer  = flag.Int("exec-buffer", 1<<20, "bytes of each agent's most recent output kept in memory")

		// Enrollment mode (§3.1): `gt-worker-client enroll -listen ... -join-token ... -tls-dir ...`
		joinToken     = flag.String("join-token", "", "enrollment: single-use token (visible in ps; prefer -join-token-file or GT_JOIN_TOKEN)")
		joinTokenFile = flag.String("join-token-file", "", "enrollment: file containing the single-use join token")
		tlsDir        = flag.String("tls-dir", "", "enrollment: directory to write machine cert/key + CAs into")
	)
	// Accept the `enroll` subcommand in EITHER position — `gt-worker-client
	// enroll -listen ...` reads naturally, but Go's flag package stops parsing
	// at the first non-flag argument, so strip a leading subcommand before
	// parsing rather than silently ignoring every flag after it.
	enrollMode := false
	if len(os.Args) > 1 && os.Args[1] == "enroll" {
		enrollMode = true
		os.Args = append(os.Args[:1], os.Args[2:]...)
	}
	flag.Parse()
	if flag.Arg(0) == "enroll" {
		enrollMode = true
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	// Enrollment mode (§3.1 step 1): a one-shot plaintext listener that
	// exchanges a machine CSR for a signed cert, then exits. No proxy URL is
	// needed — no sessions run in this mode.
	if enrollMode {
		// Prefer a file or env var: argv is world-readable via ps//proc.
		tok := *joinToken
		if *joinTokenFile != "" {
			data, err := os.ReadFile(*joinTokenFile)
			if err != nil {
				log.Error("reading join token file", "err", err)
				os.Exit(2)
			}
			tok = strings.TrimSpace(string(data))
		} else if tok == "" {
			tok = os.Getenv("GT_JOIN_TOKEN")
		} else {
			log.Warn("-join-token is visible to other local users via ps; prefer -join-token-file or GT_JOIN_TOKEN")
		}
		if *listen == "" || tok == "" || *tlsDir == "" {
			log.Error("enroll requires -listen, -tls-dir, and a join token (-join-token-file, GT_JOIN_TOKEN, or -join-token)")
			os.Exit(2)
		}
		addr := strings.TrimPrefix(*listen, "tcp://")
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			log.Error("enrollment listen", "err", err)
			os.Exit(1)
		}
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer cancel()
		log.Info("waiting for enrollment from the orchestrator", "addr", addr, "tlsDir", *tlsDir)
		if err := workerclient.Enroll(ctx, ln, workerclient.EnrollConfig{
			TLSDir:    *tlsDir,
			JoinToken: tok,
			Log:       log,
		}); err != nil {
			log.Error("enrollment failed", "err", err)
			os.Exit(1)
		}
		return
	}

	if *listen == "" || *proxyURL == "" {
		log.Error("missing required flags: -listen and -proxy-url are required")
		os.Exit(2)
	}

	// The token is a secret and argv is world-readable via ps, so prefer the
	// environment — which a supervisor can feed from a 0600 file (`gt worker
	// service install` wires worker.env for exactly this).
	//
	// Only for a UNIX listener, though: TCP refuses token auth outright (§3.3),
	// and the launchd job sources worker.env in every mode — so consulting the
	// env unconditionally would hard-fail a TCP worker that still had a
	// GT_WORKER_TOKEN line from when it was configured for unix, citing a -token
	// flag the operator never passed.
	if strings.HasPrefix(*listen, "unix://") {
		if *token == "" {
			*token = os.Getenv("GT_WORKER_TOKEN")
		} else {
			log.Warn("-token is visible to other local users via ps; prefer GT_WORKER_TOKEN")
		}
	} else if os.Getenv("GT_WORKER_TOKEN") != "" {
		log.Warn("ignoring GT_WORKER_TOKEN: a TCP listener authenticates the orchestrator with mutual TLS, not a token (§3.3)")
	}

	svc, err := workerclient.New(workerclient.Config{
		WorkerID:         *workerID,
		Token:            *token,
		StateDir:         *stateDir,
		ProxyURL:         *proxyURL,
		GTDir:            *gtDir,
		MaxSessions:      *maxSessions,
		ExecModes:        strings.Split(*execModes, ","),
		Docker:           *docker,
		AgentEnvFile:     *agentEnvGT,
		CodesignIdentity: *codesignID,
		DetachTimeout:    *detachTO,
		ExecBuffer:       *execBuffer,
		Log:              log,
	})
	if err != nil {
		log.Error("service config invalid", "err", err)
		os.Exit(2)
	}

	var ln net.Listener
	if path, ok := strings.CutPrefix(*listen, "unix://"); ok {
		// §3.3: a unix listener is gated by fs permissions + the token.
		if *token == "" {
			log.Error("a unix listener requires -token (§3.3)")
			os.Exit(2)
		}
		ln, err = listenRestrictedUnix(path)
		if err != nil {
			log.Error("listen", "err", err)
			os.Exit(1)
		}
	} else {
		// §3.3: token auth is REFUSED on TCP — mutual TLS is mandatory.
		if *token != "" {
			log.Error("token auth is refused on TCP listeners (§3.3); use mutual TLS")
			os.Exit(2)
		}
		if *tlsCert == "" || *tlsKey == "" || *tlsClientCA == "" {
			log.Error("a TCP listener requires -tls-cert, -tls-key, and -tls-client-ca")
			os.Exit(2)
		}
		// ServerTLSConfig pins the orchestrator CN on the client cert, so a
		// worker-CA-signed cert belonging to some OTHER machine cannot drive
		// this worker (§3).
		tlsCfg, err := workerclient.ServerTLSConfig(*tlsCert, *tlsKey, *tlsClientCA)
		if err != nil {
			log.Error("worker TLS config", "err", err)
			os.Exit(1)
		}
		tcp, err := net.Listen("tcp", *listen)
		if err != nil {
			log.Error("listen", "err", err)
			os.Exit(1)
		}
		ln = tls.NewListener(tcp, tlsCfg)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	log.Info("gt-worker-client listening", "addr", *listen, "workerID", *workerID, "execModes", *execModes)
	if err := svc.Serve(ctx, ln); err != nil {
		log.Error("serve", "err", err)
		os.Exit(1)
	}
	log.Info("gt-worker-client stopped (sessions flushed)")
}
