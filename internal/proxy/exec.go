package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/steveyegge/gastown/internal/beads"
	"golang.org/x/time/rate"
)

// execRequest is the body for POST /v1/exec.
type execRequest struct {
	Argv []string `json:"argv"`
	// Stdin is fed to the subprocess: the agent's tool input for hook handlers
	// (gt tap guard …), or the content a command was told to read. It shares the
	// 1 MiB request-body limit.
	Stdin string `json:"stdin,omitempty"`
}

// execResponse is the response for POST /v1/exec.
type execResponse struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exitCode"`
}

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Limit request body to prevent a misbehaving client from exhausting memory.
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // 1 MiB

	// Extract identity from client cert CN (format: gt-<rig>-<name>).
	identity := extractIdentity(r)

	var req execRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}

	if len(req.Argv) == 0 {
		http.Error(w, "argv is empty", http.StatusBadRequest)
		return
	}

	// Validate argv[0] is in the allowlist.
	cmd0 := req.Argv[0]
	if !s.isAllowed(cmd0) {
		http.Error(w, fmt.Sprintf("command not allowed: %q", cmd0), http.StatusForbidden)
		return
	}

	// Validate argv[1] (subcommand) if this command has a subcommand allowlist.
	if subs, ok := s.allowedSubs[cmd0]; ok {
		sub, ok := allowedSubcommand(cmd0, req.Argv)
		if !ok {
			http.Error(w, "subcommand required", http.StatusForbidden)
			return
		}
		if cmd0 == "bd" && beads.HasBDTargetSelectorFlag(req.Argv) {
			http.Error(w, "bd target-selector global flags are not allowed", http.StatusForbidden)
			return
		}
		if !subs[sub] {
			http.Error(w, fmt.Sprintf("subcommand not allowed: %q %q", cmd0, sub), http.StatusForbidden)
			return
		}
	}

	// Build argv as a copy of req.Argv to avoid mutating the decoded request.
	argv := append([]string(nil), req.Argv...)
	envOverride := []string(nil)
	argv, envOverride = s.rewriteBDCreateRepo(argv)
	// Checked after the rewrite, which consumes a --repo that names a rig: any
	// --repo still present is a host path.
	if cmd0 == "bd" {
		readsStdin, err := checkBDArgv(argv)
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		// bd writes what it reads, so an empty stream would erase the field.
		if readsStdin && req.Stdin == "" {
			http.Error(w, "bd reads stdin for this command but the request carries none: refusing to write an empty value (pipe or redirect non-empty input; an older gt-proxy-client does not forward it)", http.StatusBadRequest)
			return
		}
	}
	// Use the resolved absolute binary path to prevent PATH hijacking after startup.
	if resolved, ok := s.resolvedPaths[cmd0]; ok {
		argv[0] = resolved
	}

	// Per-client rate limiting: identified by cert CN (or "unknown" if absent).
	rateKey := identity
	if rateKey == "" {
		rateKey = "unknown"
	}
	if !s.limiterFor(rateKey).Allow() {
		s.log.Warn("exec rate limit exceeded", "identity", identity)
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}

	// Global concurrency cap: reject immediately if all slots are busy.
	select {
	case s.execSem <- struct{}{}:
		defer func() { <-s.execSem }()
	default:
		s.log.Warn("exec concurrency limit exceeded", "identity", identity)
		http.Error(w, "server busy", http.StatusServiceUnavailable)
		return
	}

	// A polecat's commands run in its own worktree on this host, as they would
	// for a local polecat. Never the server's own directory: that is the town
	// root, where gt reads the wrong branch and bd the wrong database.
	workDir, err := s.polecatWorkDir(identity)
	if err != nil {
		// The host path stays in the log; the client only learns the reason.
		s.log.Warn("exec refused: no polecat worktree", "identity", identity, "err", err)
		http.Error(w, fmt.Sprintf("no polecat worktree for %q on the host", identity), http.StatusConflict)
		return
	}

	execCtx := r.Context()
	if s.execTimeout > 0 {
		var cancel context.CancelFunc
		execCtx, cancel = context.WithTimeout(execCtx, s.execTimeout)
		defer cancel()
	}
	out, errOut, exitCode := runCommandStdin(execCtx, argv, identity, s.sessionIdentityEnv(identity), req.Stdin, workDir, envOverride)

	// Audit log (do not log full argv — it may contain tokens or secrets).
	if exitCode == 0 {
		s.log.Info("exec", "identity", identity, "cmd", cmd0,
			"sub", subForLog(req.Argv), "exit", exitCode)
	} else {
		s.log.Warn("exec failed", "identity", identity, "cmd", cmd0,
			"sub", subForLog(req.Argv), "exit", exitCode)
	}

	// The handler always returns HTTP 200 even when the subprocess exits
	// non-zero. This is intentional: the RPC call itself succeeded (the request was
	// well-formed, the command was allowed, and the subprocess ran). The subprocess's
	// outcome is reported in the JSON body via exitCode. Callers must inspect exitCode
	// rather than the HTTP status to determine whether the command succeeded.
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(execResponse{
		Stdout:   out,
		Stderr:   errOut,
		ExitCode: exitCode,
	})
}

// subForLog returns a truncated argv[1] if present, otherwise "".
// Used for audit logging to capture the subcommand without logging full argv.
// Truncates to 128 bytes to prevent oversized log lines from exceeding
// go test -json's scanner buffer (64 KiB), which causes CI hangs.
func subForLog(argv []string) string {
	if len(argv) < 2 {
		return ""
	}
	s := argv[1]
	if len(s) > 128 {
		return s[:128] + "..."
	}
	return s
}

// extractIdentity parses the client cert CN "gt-<rig>-<name>" into "<rig>/<name>".
// Uses LastIndex to correctly handle hyphenated rig names (e.g. "gas-town").
func extractIdentity(r *http.Request) string {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return ""
	}
	cn := r.TLS.PeerCertificates[0].Subject.CommonName
	return cnToIdentity(cn)
}

// polecatName extracts the polecat name from a CN of the form "gt-<rig>-<name>".
// The last "-" is the rig/name separator, so hyphenated rig names are handled correctly.
// Returns "" if the CN does not match the expected format, or if rig or name is empty.
func polecatName(cn string) string {
	if !strings.HasPrefix(cn, "gt-") {
		return ""
	}
	rest := cn[3:] // strip "gt-"
	idx := strings.LastIndex(rest, "-")
	// idx <= 0: idx < 0 means no separator; idx == 0 means rig is empty.
	if idx <= 0 {
		return ""
	}
	return rest[idx+1:]
}

// cnToIdentity converts a CN of the form "gt-<rig>-<name>" to "<rig>/<name>".
// The last "-" is treated as the rig/name separator, so hyphenated rig names
// (e.g. "gas-town") are handled correctly.
func cnToIdentity(cn string) string {
	name := polecatName(cn)
	if name == "" {
		return ""
	}
	// rig is everything between "gt-" and "-<name>".
	rest := cn[3:] // strip "gt-"
	rig := rest[:len(rest)-len(name)-1]
	if rig == "" {
		return ""
	}
	return rig + "/" + name
}

// polecatWorkDir returns the host worktree of the polecat that identity
// ("<rig>/<name>", from the client certificate) names. The request has no say
// in it. The layouts are the ones polecat.Manager.clonePath knows:
// polecats/<name>/<rig>/, or the older polecats/<name>/ when that holds a .git.
//
// A polecat with no worktree is an error rather than a fall back to the
// server's directory: every relayed command reads its branch or its beads
// from where it runs. An empty identity (no client certificate, which mTLS
// rules out) returns "" and leaves the directory alone.
func (s *Server) polecatWorkDir(identity string) (string, error) {
	if identity == "" {
		return "", nil
	}
	rig, name, _ := strings.Cut(identity, "/")
	// validIdentityComponent admits dots, so "." and ".." are ruled out here.
	for _, c := range []string{rig, name} {
		if !validIdentityComponent(c) || c == "." || c == ".." {
			return "", fmt.Errorf("no polecat worktree for %q: not a usable rig/polecat name", identity)
		}
	}
	polecatDir := filepath.Join(s.cfg.TownRoot, rig, "polecats", name)
	if info, err := os.Stat(filepath.Join(polecatDir, rig)); err == nil && info.IsDir() {
		return filepath.Join(polecatDir, rig), nil
	}
	if _, err := os.Stat(filepath.Join(polecatDir, ".git")); err == nil {
		return polecatDir, nil
	}
	return "", fmt.Errorf("no polecat worktree for %q on this host (looked in %s)", identity, polecatDir)
}

// isAllowed reports whether cmd is in the allowlist.
func (s *Server) isAllowed(cmd string) bool {
	return s.allowed[cmd]
}

// limiterFor returns the rate.Limiter for the given client identity, creating
// one if it does not exist. The limiter is stored in a sync.Map so concurrent
// requests for the same identity safely share a single limiter.
//
// Note: entries are never evicted; each unique CN accumulates ~200 bytes.
// Acceptable for typical deployments (dozens of polecats); consider adding a
// periodic sweep if the server handles thousands of unique certs.
func (s *Server) limiterFor(identity string) *rate.Limiter {
	if v, ok := s.rateLimiters.Load(identity); ok {
		return v.(*rate.Limiter)
	}
	l := rate.NewLimiter(s.rateLimit, s.rateBurst)
	v, _ := s.rateLimiters.LoadOrStore(identity, l)
	return v.(*rate.Limiter)
}

func runCommand(ctx context.Context, argv []string, identity string, sessionEnv []string, envOverride ...[]string) (stdout, stderr string, exitCode int) {
	return runCommandStdin(ctx, argv, identity, sessionEnv, "", "", envOverride...)
}

// runCommandStdin is runCommand with the subprocess's stdin set to stdin and
// its working directory to dir. An empty stdin is an empty stream, never the
// server's own stdin; an empty dir is the server's own directory.
func runCommandStdin(ctx context.Context, argv []string, identity string, sessionEnv []string, stdin, dir string, envOverride ...[]string) (stdout, stderr string, exitCode int) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	var outBuf, errBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	// Restrict the subprocess environment to prevent server credentials from
	// leaking into gt/bd calls. Pass identity via env var so commands can
	// optionally use it without requiring a --identity CLI flag on every command.
	env := minimalEnv()
	if len(envOverride) > 0 && envOverride[0] != nil {
		env = envOverride[0]
	}
	if identity != "" {
		env = stripEnvKey(env, "GT_PROXY_IDENTITY")
		env = append(env, "GT_PROXY_IDENTITY="+identity)
	}
	// Trusted session-identity env, derived server-side from the client cert
	// (session_env.go). Strip the keys from the base env unconditionally so
	// they can only ever carry the authenticated identity — this is what lets
	// a REMOTE polecat's proxied gt calls heartbeat its host-side session
	// (remote-polecat-execution.md §8.1).
	env = stripEnvKeys(env, sessionIdentityEnvKeys)
	env = append(env, sessionEnv...)
	cmd.Env = env
	err := cmd.Run()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			exitCode = exit.ExitCode()
		} else {
			exitCode = 1
		}
	}
	return outBuf.String(), errBuf.String(), exitCode
}

func (s *Server) rewriteBDCreateRepo(argv []string) ([]string, []string) {
	rewritten, beadsDir := beads.RewriteBDCreateRepoAlias(s.cfg.TownRoot, argv)
	if beadsDir != "" {
		return rewritten, beads.BuildMutationPinnedBDEnv(minimalEnv(), beadsDir)
	}
	if cmdIndex, ok := beads.BDSubcommandIndex(argv); ok && argv[cmdIndex] == "create" {
		return argv, beads.BuildMutationNeutralBDEnv(minimalEnv())
	}
	return argv, nil
}

func allowedSubcommand(cmd0 string, argv []string) (string, bool) {
	if cmd0 == "bd" {
		idx, ok := beads.BDSubcommandIndex(argv)
		if !ok {
			return "", false
		}
		return argv[idx], true
	}
	if len(argv) < 2 {
		return "", false
	}
	return argv[1], true
}

func stripEnvKey(env []string, key string) []string {
	prefix := key + "="
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}
