// Package polecat provides polecat workspace and session management.
package polecat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/constants"
	"github.com/steveyegge/gastown/internal/execution"
	"github.com/steveyegge/gastown/internal/git"
	"github.com/steveyegge/gastown/internal/nudge"
	"github.com/steveyegge/gastown/internal/rig"
	"github.com/steveyegge/gastown/internal/runtime"
	"github.com/steveyegge/gastown/internal/session"
	"github.com/steveyegge/gastown/internal/style"
	"github.com/steveyegge/gastown/internal/tmux"
	"github.com/steveyegge/gastown/internal/util"
)

// debugSession logs non-fatal errors during session startup when GT_DEBUG_SESSION=1.
func debugSession(context string, err error) {
	if os.Getenv("GT_DEBUG_SESSION") != "" && err != nil {
		fmt.Fprintf(os.Stderr, "[session-debug] %s: %v\n", context, err)
	}
}

// Session errors
var (
	ErrSessionRunning  = errors.New("session already running")
	ErrSessionNotFound = errors.New("session not found")
	ErrIssueInvalid    = errors.New("issue not found or tombstoned")
)

// startupNudgeTmux is the tmux surface verifyStartupNudgeDelivery's retry loop
// uses. Declared as an interface so the LOOP is testable, not just the pure
// helpers it calls.
//
// Every duplicate-delivery and lost-prompt defect in this area has lived in that
// loop's control flow rather than in the rules it evaluates, and each fix was
// guarded only by a test on the extracted helper — so reverting the wiring while
// leaving the helper intact kept shipping green.
type startupNudgeTmux interface {
	HasSession(session string) (bool, error)
	IsIdle(session string) bool
	InputBoxCleared(session string) bool
	NudgeSessionWithOpts(session, message string, opts tmux.NudgeOpts) error
}

// SessionManager handles polecat session lifecycle.
type SessionManager struct {
	tmux *tmux.Tmux
	rig  *rig.Rig

	// verifyTmux is what the startup-nudge verify loop talks to. Defaults to
	// tmux; tests substitute a fake to drive the loop itself.
	verifyTmux startupNudgeTmux

	// startPoller launches the queue drain. Seamed for the same reason as
	// verifyTmux, and for a sharper one: nudge.StartPoller re-executes
	// os.Executable() detached, which inside a test is the TEST binary — so a
	// test reaching this spawns an unattended copy of its own suite.
	startPoller func(townRoot, session string) (int, error)
}

// NewSessionManager creates a new polecat session manager for a rig.
func NewSessionManager(t *tmux.Tmux, r *rig.Rig) *SessionManager {
	return &SessionManager{
		tmux:        t,
		rig:         r,
		verifyTmux:  t,
		startPoller: nudge.StartPoller,
	}
}

// SessionStartOptions configures polecat session startup.
type SessionStartOptions struct {
	// WorkDir overrides the default working directory (polecat clone dir).
	WorkDir string

	// Issue is an optional issue ID to work on.
	Issue string

	// Command overrides the default "claude" command.
	Command string

	// Account specifies the account handle to use (overrides default).
	Account string

	// RuntimeConfigDir is resolved config directory for the runtime account.
	// If set, this is injected as an environment variable.
	RuntimeConfigDir string

	// Agent is the agent override for this polecat session (e.g., "codex", "gemini").
	// If set, GT_AGENT is written to the tmux session environment table so that
	// IsAgentAlive and waitForPolecatReady read the correct process names.
	Agent string

	// ReviewFix is true when the session is being started for a review-fix
	// dispatch. A session for a bead that records one is detected without it.
	ReviewFix bool
}

// SessionInfo contains information about a running polecat session.
type SessionInfo struct {
	// Polecat is the polecat name.
	Polecat string `json:"polecat"`

	// SessionID is the tmux session identifier.
	SessionID string `json:"session_id"`

	// Running indicates if the session is currently active.
	Running bool `json:"running"`

	// RigName is the rig this session belongs to.
	RigName string `json:"rig_name"`

	// Attached indicates if someone is attached to the session.
	Attached bool `json:"attached,omitempty"`

	// Created is when the session was created.
	Created time.Time `json:"created,omitempty"`

	// Windows is the number of tmux windows.
	Windows int `json:"windows,omitempty"`

	// LastActivity is when the session last had activity.
	LastActivity time.Time `json:"last_activity,omitempty"`
}

// SessionName generates the tmux session name for a polecat.
// Validates that the polecat name doesn't contain the rig prefix to prevent
// double-prefix bugs (e.g., "gt-gastown_manager-gastown_manager-142").
func (m *SessionManager) SessionName(polecat string) string {
	sessionName := session.PolecatSessionName(session.PrefixFor(m.rig.Name), polecat)

	// Validate session name format to detect double-prefix bugs
	if err := validateSessionName(sessionName, m.rig.Name); err != nil {
		// Log warning but don't fail - allow the session to be created
		// so we can track and clean up malformed sessions later
		fmt.Fprintf(os.Stderr, "Warning: malformed session name: %v\n", err)
	}

	return sessionName
}

// validateSessionName checks for double-prefix session names.
// Returns an error if the session name has the rig prefix duplicated.
// Example bad name: "gt-gastown_manager-gastown_manager-142"
func validateSessionName(sessionName, rigName string) error {
	// Expected format: gt-<rig>-<name>
	// Check if the name part starts with the rig prefix (indicates double-prefix bug)
	prefix := session.PrefixFor(rigName) + "-"
	if !strings.HasPrefix(sessionName, prefix) {
		return nil // Not our rig, can't validate
	}

	namePart := strings.TrimPrefix(sessionName, prefix)

	// Check if name part starts with rig name followed by hyphen
	// This indicates overflow name included rig prefix: gt-<rig>-<rig>-N
	if strings.HasPrefix(namePart, rigName+"-") {
		return fmt.Errorf("double-prefix detected: %s (expected format: gt-%s-<name>)",
			sessionName, rigName)
	}

	return nil
}

// polecatDir returns the parent directory for a polecat.
// This is polecats/<name>/ - the polecat's home directory.
func (m *SessionManager) polecatDir(polecat string) string {
	return filepath.Join(m.rig.Path, "polecats", polecat)
}

// clonePath returns the path where the git worktree lives.
// New structure: polecats/<name>/<rigname>/ - gives LLMs recognizable repo context.
// Falls back to old structure: polecats/<name>/ for backward compatibility.
func (m *SessionManager) clonePath(polecat string) string {
	// New structure: polecats/<name>/<rigname>/
	newPath := filepath.Join(m.rig.Path, "polecats", polecat, m.rig.Name)
	if info, err := os.Stat(newPath); err == nil && info.IsDir() {
		return newPath
	}

	// Old structure: polecats/<name>/ (backward compat)
	oldPath := filepath.Join(m.rig.Path, "polecats", polecat)
	if info, err := os.Stat(oldPath); err == nil && info.IsDir() {
		// Check if this is actually a git worktree (has .git file or dir)
		gitPath := filepath.Join(oldPath, ".git")
		if _, err := os.Stat(gitPath); err == nil {
			return oldPath
		}
	}

	// Default to new structure for new polecats
	return newPath
}

// freshBranchName returns a unique branch name for a new polecat session.
// Mirrors the naming convention in Manager.buildBranchName:
//   - polecat/<name>/<issue>@<timestamp> when an issue is known
//   - polecat/<name>-<timestamp> otherwise
//
// parseFreshBranchName is the structural inverse.
func (m *SessionManager) freshBranchName(polecatName, issue string) string {
	ts := strconv.FormatInt(time.Now().UnixMilli(), 36)
	if issue != "" {
		return fmt.Sprintf("polecat/%s/%s@%s", polecatName, issue, ts)
	}
	return fmt.Sprintf("polecat/%s-%s", polecatName, ts)
}

// freshBranchMeta holds the identity decoded from a branch produced by
// freshBranchName. ok=false means the branch does not match either format.
type freshBranchMeta struct {
	polecat string
	issue   string // empty when the branch has no issue binding
	ok      bool
}

// parseFreshBranchName is the structural inverse of freshBranchName. It
// does not consult git or the filesystem; it recognizes the two formats
// the formatter emits. Used in place of substring heuristics so that
// branch-naming changes can be made in a single place.
func parseFreshBranchName(branch string) freshBranchMeta {
	const prefix = "polecat/"
	if !strings.HasPrefix(branch, prefix) {
		return freshBranchMeta{}
	}
	rest := branch[len(prefix):]
	if slash := strings.Index(rest, "/"); slash >= 0 {
		// polecat/<name>/<issue>@<ts>
		if slash == 0 {
			return freshBranchMeta{}
		}
		name := rest[:slash]
		tail := rest[slash+1:]
		at := strings.LastIndex(tail, "@")
		if at <= 0 || at == len(tail)-1 {
			return freshBranchMeta{}
		}
		return freshBranchMeta{polecat: name, issue: tail[:at], ok: true}
	}
	// polecat/<name>-<ts> (no slash in rest)
	dash := strings.LastIndex(rest, "-")
	if dash <= 0 || dash == len(rest)-1 {
		return freshBranchMeta{}
	}
	return freshBranchMeta{polecat: rest[:dash], ok: true}
}

func (m *SessionManager) canonicalSessionStartPoint(g *git.Git) string {
	defaultBranch := ""
	if rigCfg, err := rig.LoadRigConfig(m.rig.Path); err == nil && rigCfg.DefaultBranch != "" {
		defaultBranch = rigCfg.DefaultBranch
	}
	if defaultBranch == "" {
		defaultBranch = g.RemoteDefaultBranch()
	}
	if defaultBranch == "" {
		return ""
	}
	return fmt.Sprintf("origin/%s", defaultBranch)
}

// shouldCreateFreshSessionBranch decides whether the session manager should
// replace the worktree's current branch with a new polecat branch based on
// the canonical remote base. Decisions are made from structured data —
// parseFreshBranchName output and the computed canonical branch — not from
// substring heuristics on the branch name.
func shouldCreateFreshSessionBranch(currentBranch, issue, canonicalBranch string) bool {
	meta := parseFreshBranchName(currentBranch)

	// Same-issue respawn: keep the existing polecat branch so preserved work
	// for this issue isn't discarded.
	if meta.ok && issue != "" && meta.issue == issue {
		return false
	}

	// On the canonical base branch — need a fresh polecat branch to work on.
	if canonicalBranch != "" && currentBranch == canonicalBranch {
		return true
	}

	// On some other polecat branch belonging to a different issue — fresh
	// branch is safer than inheriting unrelated preserved history.
	return issue != "" && meta.ok
}

func (m *SessionManager) ensureCanonicalSessionBranch(g *git.Git, polecat string, opts SessionStartOptions) string {
	currentBranch, err := g.CurrentBranch()
	if err != nil {
		return ""
	}

	startPoint := m.canonicalSessionStartPoint(g)
	if startPoint == "" {
		debugSession("canonical session start point unresolved", fmt.Errorf("no default branch in rig config or remote"))
		return currentBranch
	}
	canonicalBranch := strings.TrimPrefix(startPoint, "origin/")
	if !shouldCreateFreshSessionBranch(currentBranch, opts.Issue, canonicalBranch) {
		return currentBranch
	}

	// Refresh origin refs before branching so recovered sessions start from the
	// canonical remote base instead of any preserved local polecat branch.
	if err := g.Fetch("origin"); err != nil {
		debugSession("fetch origin for canonical session branch", err)
	}

	exists, err := g.RefExists(startPoint)
	if err != nil {
		debugSession("check canonical session start point", err)
		return currentBranch
	}
	if !exists {
		debugSession("missing canonical session start point", fmt.Errorf("%s", startPoint))
		return currentBranch
	}

	newBranch := m.freshBranchName(polecat, opts.Issue)
	if err := g.CheckoutNewBranch(newBranch, startPoint); err != nil {
		debugSession("auto-checkout fresh branch on canonical base", err)
		return currentBranch
	}

	return newBranch
}

// hasPolecat checks if the polecat exists in this rig.
func (m *SessionManager) hasPolecat(polecat string) bool {
	polecatPath := m.polecatDir(polecat)
	info, err := os.Stat(polecatPath)
	if err != nil {
		return false
	}
	return info.IsDir()
}

// polecatSlot returns a unique integer slot index for this polecat based on its
// position among existing polecat directories. This enables port offsetting and
// resource isolation when multiple polecats run in parallel (GH#954).
func (m *SessionManager) polecatSlot(polecat string) int {
	polecatsDir := filepath.Join(m.rig.Path, "polecats")
	entries, err := os.ReadDir(polecatsDir)
	if err != nil {
		return 0
	}
	slot := 0
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if e.Name() == polecat {
			return slot
		}
		slot++
	}
	return slot
}

// Start creates and starts a new session for a polecat.
func (m *SessionManager) Start(polecat string, opts SessionStartOptions) (retErr error) {
	if !m.hasPolecat(polecat) {
		return fmt.Errorf("%w: %s", ErrPolecatNotFound, polecat)
	}

	sessionID := m.SessionName(polecat)

	// Check if session already exists.
	// If an existing session's pane process has died, kill the stale session
	// and proceed rather than returning ErrSessionRunning (gt-jn40ft).
	//
	// For zombie detection, use IsAgentAlive directly rather than the
	// heartbeat-primary isSessionStale path. The pane process is often a
	// shell or wrapper that outlives the agent, so heartbeat-fresh + pane-PID
	// alive can hide a dead agent — wedging gt session restart with
	// ErrSessionRunning on the very zombie state recovery is meant to handle
	// (hq-k1ot / np-tt5s). A false-negative here is recoverable: Start is
	// about to (re)create the session, so killing a transiently-misclassified
	// healthy session just churns one creation cycle. Patrol-side cleanup
	// (manager.go:cleanupOrphanedDirs) intentionally keeps the conservative
	// isSessionProcessDead path to avoid killing healthy sessions during
	// transient pgrep/ps failures.
	running, err := m.tmux.HasSession(sessionID)
	if err != nil {
		return fmt.Errorf("checking session: %w", err)
	}
	if running {
		if m.tmux.IsAgentAlive(sessionID) {
			return fmt.Errorf("%w: %s", ErrSessionRunning, sessionID)
		}
		if err := m.tmux.KillSessionWithProcesses(sessionID); err != nil {
			return fmt.Errorf("killing stale session %s: %w", sessionID, err)
		}
	}

	// Determine working directory
	workDir := opts.WorkDir
	if workDir == "" {
		workDir = m.clonePath(polecat)
	}

	// Validate issue exists and isn't tombstoned BEFORE creating session.
	// This prevents CPU spin loops from agents retrying work on invalid issues.
	if opts.Issue != "" {
		if err := m.validateIssue(opts.Issue, workDir); err != nil {
			return err
		}
	}

	// Resolve runtime config for the agent that will actually run in this session.
	// When an explicit --agent override is provided (e.g., "codex"), use it to resolve
	// the correct agent config. Without this, ResolveRoleAgentConfig returns the default
	// role agent (usually Claude), causing WaitForRuntimeReady to poll for the wrong
	// prompt prefix and all fallback/nudge logic to use incorrect agent capabilities.
	// This was the root cause of gt-1j3m: Codex polecats sat idle because the startup
	// sequence used Claude's ReadyPromptPrefix ("❯ ") to detect readiness in a Codex
	// session, timing out instead of using Codex's delay-based readiness.
	townRoot := filepath.Dir(m.rig.Path)
	var runtimeConfig *config.RuntimeConfig
	if opts.Agent != "" {
		rc, _, err := config.ResolveAgentConfigWithOverride(townRoot, m.rig.Path, opts.Agent)
		if err != nil {
			return fmt.Errorf("resolving agent config for %s: %w", opts.Agent, err)
		}
		runtimeConfig = rc
	} else {
		runtimeConfig = config.ResolveRoleAgentConfig("polecat", townRoot, m.rig.Path)
	}

	// Ensure runtime settings exist in the shared polecats parent directory.
	// Settings are passed to Claude Code via --settings flag.
	polecatSettingsDir := config.RoleSettingsDir("polecat", m.rig.Path)
	if err := runtime.EnsureSettingsForRole(polecatSettingsDir, workDir, "polecat", runtimeConfig); err != nil {
		return fmt.Errorf("ensuring runtime settings: %w", err)
	}

	// Get fallback info to determine beacon content based on agent capabilities.
	// Non-hook agents need "Run gt prime" in beacon; work instructions come as delayed nudge.
	fallbackInfo := runtime.GetStartupFallbackInfo(runtimeConfig)

	// Build startup command with beacon for predecessor discovery.
	// Configure beacon based on agent's hook/prompt capabilities.
	address := session.BeaconRecipient("polecat", polecat, m.rig.Name)
	beaconConfig := session.BeaconConfig{
		Recipient:               address,
		Sender:                  "witness",
		Topic:                   "assigned",
		MolID:                   opts.Issue,
		IncludePrimeInstruction: fallbackInfo.IncludePrimeInBeacon,
		ExcludeWorkInstructions: fallbackInfo.SendStartupNudge,
	}
	beacon := session.FormatStartupBeacon(beaconConfig)
	startupNudgeContent := runtime.StartupNudgeContent()
	startupPromptFallback := session.BuildStartupPrompt(beaconConfig, startupNudgeContent)

	command := opts.Command
	if command == "" {
		var err error
		command, err = config.BuildStartupCommandFromConfig(config.AgentEnvConfig{
			Role:        "polecat",
			Rig:         m.rig.Name,
			AgentName:   polecat,
			TownRoot:    townRoot,
			Prompt:      beacon,
			Issue:       opts.Issue,
			Topic:       "assigned",
			SessionName: sessionID,
		}, m.rig.Path, beacon, opts.Agent)
		if err != nil {
			return fmt.Errorf("building startup command: %w", err)
		}
	}
	// Compute environment vars BEFORE creating the session so they can be
	// passed to tmux via -e flags. Setting env via SetEnvironment after the
	// pane starts only affects newly spawned panes — the running pane (and
	// any subprocess Claude spawns, e.g. bd) keeps its original env (gt-neycp).
	//
	// GT_BRANCH and GT_POLECAT_PATH are critical for gt done's nuked-worktree
	// fallback: when the polecat's cwd is deleted before gt done finishes,
	// these env vars allow branch detection and path resolution without a
	// working directory.
	polecatGitBranch := ""
	if g := git.NewGit(workDir); g != nil {
		polecatGitBranch = m.ensureCanonicalSessionBranch(g, polecat, opts)
	}
	// Generate the GASTA run ID — the root identifier for all telemetry emitted
	// by this polecat session and its subprocesses (bd, mail, …).
	runID := uuid.New().String()
	envVars := config.AgentEnv(config.AgentEnvConfig{
		Role:             "polecat",
		Rig:              m.rig.Name,
		AgentName:        polecat,
		TownRoot:         townRoot,
		RuntimeConfigDir: opts.RuntimeConfigDir,
		Agent:            opts.Agent,
		SessionName:      sessionID,
	})
	// AgentEnv already sets GT_ROLE, GT_RIG, GT_POLECAT, BD_ACTOR,
	// BD_DOLT_AUTO_COMMIT, etc. Layer in polecat-session-specific vars.
	envVars["GT_POLECAT_PATH"] = workDir
	maps.Copy(envVars, ReviewFixHooksEnv(beads.New(m.rig.BeadsPath()), townRoot,
		fmt.Sprintf("%s/polecats/%s", m.rig.Name, polecat), workDir, opts.ReviewFix))
	envVars["GT_TOWN_ROOT"] = townRoot
	envVars["GT_RUN"] = runID
	envVars["POLECAT_SLOT"] = fmt.Sprintf("%d", m.polecatSlot(polecat))
	envVars["GT_PROCESS_NAMES"] = strings.Join(config.ResolveProcessNames(runtimeConfig.ResolvedAgent, runtimeConfig.Command, runtimeConfig.Args...), ",")
	if polecatGitBranch != "" {
		envVars["GT_BRANCH"] = polecatGitBranch
	}
	// AgentEnv only emits GT_AGENT when opts.Agent is non-empty (explicit override).
	// Fallback for the no-override path so the tmux session table has GT_AGENT
	// for show-environment lookups.
	if _, hasGTAgent := envVars["GT_AGENT"]; !hasGTAgent && runtimeConfig.ResolvedAgent != "" {
		envVars["GT_AGENT"] = runtimeConfig.ResolvedAgent
	}
	// Custom agent config dir env (e.g., GEMINI_CONFIG_DIR) for non-Claude agents.
	if runtimeConfig.Session != nil && runtimeConfig.Session.ConfigDirEnv != "" && opts.RuntimeConfigDir != "" {
		envVars[runtimeConfig.Session.ConfigDirEnv] = opts.RuntimeConfigDir
	}

	// Remote execution (docs/design/remote-polecat-execution.md §5): when the
	// rig's execution backend is remote, provision the worker here — the
	// design's provision hook, before any tmux session exists — and delegate
	// final command construction to the backend, which lands the agent argv
	// and session env in the remote process (§7.4). Local rigs keep the
	// exec-env-prefix command built above, unchanged.
	releaseSessionLock := func() {}
	if execCfg := rigExecutionConfig(m.rig.Path); execCfg.IsRemote() {
		if opts.Command != "" {
			return fmt.Errorf("explicit command override is not supported with remote execution backend %q", execCfg.BackendName())
		}
		agentArgv := runtimeConfig.BuildArgsWithPrompt(beacon)
		agentFiles, err := remoteAgentFiles(agentArgv)
		if err != nil {
			return fmt.Errorf("remote execution: %w", err)
		}
		// Held until the pane exists (see lockWorkerSession).
		unlock, err := m.lockWorkerSession(polecat)
		if err != nil {
			return err
		}
		releaseSessionLock = sync.OnceFunc(unlock)
		defer releaseSessionLock()
		prov, err := buildRemoteArgv(context.Background(), execCfg,
			execution.PolecatSpec{Rig: m.rig.Name, Polecat: polecat, Session: sessionID, Branch: remoteSessionBranch(polecatGitBranch), Files: agentFiles, Config: execCfg},
			agentArgv, envVars)
		if err != nil {
			return fmt.Errorf("remote execution: %w", err)
		}
		// From here the worker is provisioned; if any later step of Start fails
		// (and thus returns a non-nil error), release it so we never orphan an
		// off-host worker (remote-polecat-execution §9.5).
		defer func() {
			if retErr != nil {
				releaseSessionLock() // no-op once the pane was created
				m.teardownFailedStart(prov, polecat, sessionID)
			}
		}()
		// exec so the launcher replaces the pane shell: the pane command is
		// prefixed with "cd <workDir> &&", and a shell that only exec-optimizes
		// a lone simple command (bash < 5.1) would otherwise stay as the pane
		// process and defeat pane_current_command detection.
		command = "exec " + shellJoinArgv(prov.argv)
		// The host pane runs the backend's launcher, not the agent, so
		// process-name liveness must track the launcher; agent liveness is
		// heartbeat-only for remote backends (§8.1).
		envVars["GT_PROCESS_NAMES"] = filepath.Base(prov.argv[0])
	}

	// Create session with command and env vars via -e flags so the initial
	// shell — and Claude's subprocesses (notably bd) — inherit them from the start.
	// See: https://github.com/anthropics/gastown/issues/280 (race condition fix)
	if err := m.tmux.NewSessionWithCommandAndEnv(sessionID, workDir, command, envVars); err != nil {
		return fmt.Errorf("creating session: %w", err)
	}
	releaseSessionLock()

	// Record agent's pane_id for ZFC-compliant liveness checks (gt-qmsx).
	// Declared pane identity replaces process-tree inference in IsRuntimeRunning
	// and FindAgentPane. Legacy sessions without GT_PANE_ID fall back to scanning.
	if paneID, err := m.tmux.GetPaneID(sessionID); err == nil {
		debugSession("SetEnvironment GT_PANE_ID", m.tmux.SetEnvironment(sessionID, "GT_PANE_ID", paneID))
	}

	// Hook the issue to the polecat if provided via --issue flag
	if opts.Issue != "" {
		agentID := fmt.Sprintf("%s/polecats/%s", m.rig.Name, polecat)
		if err := m.hookIssue(opts.Issue, agentID, workDir); err != nil {
			style.PrintWarning("could not hook issue %s: %v", opts.Issue, err)
		}
	}

	// Apply theme (non-fatal)
	theme := tmux.ResolveSessionTheme(townRoot, m.rig.Name, "polecat", polecat)
	debugSession("ConfigureGasTownSession", m.tmux.ConfigureGasTownSession(sessionID, theme, m.rig.Name, polecat, "polecat"))

	// Set pane-died hook for crash detection (non-fatal)
	agentID := fmt.Sprintf("%s/%s", m.rig.Name, polecat)
	debugSession("SetPaneDiedHook", m.tmux.SetPaneDiedHook(sessionID, agentID))

	// Wait for Claude to start (non-fatal)
	debugSession("WaitForCommand", m.tmux.WaitForCommand(sessionID, constants.SupportedShells, constants.ClaudeStartTimeout))

	// Accept startup dialogs (workspace trust + bypass permissions) if they appear
	debugSession("AcceptStartupDialogs", m.tmux.AcceptStartupDialogs(sessionID))
	if err := m.tmux.CheckStartupBlocked(sessionID); err != nil {
		_ = m.tmux.KillSessionWithProcesses(sessionID)
		return fmt.Errorf("startup blocked: %w", err)
	}

	// Wait for runtime to be fully ready at the prompt (not just started).
	// Uses prompt-based polling for agents with ReadyPromptPrefix (e.g., Claude "❯ "),
	// falling back to ReadyDelayMs sleep for agents without prompt detection.
	debugSession("WaitForRuntimeReady", m.tmux.WaitForRuntimeReady(sessionID, runtimeConfig, constants.ClaudeStartTimeout))
	if err := m.tmux.CheckStartupBlocked(sessionID); err != nil {
		_ = m.tmux.KillSessionWithProcesses(sessionID)
		return fmt.Errorf("startup blocked: %w", err)
	}

	// Set when the startup nudge stranded and its text was cleared, so the verify
	// pass below re-delivers instead of trusting the now-empty input box.
	startupNudgeStranded := false

	// Handle fallback nudges for non-hook agents.
	// See StartupFallbackInfo in runtime package for the fallback matrix.
	if fallbackInfo.SendBeaconNudge {
		// Promptless runtimes need the full startup prompt delivered via nudge so
		// the agent sees both the beacon and the initial work instructions.
		debugSession("DeliverStartupPromptFallback",
			runtime.DeliverStartupPromptFallback(m.tmux, sessionID, startupPromptFallback, runtimeConfig, constants.ClaudeStartTimeout))
	} else {
		if fallbackInfo.StartupNudgeDelayMs > 0 {
			// Wait for agent to finish processing the beacon + gt prime before sending
			// work instructions. Prompt-capable runtimes already got the beacon as the
			// initial CLI prompt, so they only need the delayed startup nudge here.
			primeWaitRC := runtime.RuntimeConfigWithMinDelay(runtimeConfig, fallbackInfo.StartupNudgeDelayMs)
			debugSession("WaitForPrimeReady", m.tmux.WaitForRuntimeReady(sessionID, primeWaitRC, constants.ClaudeStartTimeout))
		}

		if fallbackInfo.SendStartupNudge {
			// Send work instructions via nudge.
			//
			// TownRoot matters here as much as on the wait-idle and mail-router
			// paths (gt-zlfq): a bare NudgeSession gets neither it nor strand
			// handling, so the delivery also skips the cross-process flock. A
			// polecat that never receives its prompt sits idle, is reaped, and its
			// bead is reassigned — the churn tracked in gt-azm0.
			//
			// ClearOnStrand is only safe when something re-delivers, and the only
			// re-delivery is verifyStartupNudgeDelivery — which returns
			// immediately for a runtime without a ReadyPromptPrefix, since it
			// cannot tell "idle at prompt" from "busy". SendStartupNudge is set
			// for ANY hookless agent, and presets like auggie and amp have no
			// prefix, so clearing for those would wipe the work prompt with
			// nothing to re-send it — "strictly worse than leaving it", by this
			// package's own contract. For them the stranded text stays put and
			// the agent's deferred auto-submit remains the delivery path.
			clearOnStrand := verifyWillRedeliver(runtimeConfig)
			nudgeErr := m.tmux.NudgeSessionWithOpts(sessionID, startupNudgeContent,
				tmux.NudgeOpts{TownRoot: m.townRoot(), ClearOnStrand: clearOnStrand})
			debugSession("SendStartupNudge", nudgeErr)
			if errors.Is(nudgeErr, tmux.ErrNudgeStranded) && !errors.Is(nudgeErr, tmux.ErrNudgeStrandNotCleared) {
				// The prompt was typed, then wiped by ClearOnStrand. The agent is
				// still busy and its box is now empty, so the verify gate below
				// would read that as "delivered" and skip the retry. Force the
				// first attempt to re-nudge unconditionally.
				//
				// Only when the clear actually SUCCEEDED. If the C-u failed the
				// text is still in the box and the agent's deferred auto-submit
				// will deliver it, so forcing a re-delivery would submit the work
				// prompt twice and could start the bead twice. In that case leave
				// the normal busy/cleared gate to decide.
				startupNudgeStranded = true
			}
		}
	}

	// Verify startup nudge was delivered: poll for idle prompt and retry if lost.
	// This fixes the Mode B race where the nudge arrives before Claude Code is ready,
	// causing the polecat to sit idle at an empty prompt. See GH#1379.
	if fallbackInfo.SendStartupNudge {
		verifyContent := startupNudgeContent
		if fallbackInfo.SendBeaconNudge {
			verifyContent = startupPromptFallback
		}
		m.verifyStartupNudgeDelivery(sessionID, runtimeConfig, verifyContent, startupNudgeStranded)
	}

	// Verify beacon delivery for hook+prompt agents (Mode A, hi-y44).
	// Fresh spawns may show the Claude Code splash screen with the CLI beacon
	// pre-filled but not auto-submitted. If the agent is still idle after startup,
	// re-deliver the work instructions via nudge to kick it into action.
	// Runs asynchronously: verifyStartupNudgeDelivery sleeps before checking, so a
	// synchronous call would add ~25s to every successful polecat startup on the
	// common gt sling path. Non-fatal: the witness zombie patrol handles unrecovered stalls.
	if !fallbackInfo.SendBeaconNudge && !fallbackInfo.SendStartupNudge {
		go m.verifyStartupNudgeDelivery(sessionID, runtimeConfig, startupNudgeContent, startupNudgeStranded)
	}

	// Legacy fallback for other startup paths (non-fatal)
	_ = runtime.RunStartupFallback(m.tmux, sessionID, "polecat", runtimeConfig)

	// Verify session survived startup - if the command crashed, the session may have died.
	// Without this check, Start() would return success even if the pane died during initialization.
	running, err = m.tmux.HasSession(sessionID)
	if err != nil {
		return fmt.Errorf("verifying session: %w", err)
	}
	if !running {
		return fmt.Errorf("session %s died during startup (agent command may have failed)", sessionID)
	}
	if status := m.tmux.CheckSessionHealth(sessionID, 0); status != tmux.SessionHealthy {
		_ = m.tmux.KillSessionWithProcesses(sessionID)
		return fmt.Errorf("session %s unhealthy during startup: %s", sessionID, status)
	}

	// Validate GT_AGENT is set. Without GT_AGENT, IsAgentAlive falls back to
	// ["node", "claude"] process detection and witness patrol will auto-nuke
	// polecats running non-Claude agents (e.g., opencode). Fail fast.
	gtAgent, _ := m.tmux.GetEnvironment(sessionID, "GT_AGENT")
	if gtAgent == "" {
		_ = m.tmux.KillSessionWithProcesses(sessionID)
		return fmt.Errorf("GT_AGENT not set in session %s (command=%q); "+
			"witness patrol will misidentify this polecat as a zombie and auto-nuke it. "+
			"Ensure RuntimeConfig.ResolvedAgent is set during agent config resolution",
			sessionID, runtimeConfig.Command)
	}

	// Track PID for defense-in-depth orphan cleanup (non-fatal)
	_ = session.TrackSessionPID(townRoot, sessionID, m.tmux)

	// Touch initial heartbeat so liveness detection works from the start (gt-qjtq).
	// Subsequent touches happen on every gt command via persistentPreRun.
	TouchSessionHeartbeatWithState(townRoot, sessionID, HeartbeatWorking, SpawnHeartbeatContext, "")

	// Stream polecat's Claude Code JSONL conversation log to VictoriaLogs (opt-in).
	if os.Getenv("GT_LOG_AGENT_OUTPUT") == "true" && os.Getenv("GT_OTEL_LOGS_URL") != "" {
		if err := session.ActivateAgentLogging(sessionID, workDir, runID); err != nil {
			// Non-fatal: observability failure must never block agent startup.
			debugSession("ActivateAgentLogging", err)
		}
	}

	// Record the agent instantiation event (GASTA root span).
	session.RecordAgentInstantiateFromDir(context.Background(), runID, runtimeConfig.ResolvedAgent,
		"polecat", polecat, sessionID, m.rig.Name, townRoot, opts.Issue, workDir)

	return nil
}

// townRoot returns the Gas Town workspace root that owns this manager's rig.
// Needed for nudge delivery options (the cross-process flock is keyed under the
// town) and heartbeat lookups.
func (m *SessionManager) townRoot() string {
	return filepath.Dir(m.rig.Path)
}

// isSessionStale checks if a tmux session's pane process has died.
// A stale session exists in tmux but its main process (the agent) is no longer running.
// This happens when the agent crashes during startup but tmux keeps the dead pane.
// Delegates to isSessionProcessDead to avoid duplicating process-check logic (gt-qgzj1h).
func (m *SessionManager) isSessionStale(sessionID string) bool {
	return isSessionProcessDead(m.tmux, sessionID, filepath.Dir(m.rig.Path))
}

// Stop terminates a polecat session.
func (m *SessionManager) Stop(polecat string, force bool) error {
	sessionID := m.SessionName(polecat)

	running, err := m.tmux.HasSession(sessionID)
	if err != nil {
		return fmt.Errorf("checking session: %w", err)
	}
	if !running {
		return ErrSessionNotFound
	}

	// Try graceful shutdown first
	if !force {
		_ = m.tmux.SendKeysRaw(sessionID, "C-c")
		session.WaitForSessionExit(m.tmux, sessionID, constants.GracefulShutdownTimeout)
	}

	// Use KillSessionWithProcesses to ensure all descendant processes are killed.
	// This prevents orphan bash processes from Claude's Bash tool surviving session termination.
	if err := m.tmux.KillSessionWithProcesses(sessionID); err != nil {
		return fmt.Errorf("killing session: %w", err)
	}

	return nil
}

// IsRunning checks if a polecat session is active and healthy.
// Checks both tmux session existence AND agent process liveness to avoid
// reporting zombie sessions (tmux alive but Claude dead) as "running".
func (m *SessionManager) IsRunning(polecat string) (bool, error) {
	sessionID := m.SessionName(polecat)
	status := m.tmux.CheckSessionHealth(sessionID, 0)
	return status == tmux.SessionHealthy, nil
}

// Status returns detailed status for a polecat session.
func (m *SessionManager) Status(polecat string) (*SessionInfo, error) {
	sessionID := m.SessionName(polecat)

	running, err := m.tmux.HasSession(sessionID)
	if err != nil {
		return nil, fmt.Errorf("checking session: %w", err)
	}

	info := &SessionInfo{
		Polecat:   polecat,
		SessionID: sessionID,
		Running:   running,
		RigName:   m.rig.Name,
	}

	if !running {
		return info, nil
	}

	tmuxInfo, err := m.tmux.GetSessionInfo(sessionID)
	if err != nil {
		return info, nil
	}

	info.Attached = tmuxInfo.Attached
	info.Windows = tmuxInfo.Windows

	if tmuxInfo.Created != "" {
		formats := []string{
			"2006-01-02 15:04:05",
			"Mon Jan 2 15:04:05 2006",
			"Mon Jan _2 15:04:05 2006",
			time.ANSIC,
			time.UnixDate,
		}
		for _, format := range formats {
			if t, err := time.Parse(format, tmuxInfo.Created); err == nil {
				info.Created = t
				break
			}
		}
	}

	if tmuxInfo.Activity != "" {
		var activityUnix int64
		if _, err := fmt.Sscanf(tmuxInfo.Activity, "%d", &activityUnix); err == nil && activityUnix > 0 {
			info.LastActivity = time.Unix(activityUnix, 0)
		}
	}

	return info, nil
}

// List returns information about all sessions for this rig.
// This includes polecats, witness, refinery, and crew sessions.
// Use ListPolecats() to get only polecat sessions.
func (m *SessionManager) List() ([]SessionInfo, error) {
	sessions, err := m.tmux.ListSessions()
	if err != nil {
		return nil, err
	}

	prefix := session.PrefixFor(m.rig.Name) + "-"
	var infos []SessionInfo

	for _, sessionID := range sessions {
		if !strings.HasPrefix(sessionID, prefix) {
			continue
		}

		polecat := strings.TrimPrefix(sessionID, prefix)
		infos = append(infos, SessionInfo{
			Polecat:   polecat,
			SessionID: sessionID,
			Running:   true,
			RigName:   m.rig.Name,
		})
	}

	return infos, nil
}

// ListPolecats returns information only about polecat sessions for this rig.
// Filters out witness, refinery, and crew sessions.
func (m *SessionManager) ListPolecats() ([]SessionInfo, error) {
	infos, err := m.List()
	if err != nil {
		return nil, err
	}

	var filtered []SessionInfo
	for _, info := range infos {
		// Skip non-polecat sessions
		if info.Polecat == "witness" || info.Polecat == "refinery" || strings.HasPrefix(info.Polecat, "crew-") {
			continue
		}
		filtered = append(filtered, info)
	}

	return filtered, nil
}

// Attach attaches to a polecat session.
func (m *SessionManager) Attach(polecat string) error {
	sessionID := m.SessionName(polecat)

	running, err := m.tmux.HasSession(sessionID)
	if err != nil {
		return fmt.Errorf("checking session: %w", err)
	}
	if !running {
		return ErrSessionNotFound
	}

	return m.tmux.AttachSession(sessionID)
}

// Capture returns the recent output from a polecat session.
func (m *SessionManager) Capture(polecat string, lines int) (string, error) {
	sessionID := m.SessionName(polecat)

	running, err := m.tmux.HasSession(sessionID)
	if err != nil {
		return "", fmt.Errorf("checking session: %w", err)
	}
	if !running {
		return "", ErrSessionNotFound
	}

	return m.tmux.CapturePane(sessionID, lines)
}

// CaptureSession returns the recent output from a session by raw session ID.
func (m *SessionManager) CaptureSession(sessionID string, lines int) (string, error) {
	running, err := m.tmux.HasSession(sessionID)
	if err != nil {
		return "", fmt.Errorf("checking session: %w", err)
	}
	if !running {
		return "", ErrSessionNotFound
	}

	return m.tmux.CapturePane(sessionID, lines)
}

// Inject sends a message to a polecat session.
func (m *SessionManager) Inject(polecat, message string) error {
	sessionID := m.SessionName(polecat)

	running, err := m.tmux.HasSession(sessionID)
	if err != nil {
		return fmt.Errorf("checking session: %w", err)
	}
	if !running {
		return ErrSessionNotFound
	}

	debounceMs := 200 + (len(message)/1024)*100
	if debounceMs > 1500 {
		debounceMs = 1500
	}

	return m.tmux.SendKeysDebounced(sessionID, message, debounceMs)
}

// StopAll terminates all polecat sessions for this rig.
func (m *SessionManager) StopAll(force bool) error {
	infos, err := m.ListPolecats()
	if err != nil {
		return err
	}

	var errs []error
	for _, info := range infos {
		if err := m.Stop(info.Polecat, force); err != nil {
			errs = append(errs, fmt.Errorf("stopping %s: %w", info.Polecat, err))
		}
	}

	return errors.Join(errs...)
}

// resolveBeadsDir determines the correct working directory for bd commands
// on a given issue. This enables cross-rig beads resolution via routes.jsonl.
// This is the core fix for GitHub issue #1056.
func (m *SessionManager) resolveBeadsDir(issueID, fallbackDir string) string {
	townRoot := filepath.Dir(m.rig.Path)
	return beads.ResolveHookDir(townRoot, issueID, fallbackDir)
}

// validateIssue checks that an issue exists and is not in a terminal state.
// This must be called before starting a session to avoid CPU spin loops
// from agents retrying work on invalid issues.
func (m *SessionManager) validateIssue(issueID, workDir string) error {
	bdWorkDir := m.resolveBeadsDir(issueID, workDir)

	ctx, cancel := context.WithTimeout(context.Background(), constants.BdCommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bd", "show", issueID, "--json") //nolint:gosec // G204: bd is a trusted internal tool
	util.SetDetachedProcessGroup(cmd)
	cmd.Dir = bdWorkDir
	output, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("%w: %s", ErrIssueInvalid, issueID)
	}

	var issues []struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(output, &issues); err != nil {
		return fmt.Errorf("parsing issue: %w", err)
	}
	if len(issues) == 0 {
		return fmt.Errorf("%w: %s", ErrIssueInvalid, issueID)
	}
	if beads.IssueStatus(issues[0].Status).IsTerminal() {
		return fmt.Errorf("%w: %s has terminal status %s", ErrIssueInvalid, issueID, issues[0].Status)
	}
	return nil
}

// strandOutcome derives BOTH consequences of one send outcome from a single
// rule: whether a delivery is still owed, and whether the next attempt must
// re-deliver unconditionally.
//
// They are returned together deliberately. When these two were computed
// separately, the accounting excluded ErrNudgeStrandNotCleared while the loop
// control did not, so a failed clear recorded no debt yet still forced a resend:
// the prompt survived in a live input box, the agent's deferred auto-submit
// delivered it, and the forced retry submitted a second copy — starting the bead
// twice. Deriving both here makes that disagreement unrepresentable.
//
// "Owed" means the prompt was typed and something cleared it, so unless a later
// send succeeds the agent has no work instructions.
func strandOutcome(owedBefore bool, sendErr error) (owed, forceRedeliver bool) {
	if sendErr == nil {
		return false, false // submitted and verified
	}
	if errors.Is(sendErr, tmux.ErrNudgeStranded) {
		// A strand whose clear FAILED leaves the text in the box, where deferred
		// auto-submit is still a live delivery path: nothing is owed, and forcing
		// a re-delivery would deliver it twice.
		cleared := !errors.Is(sendErr, tmux.ErrNudgeStrandNotCleared)
		return cleared, cleared
	}
	// A non-strand error gave up before typing anything (both nudge-lock
	// timeouts, a ClearBeforeSend C-u failure), so it neither creates nor
	// discharges a debt, and there is nothing extra to re-deliver.
	return owedBefore, false
}

// startupNudgeAction is one iteration's verdict in verifyStartupNudgeDelivery.
type startupNudgeAction int

const (
	// startupNudgeDeliver: (re)send the prompt now.
	startupNudgeDeliver startupNudgeAction = iota
	// startupNudgeDone: delivery is confirmed; stop.
	startupNudgeDone
	// startupNudgeWait: inconclusive; look again next attempt, and do not act on
	// the input box in the meantime.
	startupNudgeWait
)

// decideStartupNudgeAction decides what to do from three observations: whether
// WE stranded and cleared our own text, whether the agent is busy, and whether
// its input box is empty.
//
// Split out as a pure function so the policy is testable as behavior. It is
// easy to get backwards, and both mistakes are costly: trusting "busy" as
// delivery skips the retry in exactly the strand case it exists for, while
// re-sending on a live delivery submits the startup prompt twice and can start
// the bead twice.
func decideStartupNudgeAction(stranded, busy, boxCleared bool) startupNudgeAction {
	if stranded {
		// We cleared our own text, so an empty box is our doing rather than
		// evidence the agent received anything. We owe a re-delivery.
		return startupNudgeDeliver
	}
	if !busy {
		// Idle means nothing is being processed, so the prompt was never
		// submitted — whether the box is empty (lost) or still holds it.
		return startupNudgeDeliver
	}
	if boxCleared {
		// Busy with an empty box: the prompt was submitted and is being worked.
		return startupNudgeDone
	}
	// Busy with text still in the box. It may be our own unsubmitted prompt, or
	// another sender's in-flight nudge — our own send can leave text behind
	// without reporting a strand (sendEnterVerified returns a plain "pane
	// content unchanged" error, and returns nil outright when it cannot capture
	// the pane). Nothing here distinguishes them, so do not type over it and do
	// not claim delivery; look again next attempt.
	return startupNudgeWait
}

// queueStartupNudge hands the startup prompt to the nudge queue and guarantees a
// drain, for the cases where re-typing it into the pane is unsafe or has been
// exhausted.
//
// Without this the prompt is simply lost: the retry path clears the box before
// each attempt, so abandoning the loop after a clear leaves the polecat with no
// work instructions at all — it sits idle, is reaped, and its bead is reassigned
// (gt-azm0). Best-effort by design; failures are logged, never fatal to startup.
func (m *SessionManager) queueStartupNudge(sessionID, content, reason string) {
	// filepath.Dir never returns "", so an empty-string check here would be dead
	// code. A relative root is the real hazard: nudge.Enqueue would join it onto
	// the caller's cwd and write a queue nothing drains.
	townRoot := m.townRoot()
	if !filepath.IsAbs(townRoot) {
		fmt.Fprintf(os.Stderr, "[startup-nudge] WARNING: cannot queue startup nudge for %s (%s): town root %q is not absolute\n",
			sessionID, reason, townRoot)
		return
	}
	if err := nudge.Enqueue(townRoot, sessionID, nudge.QueuedNudge{
		Sender:  "witness",
		Message: content,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "[startup-nudge] WARNING: queueing startup nudge for %s failed (%s): %v\n",
			sessionID, reason, err)
		return
	}
	if _, err := m.startPoller(townRoot, sessionID); err != nil {
		fmt.Fprintf(os.Stderr, "[startup-nudge] WARNING: queued startup nudge for %s but no poller (%s): %v\n",
			sessionID, reason, err)
	}
	fmt.Fprintf(os.Stderr, "[startup-nudge] queued startup nudge for %s (%s)\n", sessionID, reason)
}

// verifyStartupNudgeDelivery checks if the polecat started working after the
// startup nudge and retries the nudge if the agent is truly idle.
// This fixes the Mode B race condition (GH#1379) where the startup nudge arrives
// before Claude Code is ready, causing the polecat to sit idle.
//
// Uses IsIdle (not IsAtPrompt) to distinguish "idle at prompt" from "busy
// processing". IsIdle checks for the "esc to interrupt" busy indicator in
// Claude's status bar — if present, the agent is actively working even though
// the ❯ prompt may still be visible in the pane. This prevents the false-
// positive retries that interrupted Claude mid-processing (GH#3031).
//
// Non-fatal: if verification fails or times out, the session is left running.
// The witness zombie patrol will eventually detect and handle truly idle polecats.
// verifyWillRedeliver reports whether verifyStartupNudgeDelivery will actually
// run for this runtime. It mirrors that function's own early return, and gates
// ClearOnStrand: clearing the input box is only safe when a re-delivery follows.
func verifyWillRedeliver(rc *config.RuntimeConfig) bool {
	return rc != nil && rc.Tmux != nil && rc.Tmux.ReadyPromptPrefix != ""
}

func (m *SessionManager) verifyStartupNudgeDelivery(sessionID string, rc *config.RuntimeConfig, retryContent string, stranded bool) {
	// Only verify for agents with prompt detection. Without ReadyPromptPrefix,
	// we can't distinguish "idle at prompt" from "busy processing".
	if !verifyWillRedeliver(rc) {
		return
	}

	// Use configurable thresholds from operational config so operators can tune
	// via settings/config.json without rebuilding. Both fall back to compiled-in
	// defaults when no config is present. (Re-wired after revert of #3100.)
	townRoot := filepath.Dir(m.rig.Path)
	opCfg := config.LoadOperationalConfig(townRoot)
	sessionCfg := opCfg.GetSessionConfig()
	verifyDelay := sessionCfg.StartupNudgeVerifyDelayD()
	maxRetries := sessionCfg.StartupNudgeMaxRetriesV()

	if strings.TrimSpace(retryContent) == "" {
		retryContent = runtime.StartupNudgeContent()
	}

	// owedDelivery records a FACT rather than a probe result: we have typed the
	// prompt and something cleared it, so unless a later send succeeds the agent
	// has no work instructions. Deriving this from a pane probe instead is what
	// let the queue be skipped — a probe taken after our own clear reads as
	// "busy with an empty box", i.e. delivered.
	owedDelivery := stranded // Start's ClearOnStrand already emptied the box
	delivered := false

	for attempt := 1; attempt <= maxRetries; attempt++ {
		// Wait for the agent to process the nudge before checking.
		time.Sleep(verifyDelay)

		running, err := m.verifyTmux.HasSession(sessionID)
		if err == nil && !running {
			return // Session is genuinely gone — there is nobody to deliver to
		}
		if err != nil {
			// HasSession maps only ErrSessionNotFound/ErrNoServer to (false, nil);
			// anything else is a transient tmux failure, NOT proof the session
			// died. Returning here would abandon a prompt an earlier clear has
			// already erased, so break into the deliver-or-queue block instead.
			fmt.Fprintf(os.Stderr, "[startup-nudge] session check failed for %s: %v\n", sessionID, err)
			break
		}

		switch decideStartupNudgeAction(stranded, !m.verifyTmux.IsIdle(sessionID), m.verifyTmux.InputBoxCleared(sessionID)) {
		case startupNudgeDone:
			delivered = true
			return
		case startupNudgeWait:
			continue
		}
		stranded = false // only a fresh strand forces the next attempt

		fmt.Fprintf(os.Stderr, "[startup-nudge] attempt %d/%d: re-delivering startup nudge to %s\n",
			attempt, maxRetries, sessionID)
		// ClearBeforeSend guards against typing onto leftover text: an idle
		// agent's box may still hold an unsubmitted beacon, and appending to it
		// would submit one fused instruction that Enter verification reports as
		// success.
		nErr := m.verifyTmux.NudgeSessionWithOpts(sessionID, retryContent,
			tmux.NudgeOpts{TownRoot: m.townRoot(), ClearOnStrand: true, ClearBeforeSend: true})
		var forceRedeliver bool
		owedDelivery, forceRedeliver = strandOutcome(owedDelivery, nErr)
		if nErr == nil {
			continue
		}
		if errors.Is(nErr, tmux.ErrNudgeStranded) {
			if attempt < maxRetries {
				fmt.Fprintf(os.Stderr, "[startup-nudge] attempt %d/%d stranded for %s; retrying\n",
					attempt, maxRetries, sessionID)
			}
			// Only a strand we actually cleared forces the next attempt to
			// re-deliver — from the same call that produced owedDelivery, so the
			// two cannot disagree.
			stranded = forceRedeliver
			continue
		}
		// Break, never return: NudgeSessionWithOpts has non-strand exits that
		// give up before typing anything (both nudge-lock timeouts, and a
		// ClearBeforeSend C-u failure). owedDelivery still records whatever an
		// earlier clear did, so fall through to the queue rather than dropping a
		// prompt we erased.
		fmt.Fprintf(os.Stderr, "[startup-nudge] retry nudge failed for %s: %v\n", sessionID, nErr)
		break
	}

	// Deliver-or-queue. Both inputs are facts this function established, not a
	// fresh pane probe: an immediate post-loop probe has no settle delay (every
	// in-loop check sleeps first, precisely because the agent needs time), so a
	// successful final send can still read idle and be queued as a duplicate.
	if !delivered && owedDelivery {
		m.queueStartupNudge(sessionID, retryContent, "prompt cleared without a confirmed delivery")
	}

	// If we exhausted retries and the agent is still idle, log a warning.
	// The witness zombie patrol will handle this case.
	if m.verifyTmux.IsIdle(sessionID) {
		fmt.Fprintf(os.Stderr, "[startup-nudge] WARNING: agent %s still idle after %d nudge retries\n",
			sessionID, maxRetries)
	}
}

// hookIssue pins an issue to a polecat's hook using bd update.
func (m *SessionManager) hookIssue(issueID, agentID, workDir string) error {
	bdWorkDir := m.resolveBeadsDir(issueID, workDir)

	ctx, cancel := context.WithTimeout(context.Background(), constants.BdCommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bd", "update", issueID, "--status=hooked", "--assignee="+agentID) //nolint:gosec // G204: bd is a trusted internal tool
	util.SetDetachedProcessGroup(cmd)
	cmd.Dir = bdWorkDir
	if err := beads.RunRelayed(cmd); err != nil {
		return fmt.Errorf("bd update failed: %w", err)
	}
	fmt.Printf("✓ Hooked issue %s to %s\n", issueID, agentID)
	return nil
}
