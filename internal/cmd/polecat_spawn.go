// Package cmd provides polecat spawning utilities for gt sling.
package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/constants"
	"github.com/steveyegge/gastown/internal/events"
	"github.com/steveyegge/gastown/internal/git"
	"github.com/steveyegge/gastown/internal/polecat"
	"github.com/steveyegge/gastown/internal/rig"
	"github.com/steveyegge/gastown/internal/style"
	"github.com/steveyegge/gastown/internal/tmux"
	"github.com/steveyegge/gastown/internal/witness"
	"github.com/steveyegge/gastown/internal/workspace"
)

// SpawnedPolecatInfo contains info about a spawned polecat session.
type SpawnedPolecatInfo struct {
	RigName     string // Rig name (e.g., "gastown")
	PolecatName string // Polecat name (e.g., "Toast")
	ClonePath   string // Path to polecat's git worktree
	SessionName string // Tmux session name (e.g., "gt-gastown-p-Toast")
	Pane        string // Tmux pane ID (empty until StartSession is called)
	BaseBranch  string // Effective base branch (e.g., "main", "integration/epic-id")
	Branch      string // Git branch name (for cleanup on rollback)
	Existing    bool   // The caller named this polecat, so rollback keeps it

	// Internal fields for deferred session start
	account string
	agent   string
	// reviewFix marks a session started for a review-fix dispatch.
	reviewFix bool
	configDir string
}

// AgentID returns the agent identifier (e.g., "gastown/polecats/Toast")
func (s *SpawnedPolecatInfo) AgentID() string {
	return fmt.Sprintf("%s/polecats/%s", s.RigName, s.PolecatName)
}

// SessionStarted returns true if the tmux session has been started.
func (s *SpawnedPolecatInfo) SessionStarted() bool {
	return s.Pane != ""
}

// SlingSpawnOptions contains options for spawning a polecat via sling.
type SlingSpawnOptions struct {
	TownRoot      string // Gas Town workspace root; falls back to cwd when empty
	Force         bool   // Force spawn even if polecat has uncommitted work
	Account       string // Claude Code account handle to use
	Create        bool   // Create polecat if it doesn't exist (currently always true for sling)
	HookBead      string // Bead ID to set as hook_bead at spawn time (atomic assignment)
	Agent         string // Agent override for this spawn (e.g., "gemini", "codex", "claude-haiku")
	BaseBranch    string // Override base branch for polecat worktree (e.g., "develop", "release/v2")
	ResumeBranch  string // Resume an existing branch (e.g. PR head) instead of creating polecat/<name>/<bead>@<ts>
	SkipAdmission bool   // Caller already holds a polecat admission reservation
	Polecat       string // Provision this existing polecat instead of picking or creating one
}

// slingPolecatManager is the part of polecat.Manager that spawning for sling uses.
type slingPolecatManager interface {
	CheckDoltHealth() error
	CheckDoltServerCapacity() error
	FindIdlePolecatContext(ctx context.Context, progress func(checked, total int)) (*polecat.Polecat, error)
	ReuseIdlePolecat(name string, opts polecat.AddOptions) (*polecat.Polecat, error)
	AllocateAndAdd(opts polecat.AddOptions) (string, *polecat.Polecat, error)
	Get(name string) (*polecat.Polecat, error)
	ReuseDecisionForPolecat(name string, state polecat.State) polecat.SlotReuseDecision
	ReleaseUnstartedReuse(name string) error
	Remove(name string, force bool) error
}

var newSlingPolecatManager = func(r *rig.Rig, g *git.Git, t *tmux.Tmux) slingPolecatManager {
	return polecat.NewManager(r, g, t)
}

// The idle-polecat scan is only an optimization over creating a fresh polecat,
// so it gets a time budget and reports on itself while it runs. Where the
// directory cap rules out a fresh one, it gets until idleScanLimit, which stays
// inside the daemon's 5m timeout on "gt scheduler run".
var (
	idleScanBudget                  = 60 * time.Second
	idleScanLimit                   = 3 * time.Minute
	idleScanProgressEvery           = 10 * time.Second
	slingProgressOut      io.Writer = os.Stderr
)

// SpawnPolecatForSling creates a fresh polecat and optionally starts its session.
// This is used by gt sling when the target is a rig name.
// The caller (sling) handles hook attachment and nudging.
func SpawnPolecatForSling(rigName string, opts SlingSpawnOptions) (info *SpawnedPolecatInfo, err error) {
	// Find workspace
	townRoot := opts.TownRoot
	if townRoot == "" {
		townRoot, err = workspace.FindFromCwdOrError()
		if err != nil {
			return nil, fmt.Errorf("not in a Gas Town workspace: %w", err)
		}
	}

	// Load rig config
	rigsConfigPath := filepath.Join(townRoot, "mayor", "rigs.json")
	rigsConfig, err := config.LoadRigsConfig(rigsConfigPath)
	if err != nil {
		rigsConfig = &config.RigsConfig{Rigs: make(map[string]config.RigEntry)}
	}

	g := git.NewGit(townRoot)
	rigMgr := rig.NewManager(townRoot, rigsConfig, g)
	r, err := rigMgr.GetRig(rigName)
	if err != nil {
		return nil, fmt.Errorf("rig '%s' not found", rigName)
	}

	// Get polecat manager (with tmux for session-aware allocation)
	polecatGit := git.NewGit(r.Path)
	t := tmux.NewTmux()
	polecatMgr := newSlingPolecatManager(r, polecatGit, t)

	// Pre-spawn Dolt health check (gt-94llt7): verify Dolt is reachable before
	// allocating a polecat. Prevents orphaned polecats when Dolt is down.
	if err := polecatMgr.CheckDoltHealth(); err != nil {
		return nil, fmt.Errorf("pre-spawn health check failed: %w", err)
	}

	// Pre-spawn admission control (gt-1obzke): verify Dolt server has connection
	// capacity before spawning. Prevents connection storms during mass sling.
	if err := polecatMgr.CheckDoltServerCapacity(); err != nil {
		return nil, fmt.Errorf("admission control: %w", err)
	}

	if blocked, reason := IsRigParkedOrDocked(townRoot, rigName); blocked {
		undoCmd := "gt rig unpark"
		if reason == "docked" {
			undoCmd = "gt rig undock"
		}
		return nil, fmt.Errorf("cannot sling to %s rig %q\n%s %s", reason, rigName, undoCmd, rigName)
	}

	var admission *polecatAdmissionHandle
	if !opts.SkipAdmission {
		admission, _, err = acquirePolecatAdmissionFn(townRoot, rigName, opts.HookBead, "spawn-or-reuse")
		if err != nil {
			return nil, err
		}
		defer admission.Release()
	}

	// Per-rig concurrency cap (scheduler.max_polecats_per_rig): bound how many
	// polecats a single rig can run at once so one busy rig cannot starve the
	// rest of the town. Off by default (<= 0). This is the hard backstop that
	// applies to every spawn path; the scheduler also filters at dispatch time
	// (capacity.LimitPerRig) so deferred-mode beads stay pending instead of
	// failing here. Surface a settings-load error rather than silently spawning
	// past the cap — a corrupt town config should fail loud, not fail open.
	townSettings, err := config.LoadOrCreateTownSettings(config.TownSettingsPath(townRoot))
	if err != nil {
		return nil, fmt.Errorf("loading town settings for per-rig cap: %w", err)
	}
	if maxPerRig := townSettings.Scheduler.GetMaxPolecatsPerRig(); maxPerRig > 0 {
		rigWorking := workingPolecatCounts(townRoot)[rigName]
		if rigWorking >= maxPerRig {
			return nil, fmt.Errorf("rig %s polecat cap reached: %d working polecats (max %d). "+
				"Raise the limit with 'gt config set scheduler.max_polecats_per_rig N', "+
				"or wait for in-flight polecats to finish",
				rigName, rigWorking, maxPerRig)
		}
	}

	// Per-bead respawn circuit breaker (clown show #22):
	// Track how many times this bead has been slung. Block after N attempts
	// to prevent witness→deacon→sling feedback loops.
	if opts.HookBead != "" && !opts.Force {
		if witness.ShouldBlockRespawn(townRoot, opts.HookBead) {
			maxRespawns := config.LoadOperationalConfig(townRoot).GetWitnessConfig().MaxBeadRespawnsV()
			return nil, fmt.Errorf("respawn limit reached for %s (%d attempts). "+
				"This bead keeps failing — investigate before re-dispatching.\n"+
				"Override: gt sling %s %s --force\n"+
				"Reset:    gt sling respawn-reset %s",
				opts.HookBead, maxRespawns,
				opts.HookBead, rigName, opts.HookBead)
		}
		// Counted only once a polecat is obtained: an attempt that failed or
		// was killed on the way never respawned the bead.
		defer func() {
			if err == nil {
				witness.RecordBeadRespawn(townRoot, opts.HookBead)
			}
		}()
	}

	checkDirCap := func() error {
		return polecat.CheckDirCap(rigName, filepath.Join(townRoot, rigName, "polecats"),
			polecat.EffectivePolecatDirCap(r.GetIntConfig("max_polecats")))
	}

	// Persistent polecat model (gt-4ac): try to reuse an idle polecat first.
	// Idle polecats have completed their work but kept their sandbox (worktree).
	// Reusing avoids the overhead of creating a new worktree.
	var idlePolecat *polecat.Polecat
	var scanOverran bool
	var findErr error
	if opts.Polecat != "" {
		// The gate the idle scan applies. ReuseIdlePolecat kills the session of
		// a polecat with no issue before it decides, so a busy one stops here.
		named, getErr := polecatMgr.Get(opts.Polecat)
		if getErr != nil {
			return nil, fmt.Errorf("cannot put %s on a work branch for %s: %w", opts.Polecat, opts.HookBead, getErr)
		}
		if d := polecatMgr.ReuseDecisionForPolecat(opts.Polecat, named.State); named.State != polecat.StateIdle || !d.Reusable {
			return nil, fmt.Errorf("cannot put %s on a work branch for %s: %w: state %s, %s",
				opts.Polecat, opts.HookBead, polecat.ErrPolecatNeedsRecovery, named.State, d.Reason)
		}
		idlePolecat = named
	} else {
		idlePolecat, scanOverran, findErr = findIdlePolecatWithinBudget(polecatMgr, checkDirCap)
	}
	if scanOverran {
		// The scan may not have offered every idle polecat, so say how to use
		// one if this fails.
		defer func() {
			if err != nil {
				err = fmt.Errorf("%w\nThe idle-polecat scan ran past its budget and none was reused. "+
					"Sling to an idle polecat by name: gt sling %s %s/<polecat>",
					err, cmp.Or(opts.HookBead, "<bead>"), rigName)
			}
		}()
	}
	if findErr == nil && idlePolecat != nil {
		polecatName := idlePolecat.Name
		fmt.Printf("Reusing idle polecat: %s\n", polecatName)

		// ResumeBranch takes precedence over BaseBranch / integration auto-detection:
		// when the user (or scheduler) wants to resume an existing PR branch, we
		// must not start from main or an integration branch.
		baseBranch := opts.BaseBranch
		if opts.ResumeBranch == "" {
			if baseBranch == "" && opts.HookBead != "" {
				settingsPath := filepath.Join(r.Path, "settings", "config.json")
				polecatIntegrationEnabled := true
				if settings, err := config.LoadRigSettings(settingsPath); err == nil && settings.MergeQueue != nil {
					polecatIntegrationEnabled = settings.MergeQueue.IsPolecatIntegrationEnabled()
				}
				if polecatIntegrationEnabled {
					repoGit, repoErr := getRigGit(r.Path)
					if repoErr == nil {
						bd := beads.New(r.Path)
						detected, detectErr := beads.DetectIntegrationBranch(bd, repoGit, opts.HookBead)
						if detectErr == nil && detected != "" {
							baseBranch = "origin/" + detected
							fmt.Printf("  Auto-detected integration branch: %s\n", detected)
						}
					}
				}
			}
			if baseBranch != "" && !strings.HasPrefix(baseBranch, "origin/") {
				baseBranch = "origin/" + baseBranch
			}
		}

		// Reuse the idle polecat with branch-only operations (no worktree add/remove).
		// Phase 3 of persistent-polecat-pool: eliminates ~5s worktree creation overhead.
		// If reuse is unsafe or fails, allocate a new polecat instead of repairing
		// this worktree destructively.
		addOpts := polecat.AddOptions{
			HookBead:     opts.HookBead,
			BaseBranch:   baseBranch,
			ResumeBranch: opts.ResumeBranch,
		}
		reuseOK := false
		if _, err := polecatMgr.ReuseIdlePolecat(polecatName, addOpts); err != nil {
			// A named polecat is not swapped for another one.
			if opts.Polecat != "" {
				return nil, fmt.Errorf("cannot put %s on a work branch for %s: %w", polecatName, opts.HookBead, err)
			}
			if errors.Is(err, polecat.ErrPolecatNeedsRecovery) {
				fmt.Printf("  Idle polecat %s needs recovery before reuse: %v; allocating new...\n", polecatName, err)
			} else {
				fmt.Printf("  Branch-only reuse failed for idle polecat %s: %v; allocating new...\n", polecatName, err)
			}
		} else {
			reuseOK = true
		}

		if reuseOK {
			// The caller gets no info on failure, so a named polecat is
			// returned to the idle pool here.
			if opts.Polecat != "" {
				defer func() {
					if err == nil {
						return
					}
					if relErr := polecatMgr.ReleaseUnstartedReuse(polecatName); relErr != nil {
						style.PrintWarning("could not return %s to idle: %v", polecatName, relErr)
					}
				}()
			}
			polecatObj, err := polecatMgr.Get(polecatName)
			if err != nil {
				return nil, fmt.Errorf("getting idle polecat after reuse: %w", err)
			}
			if err := verifyWorktreeExists(polecatObj.ClonePath); err != nil {
				return nil, fmt.Errorf("worktree verification failed for reused %s: %w", polecatName, err)
			}

			polecatSessMgr := polecat.NewSessionManager(t, r)
			sessionName := polecatSessMgr.SessionName(polecatName)

			fmt.Printf("%s Polecat %s reused (idle → working, session start deferred)\n", style.Bold.Render("✓"), polecatName)
			_ = events.LogFeed(events.TypeSpawn, "gt", events.SpawnPayload(rigName, polecatName))

			effectiveBranch := strings.TrimPrefix(baseBranch, "origin/")
			if effectiveBranch == "" {
				effectiveBranch = r.DefaultBranch()
			}
			if opts.ResumeBranch != "" {
				effectiveBranch = opts.ResumeBranch
			}

			return &SpawnedPolecatInfo{
				RigName:     rigName,
				PolecatName: polecatName,
				ClonePath:   polecatObj.ClonePath,
				SessionName: sessionName,
				Pane:        "",
				BaseBranch:  effectiveBranch,
				Branch:      polecatObj.Branch,
				Existing:    opts.Polecat != "",
				account:     opts.Account,
				agent:       opts.Agent,
			}, nil
		}
	}

	// Per-rig directory cap: prevent unbounded worktree accumulation, but only
	// after trying safe reuse. A reusable preserved polecat should not be blocked
	// just because the rig is already at the directory cap.
	if err := checkDirCap(); err != nil {
		return nil, err
	}

	// Determine base branch for polecat worktree.
	// ResumeBranch (gh#3602) takes precedence: when resuming an existing branch
	// we must not start from main or auto-detect an integration branch.
	baseBranch := opts.BaseBranch
	if opts.ResumeBranch == "" {
		if baseBranch == "" && opts.HookBead != "" {
			// Auto-detect: check if the hooked bead's parent epic has an integration branch
			settingsPath := filepath.Join(r.Path, "settings", "config.json")
			polecatIntegrationEnabled := true
			if settings, err := config.LoadRigSettings(settingsPath); err == nil && settings.MergeQueue != nil {
				polecatIntegrationEnabled = settings.MergeQueue.IsPolecatIntegrationEnabled()
			}
			if polecatIntegrationEnabled {
				repoGit, repoErr := getRigGit(r.Path)
				if repoErr == nil {
					bd := beads.New(r.Path)
					detected, detectErr := beads.DetectIntegrationBranch(bd, repoGit, opts.HookBead)
					if detectErr == nil && detected != "" {
						baseBranch = "origin/" + detected
						fmt.Printf("  Auto-detected integration branch: %s\n", detected)
					}
				}
			}
		}
		if baseBranch != "" && !strings.HasPrefix(baseBranch, "origin/") {
			baseBranch = "origin/" + baseBranch
		}
	}

	// Build add options with hook_bead set atomically at spawn time
	addOpts := polecat.AddOptions{
		HookBead:     opts.HookBead,
		BaseBranch:   baseBranch,
		ResumeBranch: opts.ResumeBranch,
	}

	// No idle polecat available — allocate and create atomically (GH#2215).
	// AllocateAndAdd holds the pool lock through directory creation, preventing
	// concurrent processes from allocating the same name.
	polecatName, _, err := polecatMgr.AllocateAndAdd(addOpts)
	if err != nil {
		return nil, fmt.Errorf("allocating and creating polecat: %w", err)
	}
	fmt.Printf("Created polecat: %s\n", polecatName)

	// Get polecat object for path info
	polecatObj, err := polecatMgr.Get(polecatName)
	if err != nil {
		return nil, fmt.Errorf("getting polecat after creation: %w", err)
	}

	// Verify worktree was actually created (fixes #1070)
	// The identity bead may exist but worktree creation can fail silently
	if err := verifyWorktreeExists(polecatObj.ClonePath); err != nil {
		// Clean up the partial state before returning error
		_ = polecatMgr.Remove(polecatName, true) // force=true to clean up partial state
		return nil, fmt.Errorf("worktree verification failed for %s: %w\nHint: try 'gt polecat nuke %s/%s --force' to clean up",
			polecatName, err, rigName, polecatName)
	}

	// Get session manager for session name (session start is deferred)
	polecatSessMgr := polecat.NewSessionManager(t, r)
	sessionName := polecatSessMgr.SessionName(polecatName)

	fmt.Printf("%s Polecat %s spawned (session start deferred)\n", style.Bold.Render("✓"), polecatName)

	// Log spawn event to activity feed
	_ = events.LogFeed(events.TypeSpawn, "gt", events.SpawnPayload(rigName, polecatName))

	// Compute effective base branch (strip origin/ prefix since formula prepends it)
	effectiveBranch := strings.TrimPrefix(baseBranch, "origin/")
	if effectiveBranch == "" {
		effectiveBranch = r.DefaultBranch()
	}
	if opts.ResumeBranch != "" {
		effectiveBranch = opts.ResumeBranch
	}

	return &SpawnedPolecatInfo{
		RigName:     rigName,
		PolecatName: polecatName,
		ClonePath:   polecatObj.ClonePath,
		SessionName: sessionName,
		Pane:        "", // Empty until StartSession is called
		BaseBranch:  effectiveBranch,
		Branch:      polecatObj.Branch,
		account:     opts.Account,
		agent:       opts.Agent,
	}, nil
}

// findIdlePolecatWithinBudget looks for a reusable idle polecat, reporting
// progress. Past idleScanBudget it gives up in favor of a fresh polecat, unless
// freshSlot says there is no room for one: then reuse is the only way to
// succeed, and it waits until idleScanLimit. overran reports that the budget
// passed. A scan given up on may still be waiting on a subprocess; it only
// reads, and its result is discarded.
func findIdlePolecatWithinBudget(mgr slingPolecatManager, freshSlot func() error) (idle *polecat.Polecat, overran bool, err error) {
	// Canceled on return, not at the budget: the scan may still be waited for.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type result struct {
		idle *polecat.Polecat
		err  error
	}
	done := make(chan result, 1)
	var checked, total atomic.Int64
	go func() {
		p, err := mgr.FindIdlePolecatContext(ctx, func(c, n int) {
			checked.Store(int64(c))
			total.Store(int64(n))
		})
		done <- result{p, err}
	}()

	start := time.Now()
	fmt.Fprintf(slingProgressOut, "Looking for an idle polecat to reuse (up to %s)...\n", idleScanBudget)
	ticker := time.NewTicker(idleScanProgressEvery)
	defer ticker.Stop()
	budget := time.After(idleScanBudget)
	var limit <-chan time.Time // set once the scan is waited for past the budget
	for {
		select {
		case r := <-done:
			return r.idle, overran, r.err
		case <-ticker.C:
			state := "loading polecats"
			if n := total.Load(); n > 0 {
				state = fmt.Sprintf("checked %d of %d polecats", checked.Load(), n)
			}
			fmt.Fprintf(slingProgressOut, "  still scanning after %s: %s\n", time.Since(start).Round(time.Second), state)
		case <-budget:
			overran = true
			if freshSlot() == nil {
				fmt.Fprintf(slingProgressOut, "Idle-polecat scan passed its %s budget; allocating a fresh polecat instead.\n", idleScanBudget)
				return nil, true, nil
			}
			fmt.Fprintf(slingProgressOut, "Idle-polecat scan passed its %s budget, but there is no slot for a fresh polecat; "+
				"waiting for the scan (up to %s in all).\n", idleScanBudget, idleScanLimit)
			limit = time.After(idleScanLimit - idleScanBudget)
		case <-limit:
			fmt.Fprintf(slingProgressOut, "Idle-polecat scan passed its %s limit; giving up on reuse.\n", idleScanLimit)
			return nil, true, nil
		}
	}
}

// startPolecatSessionFn is a seam for tests (gt-azm0): sling.go, sling_dispatch.go,
// and sling_formula.go all call through this instead of newPolecatInfo.StartSession()
// directly, so tests can force a session-start failure and verify the caller rolls
// back rather than reporting spawn success while no session ever runs.
var startPolecatSessionFn = func(s *SpawnedPolecatInfo) (string, error) {
	return s.StartSession()
}

// StartSession starts the tmux session for a spawned polecat.
// This is called after the molecule/bead is attached, so the polecat
// sees its work when gt prime runs on session start.
// Returns the pane ID after session start.
func (s *SpawnedPolecatInfo) StartSession() (string, error) {
	if s.SessionStarted() {
		return s.Pane, nil
	}

	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		return "", fmt.Errorf("not in a Gas Town workspace: %w", err)
	}

	// Load rig config
	rigsConfigPath := filepath.Join(townRoot, "mayor", "rigs.json")
	rigsConfig, err := config.LoadRigsConfig(rigsConfigPath)
	if err != nil {
		rigsConfig = &config.RigsConfig{Rigs: make(map[string]config.RigEntry)}
	}

	g := git.NewGit(townRoot)
	rigMgr := rig.NewManager(townRoot, rigsConfig, g)
	r, err := rigMgr.GetRig(s.RigName)
	if err != nil {
		return "", fmt.Errorf("rig '%s' not found", s.RigName)
	}

	// Resolve account
	accountsPath := constants.MayorAccountsPath(townRoot)
	claudeConfigDir, err := s.runtimeConfigDir(accountsPath)
	if err != nil {
		return "", fmt.Errorf("resolving account: %w", err)
	}

	// Start session
	t := tmux.NewTmux()
	polecatSessMgr := polecat.NewSessionManager(t, r)

	fmt.Printf("Starting session for %s/%s...\n", s.RigName, s.PolecatName)
	startOpts := polecat.SessionStartOptions{
		RuntimeConfigDir: claudeConfigDir,
		Agent:            s.agent,
		ReviewFix:        s.reviewFix,
	}
	if err := polecatSessMgr.Start(s.PolecatName, startOpts); err != nil {
		return "", fmt.Errorf("starting session: %w", err)
	}

	// Wait for runtime to be fully ready before returning.
	// When an agent override is specified (e.g., --agent codex), resolve the runtime
	// config from the override so WaitForRuntimeReady uses the correct readiness
	// strategy (delay-based for Codex vs prompt-polling for Claude). Without this,
	// ResolveRoleAgentConfig returns the default agent (Claude) and polls for "❯ "
	// in a Codex session, always timing out after 30 seconds (gt-1j3m).
	spawnTownRoot := filepath.Dir(r.Path)
	var runtimeConfig *config.RuntimeConfig
	if s.agent != "" {
		rc, _, err := config.ResolveAgentConfigWithOverride(spawnTownRoot, r.Path, s.agent)
		if err != nil {
			style.PrintWarning("resolving agent config for %s: %v (using default)", s.agent, err)
			runtimeConfig = config.ResolveRoleAgentConfig("polecat", spawnTownRoot, r.Path)
		} else {
			runtimeConfig = rc
		}
	} else {
		runtimeConfig = config.ResolveRoleAgentConfig("polecat", spawnTownRoot, r.Path)
	}
	if err := t.WaitForRuntimeReady(s.SessionName, runtimeConfig, 30*time.Second); err != nil {
		style.PrintWarning("runtime may not be fully ready: %v", err)
	}

	// Update agent state with retry logic (gt-94llt7: fail-safe Dolt writes).
	// Note: warn-only, not fail-hard. The tmux session is already started above,
	// so returning an error here would leave an orphaned session with no cleanup path.
	// The polecat can still function without the agent state update — it only affects
	// monitoring visibility, not correctness. Compare with createAgentBeadWithRetry
	// which fails hard because a polecat without an agent bead is untrackable.
	polecatGit := git.NewGit(r.Path)
	polecatMgr := polecat.NewManager(r, polecatGit, t)
	if err := polecatMgr.SetAgentStateWithRetry(s.PolecatName, "working"); err != nil {
		style.PrintWarning("could not update agent state after retries: %v", err)
	}

	// Update issue status from hooked to in_progress.
	// Also warn-only for the same reason: session is already running.
	if err := polecatMgr.SetState(s.PolecatName, polecat.StateWorking); err != nil {
		style.PrintWarning("could not update issue status to in_progress: %v", err)
	}

	// Get pane, tolerating transient failures. A freshly-started session can be
	// momentarily unqueryable under tmux/CPU contention, and getSessionPane runs a
	// single `tmux list-panes` with no retry. Without this, one flaky query on a busy
	// host would kill a healthy session and make the caller roll the whole spawn back
	// (worktree removed, bead unhooked) — the fresh-polecat "spawn didn't persist"
	// failure product work escalated on (hq-wisp-6dawbp).
	pane, err := getSessionPaneWithRetry(t, s.SessionName)
	if err != nil {
		// The pane query failed after retries. Only tear the session down (returning
		// an error makes the caller roll the spawn back) if tmux confirms the session
		// is actually gone. If it is still alive, the query flaked under load — keep
		// the running session; the agent discovers its hooked work via gt prime on its
		// next turn (all three
		// StartSession callers — sling.go, sling_dispatch.go, sling_formula.go —
		// handle an empty pane as "no nudge").
		if alive, checkErr := t.HasSession(s.SessionName); checkErr == nil && alive {
			style.PrintWarning("session %s started but pane query failed after retries: %v — leaving it running (agent will find work via gt prime)", s.SessionName, err)
			return "", nil
		}
		// Session likely died — clean up the tmux session so it doesn't block re-sling.
		_ = t.KillSession(s.SessionName)
		return "", fmt.Errorf("getting pane for %s (session likely died during startup): %w", s.SessionName, err)
	}

	s.Pane = pane
	return pane, nil
}

// getSessionPaneWithRetry calls getSessionPane, retrying a few times with a short
// backoff. A just-started tmux session can be momentarily unqueryable under tmux/CPU
// contention, so a single failure is not proof the session died. It stops early once
// tmux confirms the session is genuinely gone, so a real death still fails fast.
func getSessionPaneWithRetry(t *tmux.Tmux, sessionName string) (string, error) {
	return retrySessionPane(sessionName, 5, getSessionPane, t.HasSession, func(attempt int) {
		time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
	})
}

// retrySessionPane is the injectable core of getSessionPaneWithRetry (getPane,
// hasSession, and backoff are seams for testing). It retries getPane up to attempts
// times, but bails out early the moment hasSession reports the session is gone.
func retrySessionPane(sessionName string, attempts int, getPane func(string) (string, error), hasSession func(string) (bool, error), backoff func(int)) (string, error) {
	var pane string
	// Seed err so attempts <= 0 returns a real error rather than a spurious
	// ("", nil) success (which StartSession would treat as "session alive, empty pane").
	err := fmt.Errorf("retrySessionPane: no attempts made (attempts=%d)", attempts)
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			backoff(attempt)
		}
		if pane, err = getPane(sessionName); err == nil {
			return pane, nil
		}
		if alive, checkErr := hasSession(sessionName); checkErr == nil && !alive {
			break // confirmed gone — retrying won't help
		}
	}
	return "", err
}

// IsRigName checks if a target string is a rig name (not a role or path).
// Returns the rig name and true if it's a valid rig.
func IsRigName(target string) (string, bool) {
	// If it contains a slash, it's a path format (rig/role or rig/crew/name)
	if strings.Contains(target, "/") {
		return "", false
	}

	// Check known non-rig role names
	switch strings.ToLower(target) {
	case constants.RoleMayor, "may", constants.RoleAssistant, constants.RoleDeacon, "dea", constants.RoleCrew, constants.RoleWitness, "wit", constants.RoleRefinery, "ref":
		return "", false
	}

	// Try to load as a rig
	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		return "", false
	}

	rigsConfigPath := filepath.Join(townRoot, "mayor", "rigs.json")
	rigsConfig, err := config.LoadRigsConfig(rigsConfigPath)
	if err != nil {
		return "", false
	}

	g := git.NewGit(townRoot)
	rigMgr := rig.NewManager(townRoot, rigsConfig, g)
	_, err = rigMgr.GetRig(target)
	if err != nil {
		return "", false
	}

	return target, true
}

// verifyWorktreeExists checks that a git worktree was actually created at the given path
// and that it is a functional git repository. Returns an error if the worktree is missing,
// has a broken .git reference, or fails basic git validation. (GH#2056)
func verifyWorktreeExists(clonePath string) error {
	// Check if directory exists
	info, err := os.Stat(clonePath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("worktree directory does not exist: %s", clonePath)
		}
		return fmt.Errorf("checking worktree directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("worktree path is not a directory: %s", clonePath)
	}

	// Check for .git file (worktrees have a .git file, not a .git directory)
	gitPath := filepath.Join(clonePath, ".git")
	if _, err := os.Stat(gitPath); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("worktree missing .git file (not a valid git worktree): %s", clonePath)
		}
		return fmt.Errorf("checking .git: %w", err)
	}

	// For worktree .git files, verify the gitdir reference points to a valid path.
	// A broken reference (e.g., from os.Rename instead of git worktree move) causes
	// "fatal: not a git repository" for every git operation.
	gitContent, err := os.ReadFile(gitPath)
	if err == nil {
		content := strings.TrimSpace(string(gitContent))
		if strings.HasPrefix(content, "gitdir: ") {
			gitdirPath := strings.TrimPrefix(content, "gitdir: ")
			if !filepath.IsAbs(gitdirPath) {
				gitdirPath = filepath.Join(clonePath, gitdirPath)
			}
			if _, err := os.Stat(gitdirPath); err != nil {
				return fmt.Errorf("worktree .git references nonexistent gitdir %s: %w", gitdirPath, err)
			}
		}
	}

	// Final validation: run git rev-parse to confirm the worktree is functional
	cmd := exec.Command("git", "-C", clonePath, "rev-parse", "--git-dir")
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("worktree at %s is not a valid git repository: %s", clonePath, strings.TrimSpace(string(output)))
	}

	return nil
}
