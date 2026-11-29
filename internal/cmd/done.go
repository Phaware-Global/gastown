package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/checkpoint"
	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/events"
	"github.com/steveyegge/gastown/internal/git"
	"github.com/steveyegge/gastown/internal/mail"
	"github.com/steveyegge/gastown/internal/polecat"
	"github.com/steveyegge/gastown/internal/rig"
	"github.com/steveyegge/gastown/internal/session"
	"github.com/steveyegge/gastown/internal/style"
	"github.com/steveyegge/gastown/internal/telemetry"
	"github.com/steveyegge/gastown/internal/templates"
	"github.com/steveyegge/gastown/internal/tmux"
	"github.com/steveyegge/gastown/internal/workspace"
)

var doneCmd = &cobra.Command{
	Use:         "done",
	GroupID:     GroupWork,
	Annotations: map[string]string{AnnotationPolecatSafe: "true"},
	Short:       "Signal work ready for merge queue",
	Long: `Signal that your work is complete and ready for the merge queue.

This is a convenience command for polecats that:
1. Submits the current branch to the merge queue
2. Auto-detects issue ID from branch name
3. Notifies the Witness with the exit outcome
4. Syncs worktree to main and transitions polecat to IDLE
   (sandbox preserved, session stays alive for reuse)

Exit statuses:
  COMPLETED      - Work done, MR submitted (default)
  ESCALATED      - Hit blocker, needs human intervention
  DEFERRED       - Work paused, issue still open

Examples:
  gt done                              # Submit branch, notify COMPLETED, transition to IDLE
  gt done --pre-verified               # Submit with pre-verification fast-path
  gt done --target feat/my-branch      # Explicit MR target branch
  gt done --pre-verified --target feat/contract-review  # Pre-verified with explicit target
  gt done --issue gt-abc               # Explicit issue ID
  gt done --skip-verify                # Audit-only escape hatch for non-code closes
  gt done --status ESCALATED           # Signal blocker, skip MR
  gt done --status DEFERRED            # Pause work, skip MR`,
	RunE:         runDone,
	SilenceUsage: true, // Don't print usage on operational errors (confuses agents)
}

var (
	doneIssue         string
	donePriority      int
	doneStatus        string
	doneCleanupStatus string
	doneResume        bool
	donePreVerified   bool
	doneTarget        string
	doneSkipVerify    bool
)

// Valid exit types for gt done
const (
	ExitCompleted = "COMPLETED"
	ExitEscalated = "ESCALATED"
	ExitDeferred  = "DEFERRED"
)

func doneContaminationBaseRef(defaultBranch, explicitTarget string) string {
	targetBranch := defaultBranch
	if explicitTarget != "" {
		targetBranch = strings.TrimPrefix(explicitTarget, "origin/")
	}

	return "origin/" + targetBranch
}

func shouldSyncIdlePolecatWorktree(exitType, mergeStrategy string, pushFailed, mrFailed, syncSafe bool) bool {
	if exitType != ExitCompleted || pushFailed || mrFailed || !syncSafe {
		return false
	}
	return mergeStrategy != "local"
}

func cleanupStatusAfterSuccessfulPush(status string) string {
	if status == "unpushed" || status == "has_unpushed" {
		return "clean"
	}
	return status
}

func init() {
	doneCmd.Flags().StringVar(&doneIssue, "issue", "", "Source issue ID (default: parse from branch name)")
	doneCmd.Flags().IntVarP(&donePriority, "priority", "p", -1, "Override priority (0-4, default: inherit from issue)")
	doneCmd.Flags().StringVar(&doneStatus, "status", ExitCompleted, "Exit status: COMPLETED, ESCALATED, or DEFERRED")
	doneCmd.Flags().StringVar(&doneCleanupStatus, "cleanup-status", "", "Git cleanup status: clean, uncommitted, unpushed, stash, unknown (ZFC: agent-observed)")
	doneCmd.Flags().BoolVar(&doneResume, "resume", false, "Resume from last checkpoint (auto-detected, for Witness recovery)")
	doneCmd.Flags().BoolVar(&donePreVerified, "pre-verified", false, "Mark MR as pre-verified (polecat ran gates after rebasing onto target)")
	doneCmd.Flags().StringVar(&doneTarget, "target", "", "Explicit MR target branch (overrides formula_vars and auto-detection)")
	doneCmd.Flags().BoolVar(&doneSkipVerify, "skip-verify", false, "Skip verified-push checks for audit/test-only completion (recorded on bead)")

	rootCmd.AddCommand(doneCmd)
}

// suspectedWorktreeReset reports whether a real code polecat's zero-commit
// "completion" is actually a worktree reset onto the base branch rather than a
// genuine no-op. The signal is a DETACHED HEAD: the idle-reap/reuse thrash resets
// polecats with `git checkout origin/<default>`, which detaches HEAD (reflog:
// "checkout: moving from polecat/<name>/... to origin/develop"). Closing in that
// state false-completes real, in-flight work — the v1.0.4 release bead was closed
// "no code changes" this way, and the pushed-commit verification downstream passes
// tautologically because HEAD sits on the base branch.
//
// A detached HEAD (branch=="HEAD", git's abbrev-ref for detached; or "" when the
// branch can't be resolved — a degraded/half-reset worktree, which we treat as
// suspect and fail CLOSED) is the discriminator because it is robust where a
// SHA comparison was not:
//   - it needs no origin/<default> lookup, so it can't be defeated by the base
//     ref advancing after the reset, nor fail-open when that ref won't resolve;
//   - both legitimate zero-commit completions sit ON a branch — a direct
//     push-to-default is on the default branch, and an MR-already-merged
//     completion (GH#wd7) is on the polecat's own feature branch — so neither is
//     flagged.
//
// Scoped to real code polecats: report-only (explicit --cleanup-status=clean) and
// no_merge tasks legitimately complete with no commit and are exempt.
//
// explicitCleanupStatus must be the value EXPLICITLY passed via --cleanup-status,
// NOT the auto-detected doneCleanupStatus: the latter resolves to "clean" for any
// clean+pushed tree, which a reset worktree always is, so passing it would exempt
// the exact case this guard catches.
func suspectedWorktreeReset(isPolecat bool, explicitCleanupStatus string, isNoMergeTask bool, branch string) bool {
	if !isPolecat || explicitCleanupStatus == "clean" || isNoMergeTask {
		return false
	}
	return branch == "HEAD" || branch == ""
}

// requiresCommitsBeforeClose reports whether a zero-commit "no code changes"
// close must be refused (subject to the branchPushedWithWork fallback at the
// call site) rather than accepted at face value. Mirrors
// suspectedWorktreeReset's signature and escape hatches on purpose — same
// guard family, same exemptions.
//
// explicitCleanupStatus must be the value EXPLICITLY passed via
// --cleanup-status (see explicitCleanupFlag), NOT the auto-detected
// doneCleanupStatus: a fresh, zero-commit polecat branch is always
// clean+pushed relative to its upstream, so the auto-detector resolves it
// to "clean" too and would exempt every zero-commit polecat from this
// refusal regardless of isPolecat (PR #234, discussion_r4050325617).
func requiresCommitsBeforeClose(isPolecat bool, explicitCleanupStatus string, isNoMergeTask bool) bool {
	return isPolecat && explicitCleanupStatus != "clean" && !isNoMergeTask
}

// explicitCleanupFlag returns doneCleanupStatus only when --cleanup-status was
// EXPLICITLY passed on this invocation, never the auto-detected value: the
// latter resolves to "clean" for any clean+pushed tree, which a reset
// worktree always is, so passing it through would exempt the exact case the
// worktree-reset guard exists to catch.
func explicitCleanupFlag(cmd *cobra.Command, doneCleanupStatus string) string {
	if cmd.Flags().Changed("cleanup-status") {
		return doneCleanupStatus
	}
	return ""
}

// isPolecatSession reports whether the current process is running as a
// polecat, using the canonical role resolver (GetRoleWithContext — already
// used later in this file, see the isPolecat computation ahead of the
// persistent-polecat IDLE transition) instead of a bare
// `os.Getenv("GT_POLECAT") != ""` check. That bare check is documented
// elsewhere in this repo as unreliable (prime_branch_guard.go, sling.go,
// hook.go, handoff.go all special-case it: coordinators can carry a stale
// GT_POLECAT from having spawned polecats, and GT_POLECAT is "not guaranteed
// to be set in every session"). hq-8ynas: heartworks_graphql_api/corpus
// reached the zero-commit "no code changes" close path on a live, mid-task
// polecat session — the guards below that should have required
// commits/refused on a reset worktree silently did not fire, consistent with
// GT_POLECAT reading empty for a real polecat session while role detection
// would have caught it.
//
// GetRoleWithContext has exactly one return path (`return info, nil`), so it
// never actually returns an error today. If that ever changes, fail CLOSED
// on the error (treat the session as a polecat) rather than silently
// skipping the must-have-commits and worktree-reset guards below.
//
// RoleUnknown (an unresolvable cwd/env combination) is treated the same way,
// not as "not a polecat" (PR #234 finding B, round 1's fix only covered the
// unreachable error path and left this one exempting the guards it was
// meant to arm). A session with GT_POLECAT set but GT_ROLE unset and a cwd
// that doesn't resolve to a known role is exactly the ambiguous case these
// guards exist for.
//
// The same GT_POLECAT fallback also applies whenever GT_ROLE is unset
// (roleInfo.Source == "cwd"), not only on RoleUnknown (PR #234 round 3,
// discussion_r4050325633): runDone reconstructs cwd to the polecat's actual
// worktree when GT_POLECAT/GT_RIG are set (see the cwd fixup ahead of the
// isPolecat computation below), but if that stat-based reconstruction fails
// — e.g. the polecat clone path doesn't exist where expected — cwd stays
// wherever the caller (or Claude Code resetting the shell cwd) left it,
// which can resolve to a KNOWN non-polecat role such as RoleMayor rather
// than RoleUnknown. A coordinator session always carries GT_ROLE
// (config/env.go), so GT_ROLE being unset while GT_POLECAT is set is itself
// strong evidence this is a polecat whose cwd detection just failed, not a
// genuine mayor/witness/refinery session.
func isPolecatSession(cwd, townRoot string) bool {
	roleInfo, err := GetRoleWithContext(cwd, townRoot)
	if err != nil {
		return true
	}
	if roleInfo.Role == RolePolecat {
		return true
	}
	if roleInfo.Role == RoleUnknown || roleInfo.Source == "cwd" {
		return os.Getenv("GT_POLECAT") != ""
	}
	return false
}

// completionCommitShaLine formats the target_branch/commit_sha suffix for a
// zero-commit "no code changes" close reason — or, when commitSHA is nothing
// but the base branch's own current tip, omits the misleading commit_sha
// line entirely (hq-8ynas required behavior #3: "NEVER cite a commit_sha
// the worker did not produce"). Inside the zero-commit branch, HEAD is by
// definition not ahead of the base — commitSHA there is only meaningful
// evidence when the base has since moved past it (the worker's commit really
// did land upstream); when commitSHA == baseSHA it is simply the ambient
// state the fresh branch started at, and presenting it as "commit_sha:
// <value>" makes an unverified guess look corroborated.
//
// verified must be true only when the caller already confirmed commitSHA is
// reachable on origin/targetBranch (g.VerifyPushedCommit succeeded). The
// "not evidence of a fix" judgment below is scoped to that path on purpose
// (PR #234 finding D, "wrong in both directions"):
//
//  1. On the --skip-verify path, nothing has actually been checked —
//     skip_verify:true is already recorded on the close reason immediately
//     before this call as the explicit, honest signal that this is an
//     operator override, not a verified claim. Asserting "not evidence"
//     there would be just as much of an unverified guess as asserting
//     evidence, so unverified callers get the bare commit_sha with no
//     judgment attached either way.
//  2. Even on the verified path, commitSHA == baseSHA is not unambiguous:
//     a worker's commit that was fast-forward-merged into the base (no
//     divergent history left once that happens) looks IDENTICAL to a
//     freshly-branched, untouched HEAD sitting at the same tip — this
//     function cannot tell those apart from local branch state alone. It
//     intentionally resolves that ambiguity toward "not evidence" because
//     that is the far more common case in practice (hq-8ynas's repeated
//     false completions were all the untouched-branch case, never the
//     fast-forward one) and because understating evidence here just leaves
//     the bead open for a human to look at, while overstating it is exactly
//     the false-completion failure mode this whole gate exists to prevent.
func completionCommitShaLine(commitSHA, baseSHA, targetBranch string, verified bool) string {
	if commitSHA == "" {
		return ""
	}
	if verified && commitSHA == baseSHA {
		return fmt.Sprintf("\ntarget_branch: %s\nnote: HEAD matches origin/%s tip — not evidence of a fix", targetBranch, targetBranch)
	}
	return fmt.Sprintf("\ntarget_branch: %s\ncommit_sha: %s", targetBranch, commitSHA)
}

func runDone(cmd *cobra.Command, args []string) (retErr error) {
	defer func() { telemetry.RecordDone(context.Background(), strings.ToUpper(doneStatus), retErr) }()
	// Guard: Only polecats should call gt done
	// Crew, deacons, witnesses etc. don't use gt done - they persist across tasks.
	// Polecat sessions end with gt done — the session is cleaned up, but the
	// polecat's persistent identity (agent bead, CV chain) survives across assignments.
	actor := os.Getenv("BD_ACTOR")
	if actor != "" && !isPolecatActor(actor) {
		return fmt.Errorf("gt done is for polecats only (you are %s)\nPolecat sessions end with gt done — the session is cleaned up, but identity persists.\nOther roles persist across tasks and don't use gt done.", actor)
	}

	// Validate exit status
	exitType := strings.ToUpper(doneStatus)
	if exitType != ExitCompleted && exitType != ExitEscalated && exitType != ExitDeferred {
		return fmt.Errorf("invalid exit status '%s': must be COMPLETED, ESCALATED, or DEFERRED", doneStatus)
	}

	// Persistent polecat model (gt-hdf8): sessions stay alive after gt done.
	// No deferred session kill — the polecat transitions to IDLE with sandbox
	// preserved. The Witness handles any cleanup if the polecat gets stuck.

	// Find workspace with fallback for deleted worktrees (hq-3xaxy)
	// If the polecat's worktree was deleted by Witness before gt done finishes,
	// getcwd will fail. We fall back to GT_TOWN_ROOT env var in that case.
	townRoot, cwd, err := workspace.FindFromCwdWithFallback()
	if err != nil {
		return fmt.Errorf("not in a Gas Town workspace: %w", err)
	}

	// Track if cwd is available - affects which operations we can do
	cwdAvailable := cwd != ""
	if !cwdAvailable {
		style.PrintWarning("working directory deleted (worktree nuked?), using fallback paths")
		// Try to get cwd from GT_POLECAT_PATH env var (set by session manager)
		if polecatPath := os.Getenv("GT_POLECAT_PATH"); polecatPath != "" {
			cwd = polecatPath // May still be gone, but we have a path to use
		}
	}

	// Find current rig - use cwd (which has fallback for deleted worktrees)
	// instead of findCurrentRig which calls os.Getwd() and fails on deleted cwd
	var rigName string
	if cwd != "" {
		relPath, err := filepath.Rel(townRoot, cwd)
		if err == nil {
			parts := strings.Split(relPath, string(filepath.Separator))
			if len(parts) > 0 && parts[0] != "" && parts[0] != "." {
				rigName = parts[0]
			}
		}
	}
	// Prefer GT_RIG over cwd-derived rig name when available.
	// When Claude Code resets shell cwd (e.g., to mayor/rig), the cwd-derived
	// rig name is wrong (e.g., "mayor" instead of "vets"). GT_RIG is set
	// reliably for polecats via session env injection.
	if envRig := os.Getenv("GT_RIG"); envRig != "" {
		rigName = envRig
	}
	if rigName == "" {
		return fmt.Errorf("cannot determine current rig (working directory may be deleted)")
	}
	// Get configured default branch for this rig. Resolved here (before the
	// gt-pvx auto-save below) rather than at first use, because it is also
	// the unverified-commit guard's ONLY protected branch (gt-35un/gt-xitk
	// MAYOR DESIGN RULING): sourced from rig config, never from a bead,
	// --issue, or the branch name, all of which are agent-writable and
	// would let a push exempt its own unverified commit by naming a
	// fabricated base.
	defaultBranch := "main" // fallback
	if rigCfg, err := rig.LoadRigConfig(filepath.Join(townRoot, rigName)); err == nil && rigCfg.DefaultBranch != "" {
		defaultBranch = rigCfg.DefaultBranch
	}
	unverifiedGuardProtectedBranches := []string{defaultBranch}

	// When gt is invoked via shell alias (cd ~/gt && gt), or when Claude Code
	// resets the shell CWD to mayor/rig, cwd is NOT the polecat's worktree.
	// Detect and reconstruct actual path.
	//
	// This triggers when cwd is:
	// - The town root itself (cd ~/gt && gt)
	// - The mayor rig path (Claude Code Bash tool CWD reset)
	// - Any non-polecat path within the rig
	cwdIsPolecatWorktree := strings.Contains(cwd, "/polecats/")
	if cwdAvailable && !cwdIsPolecatWorktree {
		if polecatName := os.Getenv("GT_POLECAT"); polecatName != "" && rigName != "" {
			polecatClone := filepath.Join(townRoot, rigName, "polecats", polecatName, rigName)
			if _, err := os.Stat(polecatClone); err == nil {
				cwd = polecatClone
			} else {
				polecatClone = filepath.Join(townRoot, rigName, "polecats", polecatName)
				if _, err := os.Stat(filepath.Join(polecatClone, ".git")); err == nil {
					cwd = polecatClone
				}
			}
		} else if crewName := os.Getenv("GT_CREW"); crewName != "" && rigName != "" {
			crewClone := filepath.Join(townRoot, rigName, "crew", crewName)
			if _, err := os.Stat(crewClone); err == nil {
				cwd = crewClone
			}
		}
	}

	// Normalize polecat CWD: polecats may run gt done from a subdirectory (e.g.,
	// beads-ide/ inside the repo). beads.ResolveBeadsDir only looks at cwd/.beads,
	// not parent dirs, so we must normalize to the git repo root before use.
	// Walk up from cwd until we find .git, stopping if we leave the polecats area.
	if cwdAvailable && cwdIsPolecatWorktree {
		candidate := cwd
		for {
			if _, statErr := os.Stat(filepath.Join(candidate, ".git")); statErr == nil {
				cwd = candidate
				break
			}
			parent := filepath.Dir(candidate)
			if parent == candidate || !strings.Contains(parent, "/polecats/") {
				break // hit filesystem root or left polecats area
			}
			candidate = parent
		}
	}

	// Initialize git - use cwd if available, otherwise use rig's mayor clone
	var g *git.Git
	if cwdAvailable {
		g = git.NewGit(cwd)
	} else {
		// Fallback: use the rig's mayor clone for git operations
		mayorClone := filepath.Join(townRoot, rigName, "mayor", "rig")
		g = git.NewGit(mayorClone)
	}

	// Get current branch - try env var first if cwd is gone
	var branch string
	if !cwdAvailable {
		// Try to get branch from GT_BRANCH env var (set by session manager)
		branch = os.Getenv("GT_BRANCH")
	}
	// CRITICAL FIX: Only call g.CurrentBranch() if we're using the cwd-based git.
	// When cwdAvailable is false, we fall back to the mayor clone for git operations,
	// but the mayor clone is on main/master - NOT the polecat branch. Calling
	// g.CurrentBranch() in that case would incorrectly return main/master.
	if branch == "" {
		if !cwdAvailable {
			// We don't have GT_BRANCH and we're using mayor clone - can't determine branch.
			// Session stays alive (persistent polecat model) — Witness handles recovery.
			return fmt.Errorf("cannot determine branch: GT_BRANCH not set and working directory unavailable")
		}
		var err error
		branch, err = g.CurrentBranch()
		if err != nil {
			// Last resort: try to extract from polecat name (polecat/<name>-<suffix>)
			if polecatName := os.Getenv("GT_POLECAT"); polecatName != "" {
				branch = fmt.Sprintf("polecat/%s", polecatName)
				style.PrintWarning("could not get branch from git, using fallback: %s", branch)
			} else {
				return fmt.Errorf("getting current branch: %w", err)
			}
		}
	}

	// Where the work being completed lives: this worktree's HEAD for a local
	// polecat, the pushed work ref for a remote one (see doneWork).
	isPolecatWork := isPolecatSession(cwd, townRoot)
	work := resolveDoneWork(filepath.Join(townRoot, rigName), branch, isPolecatWork)

	// A remote polecat's host worktree can be detached, and its HEAD then says
	// nothing about the work: take the branch from the work refs and the dispatch.
	// Only a COMPLETED exit needs it, so a failure is reported there.
	var detachedErr error
	if work.remote && (branch == "HEAD" || branch == "") {
		resolved, err := detachedRemoteBranch(g, townRoot, cwd, rigName, os.Getenv("GT_POLECAT"))
		if err != nil {
			detachedErr = err
		} else {
			fmt.Printf("→ Host worktree is detached; completing branch %s\n", resolved)
			branch = resolved
			work = resolveDoneWork(filepath.Join(townRoot, rigName), branch, isPolecatWork)
		}
	}

	// Auto-detect cleanup status if not explicitly provided
	// This prevents premature polecat cleanup by ensuring witness knows git state
	if doneCleanupStatus == "" {
		if !cwdAvailable {
			// Can't detect git state without working directory, default to unknown
			doneCleanupStatus = "unknown"
			style.PrintWarning("cannot detect cleanup status - working directory deleted")
		} else {
			workStatus, err := g.CheckUncommittedWork()
			if err != nil {
				style.PrintWarning("could not auto-detect cleanup status: %v", err)
			} else {
				switch {
				case workStatus.HasUncommittedChanges:
					doneCleanupStatus = "uncommitted"
				case workStatus.StashCount > 0:
					doneCleanupStatus = "stash"
				default:
					// CheckUncommittedWork.UnpushedCommits doesn't work for branches
					// without upstream tracking (common for polecats). Use the more
					// robust BranchPushedToRemote which compares against origin/main.
					pushed, unpushedCount, err := g.BranchPushedToRemote(branch, "origin")
					if err != nil {
						style.PrintWarning("could not check if branch is pushed: %v", err)
						doneCleanupStatus = "unpushed" // err on side of caution
					} else if !pushed || unpushedCount > 0 {
						doneCleanupStatus = "unpushed"
					} else {
						doneCleanupStatus = "clean"
					}
				}
			}
		}
	}

	// SAFETY NET (gt-pvx, stash recovery): If we detected stashes belonging to
	// this branch, auto-pop them so the existing uncommitted-work auto-commit
	// path (below) catches the contents and saves them as a normal commit.
	//
	// Background: agents have been observed running `git stash` to clear the
	// working tree before rebase/checkout, then dying before `git stash pop`.
	// The stash entries become orphaned in .git/refs/stash, surviving for
	// indefinite periods and silently leaking work. By popping them on the way
	// out of `gt done`, the recovery flow turns "lost" stashes into a
	// committed safety-net snapshot.
	//
	// Pop happens oldest-first so the most recent state ends up on top of the
	// working tree (matches what a user would do manually). If any pop has
	// conflicts, we stop and let the agent/user resolve — surfacing the
	// conflict is better than silently dropping the stash.
	if cwdAvailable && doneCleanupStatus == "stash" {
		// Scope by the branch git actually labeled the stash with — the branch
		// checked out when it was created (CurrentBranch), not the logical
		// GT_BRANCH (which can differ from what git wrote). The stash stack is
		// repo-global — shared across every worktree of the repo — so scoping is
		// the only thing stopping this auto-pop from applying, and destroying,
		// another worktree's stash (gt-pvx).
		stashBranch, cbErr := g.CurrentBranch()
		switch {
		case cbErr != nil || stashBranch == "" || stashBranch == "HEAD":
			// Detached HEAD: git labels a stash created here "WIP on (no branch):",
			// indistinguishable from another detached worktree's stash on the
			// shared stack. We can't attribute one to this worktree, so surface it
			// for manual recovery rather than silently leaking it (or risking
			// another worktree's work by guessing).
			style.PrintWarning("auto-pop skipped: detached HEAD — gt done can't safely identify this worktree's stash on the shared stash stack. Recover manually with `git stash list` then `git stash pop <ref>`.")
		default:
			entries, err := g.StashListForBranch(stashBranch)
			if err != nil {
				style.PrintWarning("auto-pop: could not list stashes: %v — orphaned stashes may remain", err)
			} else if len(entries) > 0 {
				fmt.Printf("\n%s %d stash(es) detected on %s — auto-popping (gt-pvx safety net)\n",
					style.Bold.Render("⚠"), len(entries), stashBranch)
				// Pop oldest first: iterate in reverse so newest lands on top.
				popFailed := false
				for i := len(entries) - 1; i >= 0; i-- {
					e := entries[i]
					fmt.Printf("  popping %s — %s\n", e.Ref, e.Message)
					if popErr := g.StashPop(e.Ref); popErr != nil {
						style.PrintWarning("auto-pop %s failed (likely conflict): %v", e.Ref, popErr)
						style.PrintWarning("stopping pop chain — resolve conflict manually then re-run gt done")
						popFailed = true
						break
					}
					// After each pop, stash refs shift; re-fetch the list before next pop.
					entries, err = g.StashListForBranch(stashBranch)
					if err != nil || len(entries) == 0 {
						break
					}
				}
				if !popFailed {
					// Re-evaluate cleanup status: pops likely produced uncommitted
					// changes that the next block will auto-commit. Worst case, status
					// was already uncommitted and the next block runs anyway.
					if workStatus, wsErr := g.CheckUncommittedWork(); wsErr == nil && workStatus.HasUncommittedChanges {
						doneCleanupStatus = "uncommitted"
						fmt.Printf("%s Stash content moved to working tree — will auto-commit below.\n",
							style.Bold.Render("✓"))
					} else {
						// Pops succeeded but produced nothing dirty (e.g. stashes were
						// already merged). Recompute status normally.
						doneCleanupStatus = ""
					}
				}
			}
		}
	}

	// SAFETY NET: Auto-commit uncommitted work before ANY exit path (gt-pvx).
	// Polecats have been observed running gt done without committing their
	// implementation work (1000s of lines lost). This happened because:
	// 1. The agent skips the "commit changes" formula step
	// 2. The COMPLETED check blocks, but the agent retries with --status DEFERRED
	//    which skips all checks
	// 3. The agent's session dies after the error, before it can commit
	//
	// Auto-commit ensures work is NEVER lost regardless of exit type or agent behavior.
	// The commit message is clearly marked as an auto-save so reviewers know.
	if cwdAvailable && doneCleanupStatus == "uncommitted" {
		// G41 protected-branch guard: refuse to auto-commit when HEAD is on
		// main/master/develop. The original failure mode landed in-progress
		// polecat work directly on origin/main (mayor reverted via
		// bab51596) because the safety net commits to whatever branch is
		// checked out. With a polecat that's still on main (worktree-init
		// residue, G42-style block on `git checkout -b`, or any path that
		// leaves main checked out at edit time), the auto-save destination
		// is exactly the branch the rest of the workflow refuses to push
		// to. Skipping the auto-save leaves the work in the worktree where
		// the operator (or the next polecat session) can recover it
		// manually with `git stash` / `gt polecat checkout-branch`.
		if branch != "" && git.IsProtectedBranch(branch) {
			fmt.Printf("\n%s Uncommitted changes detected on protected branch %q — REFUSING to auto-save\n",
				style.Bold.Render("⚠"), branch)
			fmt.Printf("  The gt-pvx safety net does not commit on main/master/develop because\n")
			fmt.Printf("  doing so would land in-progress work on the integration branch and\n")
			fmt.Printf("  (with auto-push) bypass the PR workflow entirely.\n\n")
			fmt.Printf("  Recover manually before re-running gt done:\n")
			fmt.Printf("    git stash push -m \"recover from gt done on %s\"\n", branch)
			fmt.Printf("    git checkout -b polecat/<your-name>-<bead-id>\n")
			fmt.Printf("    git stash pop\n")
			fmt.Printf("    git add . && git commit -m \"<your real message>\"\n\n")
			return fmt.Errorf("gt done aborted: refusing to auto-save uncommitted work on protected branch %q (G41 guard)", branch)
		}

		// Only exclude CLAUDE.md if it carries the polecat overlay marker —
		// AutoPreserveUncommittedWork always excludes CLAUDE.local.md but
		// doesn't know about this repo-specific overlay marker.
		var extraExclude []string
		if claudeData, readErr := os.ReadFile(filepath.Join(cwd, "CLAUDE.md")); readErr == nil {
			if strings.Contains(string(claudeData), templates.PolecatLifecycleMarker) {
				extraExclude = append(extraExclude, "CLAUDE.md")
			}
		}

		workStatus, wsErr := g.CheckUncommittedWork()
		runtimeOnly := wsErr == nil && workStatus.CleanExcludingRuntime()
		if runtimeOnly {
			fmt.Printf("\n%s Only runtime artifacts uncommitted (.beads/, .claude/, etc.) — nothing to auto-save\n", style.Bold.Render("ℹ"))
		} else {
			fmt.Printf("\n%s Uncommitted changes detected — auto-saving to prevent work loss\n", style.Bold.Render("⚠"))
		}
		if wsErr == nil {
			fmt.Printf("  Files: %s\n\n", workStatus.String())
		}

		// gt done pushes the branch itself later in this same flow, so the
		// shared preserve helper only needs to commit here — no separate
		// preservation-ref push (unlike the nuke/checkpoint call sites, which
		// have no later push step of their own).
		preserveResult, preserveErr := git.AutoPreserveUncommittedWork(g, branch, git.PreserveOptions{
			IssueID:           parseBranchName(branch).Issue,
			ExtraExcludePaths: extraExclude,
			ProtectedBranches: unverifiedGuardProtectedBranches,
		})
		if preserveErr != nil {
			return fmt.Errorf("gt-pvx safety net auto-save failed: %w\nResolve the issue first, or use --status DEFERRED to exit without completing", preserveErr)
		}
		if preserveResult.HooksFailed {
			// gt done pushes the branch itself later in this same flow
			// (see the comment above), so an unverified commit here would
			// otherwise reach origin regardless of AutoPreserveUncommittedWork's
			// own push gating. Refuse to proceed instead (gt-i4ej FIX 2) —
			// the work is safe in a local commit, just not pushed. This
			// fires both for a hook failure in this very call and for an
			// unverified commit left by an earlier auto-save cycle (the
			// durable trailer check — PR #184 review).
			return fmt.Errorf("gt-pvx safety net: this branch carries work committed with its pre-commit hook FAILING — refusing to push an unverified commit to origin.\n%s\n\nResolve the hook failure and re-run gt done. Your work is safe in a local commit; it has not been pushed", preserveResult.HookOutput)
		}
		if preserveResult.Committed {
			fmt.Printf("%s Auto-committed uncommitted work (safety net)\n", style.Bold.Render("✓"))
			fmt.Printf("  The agent should have committed before running gt done.\n")
			fmt.Printf("  This auto-save prevents work loss.\n\n")
			doneCleanupStatus = "unpushed" // Update status — changes are now committed but not pushed
		} else if runtimeOnly {
			fmt.Printf("%s Nothing to auto-commit — all uncommitted paths were runtime artifacts\n\n", style.Bold.Render("✓"))
		} else {
			// `git add -u` (gt-i4ej FIX 1) never stages a brand-new
			// untracked file — the accepted tradeoff of a safety net that
			// must never auto-publish a credential. Name exactly those new
			// files so the operator doesn't have to guess why the safety
			// net that just ran left the tree dirty — but only those:
			// lumping the deliberately-excluded overlay CLAUDE.md (a
			// tracked, modified file gt done itself unstaged) in as "new
			// untracked" told agents to commit the very file the exclusion
			// exists to keep out of the PR (PR #184 review).
			newUntracked, excludedLeft := classifyUnsavedPaths(workStatus, extraExclude)
			if len(newUntracked) > 0 {
				style.PrintWarning("auto-commit: %d new untracked file(s) were not auto-staged — they are never auto-captured by the add -u safety net; commit them yourself or re-run gt done after staging:\n  %s",
					len(newUntracked), strings.Join(newUntracked, "\n  "))
			} else if len(excludedLeft) > 0 {
				fmt.Printf("%s Nothing to auto-commit — the remaining changes are deliberately excluded from auto-save and must NOT be committed: %s\n\n",
					style.Bold.Render("✓"), strings.Join(excludedLeft, ", "))
			} else {
				style.PrintWarning("auto-commit: nothing left to commit after excluding runtime artifacts — uncommitted work may be at risk")
			}
		}
	}

	// Parse branch info
	info := parseBranchName(branch)

	// Override with explicit flags
	issueID := doneIssue
	if issueID == "" {
		issueID = info.Issue
	}
	worker := info.Worker

	// Determine polecat name from sender detection
	sender := detectSender()

	// Get agent bead ID for cross-referencing
	var agentBeadID string
	if roleInfo, err := GetRoleWithContext(cwd, townRoot); err == nil {
		if actor := roleInfo.ActorString(); actor != "" {
			sender = actor
		}
		ctx := RoleContext{
			Role:     roleInfo.Role,
			Rig:      roleInfo.Rig,
			Polecat:  roleInfo.Polecat,
			TownRoot: townRoot,
			WorkDir:  cwd,
		}
		agentBeadID = getAgentBeadID(ctx)

		// Recreate the agent bead if it's missing (hq-xu4p). Done-intent
		// labels, checkpoints, and active_mr all write to it; when it's gone
		// every write fails 'issue not found' and witness zombie detection +
		// done-resume silently degrade. Best-effort: a failed recreate just
		// leaves the existing warnings.
		ensureAgentBeadExists(beads.New(cwd).ForAgentBead(), agentBeadID, ctx)

		// Persistent polecat model (gt-hdf8): no deferred session kill.
		// Sessions stay alive after gt done — polecat transitions to IDLE.
	}
	polecatName := ""
	if parts := strings.Split(sender, "/"); len(parts) >= 2 {
		polecatName = parts[len(parts)-1]
	}

	var assignedIssueIDs []string
	loadAssignedIssueIDs := func() []string {
		if assignedIssueIDs == nil && sender != "" {
			assignedIssueIDs = findAssignedBeadsForAgent(cwd, sender)
		}
		return assignedIssueIDs
	}

	// If issue ID not set by flag or branch name, query for hooked beads
	// assigned to this agent. This replaces reading agent_bead.hook_bead
	// (hq-l6mm5: direct bead tracking instead of agent bead slot).
	if issueID == "" && sender != "" {
		if hookIssue, ambiguous := selectAssignedIssue("", loadAssignedIssueIDs()); hookIssue != "" {
			issueID = hookIssue
		} else if ambiguous {
			return fmt.Errorf("multiple active assignments found for %s; cannot infer issue from hook. Use --issue to disambiguate", sender)
		}
	}

	// Stale-branch guard (hq-l0fj): a redispatched polecat that reuses its
	// previous work branch carries the OLD bead-id in the branch name, which
	// would mis-attribute this MR (close credit goes to a closed bead; the
	// real issue stays open and hooked). When the branch-derived id differs
	// from the hooked bead, trust the hook. An explicit --issue flag still
	// wins, and subtask branches of the hooked bead (e.g. gt-abc.1 under
	// hooked gt-abc) are left alone.
	if doneIssue == "" && info.Issue != "" && sender != "" {
		if hookIssue, ambiguous := selectAssignedIssue(info.Issue, loadAssignedIssueIDs()); isStaleBranchIssue(info.Issue, hookIssue) {
			style.PrintWarning("branch %q embeds issue %s but your hooked bead is %s — submitting for %s (stale branch reuse?)", branch, info.Issue, hookIssue, hookIssue)
			fmt.Printf("  Fresh branches must be named polecat/<name>/<bead-id>@<suffix> for the bead you are working.\n")
			fmt.Printf("  Use --issue to override if the branch-derived id is actually correct.\n\n")
			issueID = hookIssue
		} else if ambiguous {
			return fmt.Errorf("branch %q embeds issue %s but %s has multiple active assignments; use --issue to disambiguate", branch, info.Issue, sender)
		}
	}

	worker = preferKnownWorker(branch, worker, polecatName, issueID)

	// Write done-intent label EARLY, before push/MR operations.
	// If gt done crashes after this point, the Witness can detect the intent
	// and auto-nuke the zombie polecat.
	//
	// Also read existing checkpoints for resume capability (gt-aufru).
	// If gt done was interrupted (SIGTERM, context exhaustion, SIGKILL),
	// checkpoints indicate which stages completed. On re-invocation, we
	// skip those stages to avoid repeating work or hitting errors.
	checkpoints := map[DoneCheckpoint]string{}
	if agentBeadID != "" {
		// Agent bead lives in town DB despite rig prefix — bypass routing.
		bd := beads.New(cwd).ForAgentBead()
		setDoneIntentLabel(bd, agentBeadID, exitType)
		checkpoints = readDoneCheckpoints(bd, agentBeadID)
		if len(checkpoints) > 0 {
			fmt.Printf("%s Resuming gt done from checkpoint (previous run was interrupted)\n", style.Bold.Render("→"))
		}
	}

	// Write heartbeat state="exiting" (gt-3vr5: heartbeat v2).
	// Tells the witness we're in the gt done flow — trust the agent until
	// heartbeat goes stale. No timer-based inference needed.
	// Parallel to done-intent label for backwards compat during migration.
	if sessionName := os.Getenv("GT_SESSION"); sessionName != "" && townRoot != "" {
		polecat.TouchSessionHeartbeatWithState(townRoot, sessionName, polecat.HeartbeatExiting, "gt done", issueID)
	}

	// For COMPLETED, we need an issue ID and branch must not be the default branch
	var mrID string
	var pushFailed bool
	var mrFailed bool
	var doneErrors []string
	var convoyInfo *ConvoyInfo // Populated if issue is tracked by a convoy
	if exitType == ExitCompleted {
		if branch == defaultBranch || branch == "master" {
			return fmt.Errorf("cannot submit %s/master branch to merge queue", defaultBranch)
		}

		// CRITICAL: Verify work exists before completing (hq-xthqf)
		// Polecats calling gt done without commits results in lost work.
		// We MUST check for:
		// 1. Working directory availability (can't verify git state without it)
		// 2. Uncommitted changes (work that would be lost)
		// 3. Unique commits compared to origin (ensures branch was pushed with actual work)

		// Block if working directory not available - can't verify git state
		if !cwdAvailable {
			return fmt.Errorf("cannot complete: working directory not available (worktree deleted?)\nUse --status DEFERRED to exit without completing")
		}

		// Block if there are uncommitted changes (would be lost on completion).
		// Runtime artifacts (.claude/, .opencode/, .beads/, .runtime/, __pycache__/) are
		// excluded — these are toolchain-managed and normally gitignored.
		// Without this filter, gt done fails on virtually every polecat because
		// Cursor creates .claude/ at runtime in every workspace.
		workStatus, err := g.CheckUncommittedWork()
		if err != nil {
			return fmt.Errorf("checking git status: %w", err)
		}
		if workStatus.HasUncommittedChanges && !workStatus.CleanExcludingRuntime() {
			return fmt.Errorf("cannot complete: uncommitted changes would be lost\nCommit your changes first, or use --status DEFERRED to exit without completing\nUncommitted: %s", workStatus.String())
		}

		if detachedErr != nil {
			clearDoneIntentOnHardFail(cwd, townRoot, agentBeadID, issueID)
			return fmt.Errorf("cannot complete: the host worktree has no branch checked out: %w", detachedErr)
		}

		// A remote polecat's commits are in its work ref, never in this
		// worktree. Refuse before anything is published or recorded if the
		// worker has not pushed them.
		if err := work.requireRemoteWork(g, branch); err != nil {
			clearDoneIntentOnHardFail(cwd, townRoot, agentBeadID, issueID)
			return err
		}
		if work.remote {
			fmt.Printf("→ Remote polecat: completing from %s without checking it out. Auto-rebase, overlay strip and submodule push do not apply and are skipped.\n", work.srcRef)
		}

		// Check if branch has commits ahead of origin/default
		// If not, work may have been pushed directly to main - that's fine, just skip MR
		originDefault := "origin/" + defaultBranch
		aheadCount, err := g.CommitsAhead(originDefault, work.rev)
		if err != nil {
			// Fallback to local branch comparison if origin not available
			aheadCount, err = g.CommitsAhead(defaultBranch, work.localRev(branch))
			if err != nil {
				// Can't determine - assume work exists and continue
				style.PrintWarning("could not check commits ahead of %s: %v", defaultBranch, err)
				aheadCount = 1
			}
		}

		// Check no_merge or review_only flags on the hooked bead. When set,
		// this is a non-code task (email, research, analysis, PRD review)
		// where zero commits is expected. Review-fix dispatches count too:
		// a thread can be resolved with replies alone (zero commits).
		// Must be checked before the zero-commit guard below (GH#2496, gt-kvf).
		isNoMergeTask := false
		if issueID != "" {
			noMergeBd := beads.New(cwd)
			if noMergeIssue, showErr := noMergeBd.Show(issueID); showErr == nil {
				if af := beads.ParseAttachmentFields(noMergeIssue); af != nil && (af.NoMerge || af.ReviewOnly || isReviewFixDispatch(af)) {
					isNoMergeTask = true
				}
			}
		}

		// If no commits ahead, work was likely pushed directly to main (or already merged)
		// For polecats, zero commits usually means the polecat sleepwalked through
		// implementation without writing code (gastown#1484, beads#emma).
		// The --cleanup-status=clean escape is preserved for legitimate report-only
		// tasks (audits, reviews) that the formula explicitly directs to use it.
		// no_merge/review_only tasks (GH#2496, gt-kvf) also bypass: non-code work has no commits by design.
		// IMPORTANT: The error message must NOT mention --cleanup-status=clean.
		// LLM agents read error messages and self-bypass (the original bug).
		if aheadCount == 0 {
			// isPolecat drives every guard in this branch (the "must have commits"
			// refusal and the worktree-reset detection). Resolved once via the
			// canonical role detector rather than a bare GT_POLECAT env check —
			// see isPolecatSession (hq-8ynas).
			isPolecat := isPolecatSession(cwd, townRoot)
			if requiresCommitsBeforeClose(isPolecat, explicitCleanupFlag(cmd, doneCleanupStatus), isNoMergeTask) {
				// Before failing, check whether commits exist on the remote feature branch.
				// After a polecat pushes to origin/<feature-branch> and submits an MR,
				// if master advances (e.g., other MRs land), the feature branch is no
				// longer ahead of origin/master — but the work WAS committed and pushed.
				// In that case, treat as "MR already submitted" and fall through. (GH#wd7)
				//
				// Require Evidence == "exact_remote_branch" specifically, not just
				// BranchPushedToRemote's bool (PR #234, discussion_r4050410848): inside
				// this block branch is never the default branch (line ~762 returns
				// early), so BranchPreservationStatus's exact-branch check always runs.
				// When origin/<branch> doesn't exist yet — the genuine zero-commit,
				// nothing-pushed case — it falls back to comparing HEAD against
				// origin/<default>, which HEAD always equals right after a fresh
				// branch-from-main checkout. That comparison_ref evidence would report
				// "Preserved" for a branch that was never pushed at all, making the
				// requiresCommitsBeforeClose fix above a no-op.
				//
				// exact_remote_branch only proves a ref of this name exists on the
				// remote and HEAD is an ancestor of it — it does NOT prove the branch
				// carries any commits, or that any work was preserved. A zero-commit
				// push (create branch, checkout, push with nothing new on it) or a
				// branch reset to origin/<default> both satisfy this evidence (PR #234
				// round 5). It is used here only to rule out the "never pushed at all"
				// case above; it is not proof of content, only proof the branch name
				// reached the remote.
				branchPushedWithWork := false
				if branch != defaultBranch {
					status, statusErr := g.BranchPreservationStatus(branch, "origin", nil)
					branchPushedWithWork = statusErr == nil && status.Preserved && status.Evidence == "exact_remote_branch"
				}
				if !branchPushedWithWork {
					// Refusing here must not leave the session looking like it's
					// mid-exit: setDoneIntentLabel + the "exiting" heartbeat were
					// both written earlier in this function, before we knew the
					// commit check would fail (PR #234 finding C).
					clearDoneIntentOnHardFail(cwd, townRoot, agentBeadID, issueID)
					return fmt.Errorf("cannot complete: no commits on branch ahead of %s\n"+
						"Polecats must have at least 1 commit to submit.\n"+
						"If the bug was already fixed upstream: gt done --status DEFERRED\n"+
						"If you're blocked: gt done --status ESCALATED",
						originDefault)
				}
			}

			// Non-polecat (crew/mayor), polecat with --cleanup-status=clean
			// (report-only tasks like audits/reviews), or no_merge polecat
			// (non-code tasks like email/research per GH#2496):
			// zero commits is valid.
			fmt.Printf("%s Branch has no commits ahead of %s\n", style.Bold.Render("→"), originDefault)
			fmt.Printf("  Work was likely pushed directly to main or already merged.\n")
			fmt.Printf("  Skipping MR creation - completing without merge request.\n\n")

			// G15 fix: Close the base issue when completing with no MR.
			// Without this, no-op polecats (bug already fixed) leave issues stuck
			// in HOOKED state with assignee pointing to the nuked polecat.
			// Normally the Refinery closes after merge, but with no MR, nothing
			// would ever close the issue.
			if issueID != "" {
				bd := beads.New(cwd)

				// Acceptance criteria gate: check for unchecked criteria before closing.
				// If criteria exist and are unchecked, warn and skip close — the bead stays
				// open for witness/mayor to handle.
				skipClose := false
				if issue, err := bd.Show(issueID); err == nil {
					if unchecked := beads.HasUncheckedCriteria(issue); unchecked > 0 {
						skipReason := fmt.Sprintf("issue %s has %d unchecked acceptance criteria — skipping close", issueID, unchecked)
						style.PrintWarning("%s", skipReason)
						fmt.Printf("  The bead will remain open for witness/mayor review.\n")
						notifyDoneCloseSkipped(townRoot, rigName, sender, issueID, skipReason)
						skipClose = true
					}
				}

				if !skipClose {
					closeReason := "Completed with no code changes (already fixed or pushed directly to main)"
					noMRCommitSHA, _ := g.Rev(work.rev)
					baseSHA, _ := g.Rev(originDefault)

					// Worktree-reset guard (hga-y3jm false-completion): a real code
					// polecat completing with a DETACHED HEAD is the signature of the
					// idle-reap/reuse thrash checking the worktree out to
					// origin/develop out from under the session — not a genuine no-op.
					// VerifyPushedCommit below would pass tautologically (HEAD sits on
					// the base branch), recording the base's own commit as the
					// polecat's "completion" and false-closing real, in-flight work
					// (how the v1.0.4 release bead was closed "no code changes").
					// Detached HEAD is used instead of a HEAD==base-tip SHA check
					// because the latter is defeated when the base advances after the
					// reset and false-positives a legitimate direct push-to-default;
					// both legitimate zero-commit completions sit ON a branch.
					//
					// Use the EXPLICIT --cleanup-status, not doneCleanupStatus: the
					// latter auto-detects "clean" for any clean+pushed tree (see ~line
					// 315), which a reset worktree always is, so it would exempt the
					// very case this guard catches. Only an explicit
					// --cleanup-status=clean (report-only audits/reviews) exempts.
					explicitCleanup := explicitCleanupFlag(cmd, doneCleanupStatus)
					// Re-read the branch here (not the value captured early in
					// runDone): rebase/checkout steps above may have changed it, and a
					// resolve failure ("" ) is itself suspect, so fail closed.
					curBranch, _ := g.CurrentBranch()
					if suspectedWorktreeReset(isPolecat, explicitCleanup, isNoMergeTask, curBranch) {
						// PR #234 finding C — see the no-commits-ahead refusal above.
						clearDoneIntentOnHardFail(cwd, townRoot, agentBeadID, issueID)
						return fmt.Errorf(
							"cannot complete: HEAD is detached (no branch) with no commits ahead of %s.\n"+
								"The worktree was almost certainly reset onto the base branch out from under this session.\n"+
								"Refusing to self-close (this would false-complete real work). Recover your branch and resubmit, or:\n"+
								"  gt done --status ESCALATED   (worktree reset — work needs recovery/review)\n"+
								"  gt done --status DEFERRED    (work was genuinely already merged upstream)",
							originDefault)
					}

					if doneSkipVerify {
						noteVerifiedPushSkipped(cwd, issueID, defaultBranch, noMRCommitSHA, "--skip-verify on no-MR close")
						closeReason = fmt.Sprintf("%s\nskip_verify: true%s", closeReason, completionCommitShaLine(noMRCommitSHA, baseSHA, defaultBranch, false))
					} else if !isNoMergeTask {
						if verifyErr := g.VerifyPushedCommit("origin", defaultBranch, noMRCommitSHA); verifyErr != nil {
							noteVerifiedPushFailure(cwd, issueID, defaultBranch, noMRCommitSHA, verifyErr)
							// PR #234 finding C — see the no-commits-ahead refusal above.
							clearDoneIntentOnHardFail(cwd, townRoot, agentBeadID, issueID)
							return fmt.Errorf("cannot close no-MR code bead: %w", verifyErr)
						}
						closeReason += completionCommitShaLine(noMRCommitSHA, baseSHA, defaultBranch, true)
					}
					// G15 fix: Force-close bypasses molecule dependency checks.
					// The polecat is about to be nuked — open wisps should not block closure.
					// Retry with backoff handles transient dolt lock contention (A2).
					var closeErr error
					for attempt := 1; attempt <= 3; attempt++ {
						closeErr = bd.ForceCloseWithReason(closeReason, issueID)
						if closeErr == nil {
							fmt.Printf("%s Issue %s closed (no MR needed)\n", style.Bold.Render("✓"), issueID)
							break
						}
						if attempt < 3 {
							style.PrintWarning("close attempt %d/3 failed: %v (retrying in %ds)", attempt, closeErr, attempt*2)
							time.Sleep(time.Duration(attempt*2) * time.Second)
						}
					}
					if closeErr != nil {
						style.PrintWarning("could not close issue %s after 3 attempts: %v (issue may be left HOOKED)", issueID, closeErr)
					}
				}
			}

			// Skip straight to witness notification (no MR needed)
			goto notifyWitness
		}

		// Branch contamination preflight: check if branch is significantly behind
		// the effective target branch, which indicates the branch may contain stale merge-base
		// artifacts that will pollute the PR diff. (GH#2220)
		//
		// The merge strategy is resolved here, ahead of the auto-rebase below,
		// because a direct push to the default branch must still rebase a
		// branch that is already on origin. It is acted on further down.
		convoyInfo = resolveConvoyInfoForIssue(issueID, cwd, townRoot, rigName)

		// gh#3400: Refresh remote tracking refs first so contamination check (and
		// the auto-rebase below) sees the current state of origin. Without this,
		// the local view of origin/<base> may be stale and we'd skip a rebase that
		// is actually needed.
		contaminationBase := doneContaminationBaseRef(defaultBranch, doneTarget)
		if fetchErr := g.Fetch("origin"); fetchErr != nil {
			style.PrintWarning("could not fetch origin before contamination check: %v (proceeding with local refs)", fetchErr)
		}
		contam, err := work.contamination(g, contaminationBase)
		if err == nil && contam.Behind > 0 {
			const warnThreshold = 50
			const blockThreshold = 200
			if contam.Behind >= blockThreshold {
				return fmt.Errorf("branch contamination: %d commits behind %s (threshold: %d)\n"+
					"The branch is severely stale and will include unrelated changes in the PR.\n"+
					"Fix: git fetch origin && git rebase %s",
					contam.Behind, contaminationBase, blockThreshold, contaminationBase)
			} else if contam.Behind >= warnThreshold {
				style.PrintWarning("branch is %d commits behind %s — consider rebasing to avoid PR contamination", contam.Behind, contaminationBase)
			}

			// gh#3400: Auto-rebase the polecat branch onto the latest target before
			// push, so the resulting MR/PR has a current base.
			alreadyPushed := checkpoints[CheckpointPushed] == branch
			var rebased bool
			var skipReason string
			var rebaseErr error
			if work.remote {
				// A rebase rewrites the branch in a worktree. The work is not in
				// one on this host; the worker rebases and pushes again.
				skipReason = "the work is on a remote worker"
			} else {
				rebased, skipReason, rebaseErr = autoRebaseOnTarget(g, branch, contaminationBase, contam.Behind, donePreVerified, alreadyPushed,
					convoyInfo != nil && convoyInfo.MergeStrategy == "direct")
			}
			if rebaseErr != nil {
				return rebaseErr
			}
			if rebased {
				fmt.Printf("%s Branch rebased onto %s\n", style.Bold.Render("✓"), contaminationBase)
				// Recompute commits ahead since rebase rewrote history.
				aheadCount, _ = g.CommitsAhead("origin/"+defaultBranch, "HEAD")
			} else if skipReason != "" {
				style.PrintWarning("branch is %d commits behind %s but %s; skipping auto-rebase", contam.Behind, contaminationBase, skipReason)
			}
		}

		// Strip Gas Town overlay from CLAUDE.md / CLAUDE.local.md (gt-p35).
		// Polecats commit the overlay (polecat lifecycle boilerplate) into repos,
		// overwriting project-specific CLAUDE.md content. Detect and revert before push.
		if stripped := !work.remote && stripOverlayCLAUDEmd(g, defaultBranch); stripped {
			// Recalculate commits ahead since we added a cleanup commit
			aheadCount, _ = g.CommitsAhead("origin/"+defaultBranch, "HEAD")
		}

		// Determine merge strategy from convoy (gt-myofa.3)
		// Convoys can override the default MR-based workflow:
		//   direct: push commits straight to target branch, bypass refinery
		//   mr:     default — create merge-request bead, refinery merges
		//   local:  keep on feature branch, no push, no MR (for human review/upstream PRs)
		//
		// Primary: read convoy info from the issue's attachment fields (gt-7b6wf fix).
		// gt sling stores convoy_id and merge_strategy on the issue when dispatching,
		// which avoids unreliable cross-rig dep resolution at gt done time.
		// Fallback: dep-based lookup via getConvoyInfoForIssue (for issues dispatched
		// before this fix, or where attachment fields weren't set).
		// G22 fix: use resolveConvoyInfoForIssue which applies the pr-mode
		// override (direct/local → mr when rig is pr-mode). Both this
		// primary site and the late-detected fallback below must route
		// through the same helper — if the override only fires at one
		// site, the bypass walks past it to the other. See the helper's
		// doc for the full rationale.
		// (convoyInfo was resolved above, before the auto-rebase.)

		// Handle "local" strategy: skip push and MR entirely
		if convoyInfo != nil && convoyInfo.MergeStrategy == "local" {
			fmt.Printf("%s Local merge strategy: skipping push and merge queue\n", style.Bold.Render("→"))
			fmt.Printf("  Branch: %s\n", branch)
			if issueID != "" {
				fmt.Printf("  Issue: %s\n", issueID)
			}
			fmt.Println()
			fmt.Printf("%s\n", style.Dim.Render("Work stays on local feature branch."))
			goto notifyWitness
		}

		// Handle "direct" strategy: push to target branch, skip MR
		if convoyInfo != nil && convoyInfo.MergeStrategy == "direct" {
			fmt.Printf("%s Direct merge strategy: pushing to %s\n", style.Bold.Render("→"), defaultBranch)
			if reason := refuseUnverifiedPushRef(g, work.srcRef, unverifiedGuardProtectedBranches); reason != "" {
				pushFailed = true
				doneErrors = append(doneErrors, reason)
				style.PrintWarning("%s", reason)
				goto notifyWitness
			}
			if reason := refuseWIPCommitPushRef(g, work.srcRef, unverifiedGuardProtectedBranches); reason != "" {
				pushFailed = true
				doneErrors = append(doneErrors, reason)
				style.PrintWarning("%s", reason)
				goto notifyWitness
			}
			// Push submodule changes before direct push (gt-dzs)
			if !work.remote {
				pushSubmoduleChanges(g, defaultBranch)
			}
			directRefspec := work.refspec(branch, defaultBranch)
			directPushErr := work.pushDirect(g, directRefspec)
			if directPushErr != nil {
				pushFailed = true
				errMsg := fmt.Sprintf("direct push to %s failed: %v", defaultBranch, directPushErr)
				doneErrors = append(doneErrors, errMsg)
				style.PrintWarning("%s", errMsg)
				goto notifyWitness
			}
			directCommitSHA, _ := g.Rev(work.rev)
			if doneSkipVerify {
				noteVerifiedPushSkipped(cwd, issueID, defaultBranch, directCommitSHA, "--skip-verify on direct merge")
			} else if verifyErr := g.VerifyPushedCommit("origin", defaultBranch, directCommitSHA); verifyErr != nil {
				pushFailed = true
				errMsg := verifyErr.Error()
				doneErrors = append(doneErrors, errMsg)
				noteVerifiedPushFailure(cwd, issueID, defaultBranch, directCommitSHA, verifyErr)
				style.PrintWarning("%s\nDirect merge pushed but remote verification failed. Source bead will remain in progress.", errMsg)
				goto notifyWitness
			}
			fmt.Printf("%s Branch pushed directly to %s\n", style.Bold.Render("✓"), defaultBranch)
			doneCleanupStatus = cleanupStatusAfterSuccessfulPush(doneCleanupStatus)

			// Close the base issue — no MR/refinery will close it
			if issueID != "" {
				directBd := beads.New(cwd)
				closeReason := fmt.Sprintf("Direct merge to %s (convoy strategy)", defaultBranch)
				var closeErr error
				for attempt := 1; attempt <= 3; attempt++ {
					closeErr = directBd.ForceCloseWithReason(closeReason, issueID)
					if closeErr == nil {
						fmt.Printf("%s Issue %s closed (direct merge)\n", style.Bold.Render("✓"), issueID)
						break
					}
					if attempt < 3 {
						style.PrintWarning("close attempt %d/3 failed: %v (retrying in %ds)", attempt, closeErr, attempt*2)
						time.Sleep(time.Duration(attempt*2) * time.Second)
					}
				}
				if closeErr != nil {
					style.PrintWarning("could not close issue %s after 3 attempts: %v", issueID, closeErr)
				}
			}

			goto notifyWitness
		}

		// Default: "mr" strategy (or no convoy) — push branch, create MR bead

		// Pre-declare push variables for checkpoint goto (gt-aufru)
		var refspec string
		var pushErr error
		var pushedCommitSHA string

		// The origin branch the work is published to: the polecat's own, except
		// for a remote review fix, which goes to the PR's branch. A local
		// review-fix polecat pushes there itself; a remote one cannot.
		publishBranch := branch
		var reviewFix *reviewFixPublish
		var guardRef string
		var delivered *git.PRHead
		if work.remote && issueID != "" {
			// Before planning: a delivered fix needs no push, and its PR may
			// have merged since.
			if delivered = deliveredReviewFix(g, work, cwd, issueID); delivered != nil {
				fmt.Printf("%s PR branch %s already holds the work (%s); nothing to publish\n", style.Bold.Render("✓"), delivered.Branch, delivered.State)
				publishBranch = delivered.Branch
				dropReviewDispatchFor(townRoot, rigName, os.Getenv("GT_POLECAT"), issueID)
				doneCleanupStatus = cleanupStatusAfterSuccessfulPush(doneCleanupStatus)
				goto afterPush
			}
			plan, err := remoteReviewFixPlan(g, work, townRoot, cwd, rigName, os.Getenv("GT_POLECAT"), issueID, defaultBranch)
			if err != nil {
				pushFailed = true
				errMsg := fmt.Sprintf("cannot publish the review fix: %v", err)
				doneErrors = append(doneErrors, errMsg)
				style.PrintWarning("%s", errMsg)
				goto notifyWitness
			}
			if plan != nil {
				reviewFix, publishBranch = plan, plan.branch
			}
		}

		// Resume: skip push if already completed in a previous run (gt-aufru).
		// Validate checkpoint branch matches current branch (ge-sbo: stale checkpoint
		// on polecat reassignment causes new work to skip push for old branch).
		if checkpoints[CheckpointPushed] != "" {
			switch {
			case checkpoints[CheckpointPushed] != branch:
				// Stale checkpoint from a previous assignment — discard and push normally.
				fmt.Printf("→ Discarding stale push checkpoint (was for branch %s, now on %s)\n",
					checkpoints[CheckpointPushed], branch)
			case !work.pushCheckpointHolds(g, publishBranch):
				// A remote worker pushed more after the checkpointed push.
				fmt.Printf("→ Discarding push checkpoint: %s has moved since it was published\n", work.srcRef)
			default:
				fmt.Printf("%s Branch already pushed (resumed from checkpoint)\n", style.Bold.Render("✓"))
				goto afterPush
			}
		}

		// Never publish a commit made with commit hooks bypassed (durable
		// Gastown-Unverified marker): the auto-save gate above only runs
		// when the tree was dirty, but an earlier auto-save/checkpoint
		// cycle can have left an unverified commit on a now-clean branch
		// (PR #184 review).
		// A review fix publishes the commit named in its plan, so that commit is
		// what the guards read.
		guardRef = work.srcRef
		if reviewFix != nil {
			guardRef = reviewFix.tip
		}
		if reason := refuseUnverifiedPushRef(g, guardRef, unverifiedGuardProtectedBranches); reason != "" {
			pushFailed = true
			doneErrors = append(doneErrors, reason)
			style.PrintWarning("%s", reason)
			goto notifyWitness
		}
		if reason := refuseWIPCommitPushRef(g, guardRef, unverifiedGuardProtectedBranches); reason != "" {
			pushFailed = true
			doneErrors = append(doneErrors, reason)
			style.PrintWarning("%s", reason)
			goto notifyWitness
		}

		// CRITICAL: Push branch BEFORE creating MR bead (hq-6dk53, hq-a4ksk)
		// The MR bead triggers Refinery to process this branch. If the branch
		// isn't pushed yet, Refinery finds nothing to merge. The worktree gets
		// nuked at the end of gt done, so the commits are lost forever.
		//
		// Auto-push submodule changes BEFORE parent push (gt-dzs).
		// If the parent repo's submodule pointer references commits that don't
		// exist on the submodule's remote, the Refinery MR will be broken.
		// Detect modified submodules and push each one first.
		if !work.remote {
			pushSubmoduleChanges(g, defaultBranch)
		}

		// Use explicit refspec (branch:branch) to create the remote branch.
		// Without refspec, git push follows the tracking config — polecat branches
		// track origin/main, so a bare push sends commits to main directly,
		// bypassing the MR/refinery flow (G20 root cause).
		fmt.Printf("Pushing branch to remote...\n")
		refspec = work.refspec(branch, branch)
		pushedCommitSHA, _ = g.Rev(work.rev)
		if reviewFix != nil {
			fmt.Printf("→ Review fix: fast-forwarding PR branch %s\n", publishBranch)
			pushedCommitSHA = reviewFix.tip
			pushErr = reviewFix.push(g)
		} else {
			pushErr = work.push(g, refspec)
		}
		// The fallbacks push without the review fix's fast-forward checks.
		if pushErr != nil && reviewFix == nil {
			// Primary push failed — try fallback from the bare repo (GH #1348).
			// When polecat sessions are reused or worktrees are stale, the worktree's
			// git context may be broken. But the branch always exists in the bare repo
			// (.repo.git) because worktree commits share the same object database.
			style.PrintWarning("primary push failed: %v — trying bare repo fallback...", pushErr)
			rigPath := filepath.Join(townRoot, rigName)
			bareRepoPath := filepath.Join(rigPath, ".repo.git")
			if _, statErr := os.Stat(bareRepoPath); statErr == nil {
				bareGit := git.NewGitWithDir(bareRepoPath, "")
				pushErr = work.push(bareGit, refspec)
				if pushErr != nil {
					style.PrintWarning("bare repo push also failed: %v", pushErr)
				} else {
					fmt.Printf("%s Branch pushed via bare repo fallback\n", style.Bold.Render("✓"))
				}
			} else {
				// No bare repo — try mayor/rig as last resort
				mayorPath := filepath.Join(rigPath, "mayor", "rig")
				if _, statErr := os.Stat(mayorPath); statErr == nil {
					mayorGit := git.NewGit(mayorPath)
					pushErr = work.push(mayorGit, refspec)
					if pushErr != nil {
						style.PrintWarning("mayor/rig push also failed: %v", pushErr)
					} else {
						fmt.Printf("%s Branch pushed via mayor/rig fallback\n", style.Bold.Render("✓"))
					}
				}
			}
		}

		if pushErr != nil {
			// All push attempts failed
			pushFailed = true
			errMsg := fmt.Sprintf("push failed for branch '%s': %v", publishBranch, pushErr)
			doneErrors = append(doneErrors, errMsg)
			style.PrintWarning("%s\nCommits exist locally but failed to push. Witness will be notified.", errMsg)
			goto notifyWitness
		}

		// Verify the pushed branch tip is the exact local commit before creating
		// any MR bead. Branch-exists checks are insufficient: a stale remote
		// branch can exist while the new commit never reached origin.
		if pushedCommitSHA == "" {
			pushedCommitSHA, _ = g.Rev(work.rev)
		}
		if doneSkipVerify {
			noteVerifiedPushSkipped(cwd, issueID, publishBranch, pushedCommitSHA, "--skip-verify on branch push")
		} else if verifyErr := verifyPushedCommitWithBareFallback(g, townRoot, rigName, publishBranch, pushedCommitSHA); verifyErr != nil {
			pushFailed = true
			errMsg := verifyErr.Error()
			doneErrors = append(doneErrors, errMsg)
			noteVerifiedPushFailure(cwd, issueID, publishBranch, pushedCommitSHA, verifyErr)
			style.PrintWarning("%s\nCommits exist locally but verified push failed. Witness will be notified.", errMsg)
			goto notifyWitness
		}
		fmt.Printf("%s Branch pushed to origin\n", style.Bold.Render("✓"))
		if reviewFix != nil {
			dropReviewDispatchFor(townRoot, rigName, os.Getenv("GT_POLECAT"), issueID)
		}

		// Fix cleanup_status after successful push (gt-wcr).
		// Status was detected before push, so "unpushed" is now stale.
		doneCleanupStatus = cleanupStatusAfterSuccessfulPush(doneCleanupStatus)

		// Write push checkpoint for resume (gt-aufru)
		if agentBeadID != "" {
			// Agent bead lives in town DB despite rig prefix — bypass routing.
			cpBd := beads.New(cwd).ForAgentBead()
			writeDoneCheckpoint(cpBd, agentBeadID, CheckpointPushed, branch)
		}

	afterPush:

		if issueID == "" {
			return fmt.Errorf("cannot determine source issue from branch '%s'; use --issue to specify", branch)
		}

		// Initialize beads — warn if resolved to a local .beads/ (no redirect).
		// Without a redirect, MR beads are invisible to the Refinery.
		resolvedBeads := beads.ResolveBeadsDir(cwd)
		if beads.IsLocalBeadsDir(cwd, resolvedBeads) {
			fmt.Fprintf(os.Stderr, "WARNING: beads resolved to local dir %s (no shared-beads redirect)\n", resolvedBeads)
			fmt.Fprintf(os.Stderr, "  MR beads written here will be invisible to the Refinery — run 'gt polecat repair' to fix\n")
		}
		bd := beads.NewWithBeadsDir(cwd, resolvedBeads)

		// Check for no_merge flag - if set, skip merge queue and notify for review.
		//
		// This read decides which merge path the completion takes, so a failure
		// here must NOT silently fall through to the regular merge-queue path:
		// an unreadable no_merge/review_pr flag on a review-fix bead is exactly
		// how duplicate superseding MR beads got created against in-flight PRs
		// (ha-z60). Fail the done and let the polecat retry instead.
		sourceIssueForNoMerge, err := bd.Show(issueID)
		if err != nil {
			return fmt.Errorf("reading source issue %s to select the merge path: %w\n"+
				"Retry 'gt done' — completing via the merge queue without the bead's no_merge/review_pr flags risks duplicate MRs", issueID, err)
		}
		attachmentFields := beads.ParseAttachmentFields(sourceIssueForNoMerge)
		// Review-fix dispatches (review_pr set) are no_merge by contract:
		// the polecat pushed fixes to an EXISTING PR branch that already
		// has an in-flight MR bead. Entering the regular merge path would
		// create a duplicate, superseding MR (ha-z60). Honoring review_pr
		// here also covers beads slung before --no-merge was stamped.
		if attachmentFields != nil && (attachmentFields.NoMerge || isReviewFixDispatch(attachmentFields)) {
			fmt.Printf("%s No-merge mode: skipping merge queue\n", style.Bold.Render("→"))
			fmt.Printf("  Branch: %s\n", branch)
			fmt.Printf("  Issue: %s\n", issueID)
			fmt.Println()

			// When merge_strategy=pr, create a GitHub PR for human review
			// instead of just leaving the branch on origin (gas-rfi).
			// prURL and prNumber are declared at outer scope so the
			// refinery-handoff block after this if/else can consume them
			// regardless of whether gh pr create succeeded, fell back to
			// FindPRNumber, or was skipped entirely (non-pr no_merge).
			var prURL string
			var prNumber int
			noMergeSettingsPath := filepath.Join(townRoot, rigName, "settings", "config.json")
			noMergeSettings, noMergeSettingsErr := config.LoadRigSettings(noMergeSettingsPath)
			mergeStrategyIsPR := noMergeSettingsErr == nil &&
				noMergeSettings.MergeQueue != nil && noMergeSettings.MergeQueue.MergeStrategy == "pr"

			// completion decides whether to create a fresh PR, reuse an
			// existing review-fix PR, or leave the branch as-is (gt-y4gw).
			// A completion error means review metadata is present but
			// unusable — fail loudly rather than falling through to
			// createPR, which is exactly how duplicate PRs #200/#201 and
			// #208/#219 got created.
			completion, completionErr := resolveNoMergeCompletion(attachmentFields, mergeStrategyIsPR)
			if completionErr != nil {
				return fmt.Errorf("resolving no-merge completion path for %s: %w\n"+
					"Retry 'gt done' — falling back to the polecat's own branch here is exactly what produced duplicate PRs #200/#201 and #208/#219", issueID, completionErr)
			}

			var headSHA string
			if completion.reusePR > 0 {
				headSHA, _ = g.Rev(work.rev)
				// The reuse path force-closes the bead as "completed against
				// PR #N" without pushing anything to that PR itself — verify
				// the work is on PR #N's head first, or a review-fix polecat
				// that landed on the wrong branch silently reports success
				// while the reviewed defect merges unfixed. A fix fast-
				// forwarded onto the PR branch has no PR under the polecat's
				// own branch name, so verifyReviewFixTarget also accepts
				// HEAD == the PR's head commit.
				if verifyErr := verifyReviewFixTarget(publishBranch, headSHA, attachmentFields.ReviewBranch, completion.reusePR, reviewFixPRProbe{
					findPRNumber: g.FindPRNumber,
					prHeadSHA:    g.GhPrHeadSHA,
				}); verifyErr != nil {
					return verifyErr
				}
				prNumber = completion.reusePR
				prURL = fmt.Sprintf("#%d", prNumber)
				fmt.Printf("%s Review-fix dispatch: completing against existing PR #%d (no new PR, no new MR bead)\n",
					style.Bold.Render("→"), prNumber)
			} else if completion.createPR {
				issueTitle := sourceIssueForNoMerge.Title
				prTitle := fmt.Sprintf("%s (%s)", issueTitle, issueID)
				if issueTitle == "" {
					prTitle = issueID
				}
				// Build PR body from bead description + diff stat
				var prBodyBuilder strings.Builder
				prBodyBuilder.WriteString("## Summary\n\n")
				if sourceIssueForNoMerge.Description != "" {
					// Strip attachment metadata lines from description
					descLines := strings.Split(sourceIssueForNoMerge.Description, "\n")
					var cleanDesc []string
					for _, line := range descLines {
						trimmed := strings.TrimSpace(line)
						if strings.HasPrefix(trimmed, "attached_") || strings.HasPrefix(trimmed, "dispatched_by:") || strings.HasPrefix(trimmed, "formula_vars:") {
							continue
						}
						cleanDesc = append(cleanDesc, line)
					}
					desc := strings.TrimSpace(strings.Join(cleanDesc, "\n"))
					if desc != "" {
						prBodyBuilder.WriteString(desc)
						prBodyBuilder.WriteString("\n\n")
					}
				}
				// Add diff stat for quick review context
				if diffStat, diffErr := g.DiffStat(defaultBranch + "..." + work.localRev(branch)); diffErr == nil && diffStat != "" {
					prBodyBuilder.WriteString("## Changes\n\n```\n")
					prBodyBuilder.WriteString(diffStat)
					prBodyBuilder.WriteString("```\n\n")
				}
				prBodyBuilder.WriteString("---\n")
				footer := "Issue: " + issueID
				if worker != "" {
					footer = "Polecat: " + worker + " | " + footer
				}
				prBodyBuilder.WriteString("*" + footer + "*\n")
				prBody := prBodyBuilder.String()

				ghCmd := exec.CommandContext(context.Background(), "gh", "pr", "create",
					"--base", defaultBranch,
					"--head", branch,
					"--title", prTitle,
					"--body", prBody,
				)
				ghCmd.Dir = cwd
				prOutput, prErr := ghCmd.Output()
				if prErr != nil {
					// `gh pr create` commonly fails with "A pull request
					// for branch X already exists" on `gt done` retries
					// (first run created the PR, second run sees it).
					// Fall back to a lookup so we still hand off to the
					// refinery — orphaning the PR on retry would defeat
					// the whole G11 fix. Non-fatal: if lookup also
					// fails, we proceed without prURL/prNumber and the
					// MR-creation block below skips, and the existing
					// force-close path records the failure.
					style.PrintWarning("gh pr create failed: %v — looking up existing PR on branch %s", prErr, branch)
					if existingNumber, findErr := g.FindPRNumber(branch); findErr != nil {
						style.PrintWarning("PR lookup also failed: %v", findErr)
					} else if existingNumber > 0 {
						prNumber = existingNumber
						prURL = fmt.Sprintf("#%d on branch %s", existingNumber, branch) // display only; real URL not needed for the MR handoff
						fmt.Printf("%s Found existing PR #%d on branch %s — reusing for refinery handoff\n", style.Bold.Render("✓"), existingNumber, branch)
					}
				} else {
					prURL = strings.TrimSpace(string(prOutput))
					fmt.Printf("%s GitHub PR created: %s\n", style.Bold.Render("✓"), prURL)
					if n, parseErr := parsePRNumberFromURL(prURL); parseErr != nil {
						// URL parse fell over (unexpected gh output
						// format, truncated stdout, etc.). The PR is
						// almost certainly open — fall back to
						// FindPRNumber so we don't orphan it. Same
						// strategy as the create-error branch above.
						style.PrintWarning("could not parse PR number from %q: %v — falling back to FindPRNumber", prURL, parseErr)
						if existingNumber, findErr := g.FindPRNumber(branch); findErr != nil {
							style.PrintWarning("PR lookup also failed: %v — MR bead handoff will be skipped", findErr)
						} else if existingNumber > 0 {
							prNumber = existingNumber
							fmt.Printf("%s Resolved PR #%d via FindPRNumber — reusing for refinery handoff\n", style.Bold.Render("✓"), existingNumber)
						}
					} else {
						prNumber = n
					}
				}
			} else {
				fmt.Printf("%s\n", style.Dim.Render("Work stays on feature branch for human review."))
			}

			// Above sets prNumber > 0 when we created a fresh PR, or
			// reused an existing review-fix PR (completion.reusePR > 0).
			// Declare the flag at outer scope so the work-bead close
			// guard below can read it.
			refineryOwnsMerge := false

			// When a PR exists for this work under merge_strategy=pr,
			// hand it off to the refinery by creating an MR bead that
			// carries `review_pr: <N>`. Without this, the refinery
			// never sees the PR, so no review is requested,
			// no CI-gate runs, no human-approval escalation fires —
			// the PR sits orphaned from the review/merge pipeline.
			// See G11 in docs/design/refinery-pr-workflow.md. Skipped
			// for non-pr no_merge (the work legitimately ends there
			// with a READY_FOR_REVIEW mail + closed bead) AND for a
			// reused review-fix PR — its MR bead already exists and
			// already carries review_pr (gt-y4gw); creating another
			// one here is exactly the duplicate-MR bug this fixes.
			if completion.reusePR == 0 && prNumber > 0 {
				mrID, refineryOwnsMerge = handoffPRToRefinery(bd, handoffPRArgs{
					branch:            branch,
					target:            defaultBranch,
					sourceIssueID:     issueID,
					rigName:           rigName,
					prNumber:          prNumber,
					worker:            worker,
					donePriority:      donePriority,
					sourceIssueForPri: sourceIssueForNoMerge,
				})
				// When the handoff fails (MR bead create/readback
				// didn't land), the PR exists on GitHub but the
				// refinery won't see it. Surface this up to the
				// witness-completion metadata so the audit trail
				// (and any orphaned-PR debugging) reflects it
				// properly — otherwise downstream sees
				// MRFailed=false and assumes the merge pipeline is
				// healthy. Specific-log the handoff failure so the
				// witness's error summary is actionable instead of
				// a generic "done completed with errors".
				if !refineryOwnsMerge {
					mrFailed = true
					doneErrors = append(doneErrors, fmt.Sprintf(
						"MR bead handoff for PR #%d failed: refinery will not pick up branch %s; dispatcher intervention required",
						prNumber, branch))
				}
			} else if completion.reusePR == 0 && prURL != "" {
				// Edge case: `gh pr create` succeeded (or reported a
				// URL) but BOTH parsePRNumberFromURL AND the
				// FindPRNumber fallback failed — prNumber stays 0 so
				// we never called the handoff. The PR is almost
				// certainly open on GitHub, but the refinery won't
				// see it. Flag as MR failure so the witness metadata
				// (MRFailed=true, doneErrors listing the branch)
				// accurately reflects the orphaned state. Without
				// this, downstream would treat the run as a clean
				// completion despite the orphan.
				mrFailed = true
				doneErrors = append(doneErrors, fmt.Sprintf(
					"PR appears to exist on branch %s but PR number could not be resolved (URL parse + FindPRNumber both failed); refinery will not pick up and manual dispatcher intervention is required",
					branch))
			} else if completion.reusePR == 0 && mergeStrategyIsPR {
				// mergeStrategyIsPR requested a PR (completion.createPR),
				// but both `gh pr create` and the FindPRNumber fallback
				// failed above: prNumber and prURL are both zero-valued.
				// Without this branch, mrFailed stays false and the
				// no-merge close path below reports "No-merge work
				// completed" as if this were the legitimate branch-only
				// no-merge case, closing the bead with no PR and no MR
				// bead tracking it.
				mrFailed = true
				doneErrors = append(doneErrors, fmt.Sprintf(
					"merge_strategy=pr requested but no PR could be created or found for branch %s; dispatcher intervention required", branch))
			} else if completion.reusePR > 0 {
				// Reused-PR path skips the handoff above on the assumption
				// that PR #N's MR bead already exists and already carries
				// review_pr. That assumption isn't checked anywhere else —
				// a review-fix dispatch bead only carries review_pr/branch/
				// source_issue, so review_pr can point at a PR whose MR bead
				// is gone (closed, superseded, hand-stamped). Verify one is
				// actually live before declaring this a clean completion;
				// otherwise the PR sits orphaned from the merge pipeline
				// while gt done reports success.
				lookup, lookupErr := completeReviewFixMR(bd, completion.reusePR, issueID, branch)
				if lookupErr != nil {
					// Fail closed: the lookup couldn't establish whether a
					// live MR owns this work bead, so neither leave-open nor
					// force-close is safe to pick. Abort — the bead stays as
					// it is and gt done is retryable.
					return lookupErr
				}
				mrID = lookup.mrID
				refineryOwnsMerge = lookup.refineryOwnsMerge
				// A merged PR has no live MR bead, and needs none.
				if lookup.mrFailed && (delivered == nil || delivered.State != "MERGED") {
					mrFailed = true
					doneErrors = append(doneErrors, lookup.errMsg)
				}
			}

			// Mail dispatcher with READY_FOR_REVIEW.
			// Track whether the notification actually landed so the close
			// reason reflects reality (not an aspirational "dispatcher
			// notified" label when DispatchedBy was empty or mail failed).
			dispatcherNotified := false
			if dispatcher := attachmentFields.DispatchedBy; dispatcher != "" {
				townRouter := mail.NewRouter(townRoot)
				defer townRouter.WaitPendingNotifications()
				reviewBody := fmt.Sprintf("Branch: %s\nIssue: %s\nReady for review.", branch, issueID)
				if prURL != "" {
					reviewBody = fmt.Sprintf("Branch: %s\nIssue: %s\nPR: %s\nReady for review.", branch, issueID, prURL)
				}
				reviewMsg := &mail.Message{
					To:      dispatcher,
					From:    detectSender(),
					Subject: fmt.Sprintf("READY_FOR_REVIEW: %s", issueID),
					Body:    reviewBody,
				}
				if err := townRouter.Send(reviewMsg); err != nil {
					style.PrintWarning("could not notify dispatcher: %v", err)
				} else {
					fmt.Printf("%s Dispatcher notified: READY_FOR_REVIEW\n", style.Bold.Render("✓"))
					dispatcherNotified = true
				}
			}

			// Close the attached molecule (wisp) — the polecat is done
			// with its work regardless of who owns the merge. Same
			// ordering the regular gt done path uses (see
			// updateAgentStateOnDone). Do this FIRST so the guard there
			// doesn't skip it if we later close the work bead too.
			if attachmentFields.AttachedMolecule != "" {
				if n := closeDescendants(bd, attachmentFields.AttachedMolecule); n > 0 {
					fmt.Fprintf(os.Stderr, "Closed %d molecule step(s) for %s\n", n, attachmentFields.AttachedMolecule)
				}
				if closeErr := bd.ForceCloseWithReason("done", attachmentFields.AttachedMolecule); closeErr != nil {
					if !errors.Is(closeErr, beads.ErrNotFound) {
						style.PrintWarning("couldn't close attached molecule %s: %v", attachmentFields.AttachedMolecule, closeErr)
					}
				}
			}

			// If the refinery now owns merge (MR bead queued for the
			// PR we just created), leave the work bead open. The
			// refinery will close it on merge — same lifecycle as any
			// other MR. Closing here would strand the MR without its
			// source_issue.
			if refineryOwnsMerge {
				fmt.Printf("%s Work bead %s left open — refinery will close on merge\n", style.Bold.Render("→"), issueID)
				goto notifyWitness
			}

			// mrFailed means the PR/MR handoff didn't verifiably land
			// (handoff error, unparseable PR URL, no PR found at all, or
			// no live MR bead for a reused review-fix PR). This must gate
			// the force-close below: shouldCloseHookedBead's later
			// mrFailed check (see updateAgentStateOnDone) never gets a
			// say once bd.Show finds the bead already terminal.
			if !shouldForceCloseNoMerge(mrFailed) {
				fmt.Printf("%s Work bead %s left open — MR handoff failed, dispatcher intervention required\n", style.Bold.Render("→"), issueID)
				goto notifyWitness
			}

			// No-merge path without a PR (or with MR-bead creation
			// failure) — close the work bead so it doesn't sit open
			// forever. This is the fix for #3363. Compose the reason
			// from observed state so the audit trail is accurate
			// (matters when DispatchedBy was empty or mail failed).
			closeReason := "No-merge work completed"
			switch {
			case completion.reusePR > 0:
				// Review-fix dispatch: the fix already landed on the
				// existing PR's branch, and that PR's MR bead already
				// carries review_pr — there was no handoff to attempt.
				closeReason += fmt.Sprintf("; review-fix dispatch completed against PR #%d", completion.reusePR)
				if mrFailed {
					// mrFailed was set above when the lookup definitively
					// found no live MR bead for this PR (a lookup ERROR
					// aborts gt done before reaching here) — the audit
					// trail must not read as a clean completion.
					closeReason += "; but no live MR bead tracks it - refinery will not pick up"
				}
			case prURL != "":
				// prURL is non-empty but refineryOwnsMerge is false —
				// MR bead creation failed. Flag that so the audit
				// trail explains why the refinery never picked up.
				closeReason += fmt.Sprintf("; PR %s opened but MR bead handoff failed", prURL)
			}
			switch {
			case dispatcherNotified:
				closeReason += "; dispatcher notified"
			case attachmentFields.DispatchedBy == "":
				closeReason += "; no dispatcher recorded"
			default:
				closeReason += "; dispatcher notification failed"
			}

			var noMergeCloseErr error
			for attempt := 1; attempt <= 3; attempt++ {
				noMergeCloseErr = bd.ForceCloseWithReason(closeReason, issueID)
				if noMergeCloseErr == nil {
					fmt.Printf("%s Work bead %s closed\n", style.Bold.Render("✓"), issueID)
					break
				}
				if attempt < 3 {
					style.PrintWarning("bead close attempt %d/3 failed: %v (retrying in %ds)", attempt, noMergeCloseErr, attempt*2)
					time.Sleep(time.Duration(attempt*2) * time.Second)
				}
			}
			if noMergeCloseErr != nil {
				style.PrintWarning("could not close no-merge bead %s: %v — dispatcher must close manually", issueID, noMergeCloseErr)
			}

			goto notifyWitness
		}

		// Fallback: check if issue belongs to a direct-merge convoy that the
		// primary check (line ~483) missed — e.g., issues dispatched before the
		// attachment-field fix, or where dep-based lookup failed at that point.
		// At this stage the branch was pushed to origin/<branch> (feature branch),
		// NOT to main. So we must push to main now before skipping MR creation.
		//
		// G22 fix: use the pr-mode-aware resolver so the late-detected path
		// ALSO honors the rig's pr-mode override, not just the primary site.
		convoyInfo = resolveConvoyInfoForIssue(issueID, cwd, townRoot, rigName)
		if convoyInfo != nil && convoyInfo.MergeStrategy == "direct" {
			fmt.Printf("%s Late-detected direct merge strategy: pushing to %s\n", style.Bold.Render("→"), defaultBranch)
			fmt.Printf("  Convoy: %s\n", convoyInfo.ID)

			if reason := refuseUnverifiedPushRef(g, work.srcRef, unverifiedGuardProtectedBranches); reason != "" {
				pushFailed = true
				doneErrors = append(doneErrors, reason)
				style.PrintWarning("%s", reason)
				goto notifyWitness
			}
			if reason := refuseWIPCommitPushRef(g, work.srcRef, unverifiedGuardProtectedBranches); reason != "" {
				pushFailed = true
				doneErrors = append(doneErrors, reason)
				style.PrintWarning("%s", reason)
				goto notifyWitness
			}

			// Push branch directly to main (the earlier push went to origin/<branch>)
			directRefspec := work.refspec(branch, defaultBranch)
			directPushErr := work.pushDirect(g, directRefspec)
			if directPushErr != nil {
				// Direct push failed — fall through to normal MR creation
				style.PrintWarning("late direct push to %s failed: %v — falling through to MR", defaultBranch, directPushErr)
			} else {
				lateDirectCommitSHA, _ := g.Rev(work.rev)
				if doneSkipVerify {
					noteVerifiedPushSkipped(cwd, issueID, defaultBranch, lateDirectCommitSHA, "--skip-verify on late direct merge")
				} else if verifyErr := g.VerifyPushedCommit("origin", defaultBranch, lateDirectCommitSHA); verifyErr != nil {
					pushFailed = true
					errMsg := verifyErr.Error()
					doneErrors = append(doneErrors, errMsg)
					noteVerifiedPushFailure(cwd, issueID, defaultBranch, lateDirectCommitSHA, verifyErr)
					style.PrintWarning("%s\nLate direct merge pushed but remote verification failed. Source bead will remain in progress.", errMsg)
					goto notifyWitness
				}
				fmt.Printf("%s Branch pushed directly to %s\n", style.Bold.Render("✓"), defaultBranch)
				doneCleanupStatus = cleanupStatusAfterSuccessfulPush(doneCleanupStatus)

				// Close the issue directly — refinery won't process it.
				if issueID != "" {
					var closeErr error
					for attempt := 1; attempt <= 3; attempt++ {
						closeErr = bd.ForceCloseWithReason(
							fmt.Sprintf("Direct merge to %s (convoy strategy, late detection)", defaultBranch), issueID)
						if closeErr == nil {
							fmt.Printf("%s Issue %s closed (direct merge)\n", style.Bold.Render("✓"), issueID)
							break
						}
						if attempt < 3 {
							style.PrintWarning("close attempt %d/3 failed: %v (retrying in %ds)", attempt, closeErr, attempt*2)
							time.Sleep(time.Duration(attempt*2) * time.Second)
						}
					}
					if closeErr != nil {
						style.PrintWarning("could not close issue %s after 3 attempts: %v", issueID, closeErr)
					}
				}

				goto notifyWitness
			}
		}

		// Determine target branch for the MR.
		// Priority: explicit --target flag > formula_vars base_branch > integration branch auto-detect > rig default.
		target := defaultBranch
		explicitTarget := false

		// 1. Explicit --target flag (highest priority — polecat knows its base branch).
		// This is the most reliable path: the formula passes {{base_branch}} directly,
		// avoiding any dependency on bd.Show() or Dolt availability.
		if doneTarget != "" {
			target = doneTarget
			explicitTarget = true
			fmt.Printf("  Target branch: %s (from --target flag)\n", target)
		}

		// 2. Check for --base-branch override in formula vars (stored on bead at sling time).
		// Fallback for polecats dispatched before --target flag existed, or when
		// the formula doesn't pass --target explicitly.
		if !explicitTarget && target == defaultBranch && sourceIssueForNoMerge != nil {
			if af := beads.ParseAttachmentFields(sourceIssueForNoMerge); af != nil {
				if bb := extractFormulaVar(af.FormulaVars, "base_branch"); bb != "" && bb != defaultBranch {
					target = bb
					fmt.Printf("  Target branch override: %s (from formula_vars)\n", target)
				}
			}
		} else if !explicitTarget && target == defaultBranch && sourceIssueForNoMerge == nil && issueID != "" {
			// sourceIssueForNoMerge is nil — bd.Show(issueID) failed earlier.
			// This is the silent failure path that caused 150+ procedure beads to
			// target main instead of feat/contract-review-procedure.
			style.PrintWarning("could not load source issue %s for target branch detection (Dolt/beads lookup failed) — using default branch %s", issueID, defaultBranch)
		}

		// 3. Auto-detect integration branch from epic hierarchy (if enabled).
		// Only overrides if no explicit target was set above.
		if !explicitTarget && target == defaultBranch {
			refineryEnabled := true
			settingsPath := filepath.Join(townRoot, rigName, "settings", "config.json")
			if settings, err := config.LoadRigSettings(settingsPath); err == nil && settings.MergeQueue != nil {
				refineryEnabled = settings.MergeQueue.IsRefineryIntegrationEnabled()
			}
			if refineryEnabled {
				autoTarget, err := beads.DetectIntegrationBranch(bd, g, issueID)
				if err == nil && autoTarget != "" {
					target = autoTarget
				}
			}
		}

		// gt-beuz: refuse an MR that is self-referential, targets the wrong base,
		// or carries commits already on another open PR (e.g. a copy of a draft PR's branch).
		if guardWarnings, guardErr := checkMRSubmitGuards(work.mrGuardEnv(g), branch, target); guardErr != nil {
			clearDoneIntentOnHardFail(cwd, townRoot, agentBeadID, issueID)
			return guardErr
		} else {
			for _, w := range guardWarnings {
				style.PrintWarning("%s", w)
			}
		}

		// Get source issue for priority inheritance
		var priority int
		if donePriority >= 0 {
			priority = donePriority
		} else {
			sourceIssue, err := bd.Show(issueID)
			if err != nil {
				priority = 2 // Default
			} else {
				priority = sourceIssue.Priority
			}
		}

		// Pre-declare for checkpoint goto (gt-aufru)
		var existingMR *beads.Issue
		var commitSHA string

		// GH#3032: Resolve HEAD commit SHA for MR dedup.
		// Branch name alone is not a valid dedup key — a polecat may push new
		// commits to the same branch after a gate failure. The commit SHA
		// distinguishes genuinely new submissions from idempotent retries.
		commitSHA, _ = g.Rev(work.rev)

		// Resume: skip MR creation if already completed in a previous run (gt-aufru).
		// Mirrors the push checkpoint pattern above. Without this, every retry
		// re-attempts bd.Create which hits unique constraints or creates duplicates.
		// Validate that the checkpoint MR corresponds to the current branch (ge-sbo:
		// stale checkpoint on polecat reassignment would reuse old MR for new work).
		if checkpoints[CheckpointMRCreated] != "" {
			cpMRID := checkpoints[CheckpointMRCreated]
			if cpMR, cpErr := bd.Show(cpMRID); cpErr == nil && cpMR != nil {
				branchPrefix := "branch: " + branch + "\n"
				if strings.HasPrefix(cpMR.Description, branchPrefix) {
					mrID = cpMRID
					fmt.Printf("%s MR already created (resumed from checkpoint: %s)\n", style.Bold.Render("✓"), mrID)
					goto afterMR
				}
				// Checkpoint MR is for a different branch — discard and create fresh.
				fmt.Printf("→ Discarding stale MR checkpoint %s (was for different branch)\n", cpMRID)
			}
			// If MR lookup fails, fall through to create/find MR normally.
		}

		// Check if MR bead already exists for this branch+SHA (idempotency)
		if commitSHA != "" {
			existingMR, err = bd.FindMRForBranchAndSHA(branch, commitSHA)
		} else {
			existingMR, err = bd.FindMRForBranch(branch)
		}
		if err != nil {
			style.PrintWarning("could not check for existing MR: %v", err)
			// Continue with creation attempt - Create will fail if duplicate
		}

		// A branch whose PR the refinery already tracks gets no second MR when
		// its HEAD moves: the SHA-keyed lookup above misses it, and the supersede
		// below only closes MRs of the same source issue, so a review-fix bead
		// without review_pr (e.g. scoped by the mayor) would mint a duplicate
		// beside the in-flight one (gt-lil3e).
		if existingMR == nil {
			if inFlight, ifErr := bd.FindInFlightPRMRForBranch(branch); ifErr != nil {
				style.PrintWarning("could not check for an in-flight PR MR: %v", ifErr)
			} else if inFlight != nil {
				existingMR = inFlight
				fmt.Printf("%s Branch %s already has in-flight MR %s tracking its PR — not creating another\n",
					style.Bold.Render("✓"), branch, inFlight.ID)
			}
		}

		if existingMR != nil {
			// MR already exists with same branch AND commit — true idempotent retry
			mrID = existingMR.ID
			fmt.Printf("%s MR already exists (idempotent)\n", style.Bold.Render("✓"))
			fmt.Printf("  MR ID: %s\n", style.Bold.Render(mrID))
		} else {
			// Build MR bead title and description
			title := fmt.Sprintf("Merge: %s", issueID)
			description := fmt.Sprintf("branch: %s\ntarget: %s\nsource_issue: %s\nrig: %s",
				branch, target, issueID, rigName)
			if commitSHA != "" {
				description += fmt.Sprintf("\ncommit_sha: %s", commitSHA)
			}
			if doneSkipVerify {
				description += "\nskip_verify: true"
			}
			if worker != "" {
				description += fmt.Sprintf("\nworker: %s", worker)
			}
			if agentBeadID != "" {
				description += fmt.Sprintf("\nagent_bead: %s", agentBeadID)
			}

			// Add conflict resolution tracking fields (initialized, updated by Refinery)
			description += "\nretry_count: 0"
			description += "\nlast_conflict_sha: null"
			description += "\nconflict_task_id: null"

			// Phase 3: Add pre-verification metadata if polecat ran gates after rebasing.
			// The refinery uses these fields to fast-path merge without re-running gates.
			if donePreVerified {
				description += "\npre_verified: true"
				description += fmt.Sprintf("\npre_verified_at: %s", time.Now().UTC().Format(time.RFC3339))
				// Capture current origin/target HEAD as the verified base.
				// The polecat rebased onto this SHA before running gates.
				if verifiedBase, baseErr := g.Rev("origin/" + target); baseErr == nil {
					description += fmt.Sprintf("\npre_verified_base: %s", verifiedBase)
				} else {
					style.PrintWarning("could not resolve origin/%s for pre-verified base: %v (pre-verification data incomplete)", target, baseErr)
				}
			}

			mrIssue, err := bd.Create(beads.CreateOptions{
				Title:       title,
				Labels:      []string{"gt:merge-request"},
				Priority:    priority,
				Description: description,
				Ephemeral:   true,
				Rig:         rigName, // Ensure MR bead is created in the rig's database (gt-7y7)
			})
			if err != nil {
				// gt-5u4: Hard-fail when the MR bead cannot be created. The branch was
				// already pushed, but without a merge slot the refinery has nothing to
				// act on. The previous behavior (warn + mrFailed=true + goto notifyWitness)
				// let the polecat transition to IDLE and report COMPLETED even though no
				// merge slot existed — Layer 3 of the silent-failure cascade in gt-hwd.
				// Returning here exits non-zero, leaves the source bead open (the IDLE
				// transition and bead-close logic live past notifyWitness, which we skip),
				// and leaves the branch on origin so a re-run of `gt done` re-attempts MR
				// creation once the underlying error is fixed.
				clearDoneIntentOnHardFail(cwd, townRoot, agentBeadID, issueID)
				return errMRCreateFailed(branch, err)
			}
			mrID = mrIssue.ID

			// Guard against empty ID from bd create (observed in ephemeral/wisp mode).
			// gt-5u4: Same silent-failure cascade as a Create error — an empty ID means
			// no usable merge slot, so hard-fail rather than goto notifyWitness.
			if mrID == "" {
				clearDoneIntentOnHardFail(cwd, townRoot, agentBeadID, issueID)
				return errMREmptyID(branch, "gt done")
			}

			// GH#1945: Verify MR bead is readable before considering it confirmed.
			// bd.Create() succeeds when the bead is written locally, but if the write
			// didn't persist (Dolt failure, corrupt state), we'd nuke the worktree
			// with no MR in the queue — losing the polecat's work permanently.
			// gt-5u4: An unconfirmed merge slot is the same silent failure — hard-fail
			// (which also preserves the worktree, since the nuke lives past notifyWitness).
			if verifiedMR, verifyErr := bd.Show(mrID); verifyErr != nil || verifiedMR == nil {
				clearDoneIntentOnHardFail(cwd, townRoot, agentBeadID, issueID)
				return errMRReadbackFailed(branch, mrID, verifyErr, "gt done")
			}

			// gt-gpy: Validate that the MR bead landed in the rig's database.
			// If the source bead has a cross-rig prefix (e.g., hq-), the routing
			// could still resolve to the wrong database despite Rig: rigName.
			// This is a warning-only guard — mrFailed is NOT set on mismatch.
			if prefixErr := beads.ValidateRigPrefix(townRoot, rigName, mrID); prefixErr != nil {
				style.PrintWarning("MR bead prefix mismatch: %v\nThe refinery may not find this MR — check 'gt mq list %s'", prefixErr, rigName)
			}

			// GH#3032: Supersede older open MRs for the same source issue.
			// When a polecat re-submits after fixing a gate failure, the old MR
			// (same branch, different SHA) is stale. Close it so the refinery
			// doesn't process the old submission.
			if issueID != "" {
				if oldMRs, findErr := bd.FindOpenMRsForIssue(issueID); findErr == nil {
					for _, old := range oldMRs {
						if old.ID == mrID {
							continue // skip the one we just created
						}
						reason := fmt.Sprintf("superseded by %s", mrID)
						if closeErr := bd.CloseWithReason(reason, old.ID); closeErr != nil {
							style.PrintWarning("could not supersede old MR %s: %v", old.ID, closeErr)
							continue
						}
						fmt.Printf("  %s Superseded old MR: %s\n", style.Dim.Render("○"), old.ID)
					}
				}
			}

			// Update agent bead with active_mr reference (for traceability).
			// Agent beads live in HQ regardless of rig prefix — bypass routing
			// via ForAgentBead() to avoid the "issue not found" warning that
			// leaves active_mr null after every gt done (hq-e73z).
			if agentBeadID != "" {
				if err := bd.ForAgentBead().UpdateAgentActiveMR(agentBeadID, mrID); err != nil {
					style.PrintWarning("could not update agent bead with active_mr: %v", err)
				}
			}

			// GH#2599: Back-link source issue to MR bead for discoverability.
			if issueID != "" {
				comment := fmt.Sprintf("MR created: %s", mrID)
				if _, err := bd.Run("comments", "add", issueID, comment); err != nil {
					style.PrintWarning("could not back-link source issue %s to MR %s: %v", issueID, mrID, err)
				}
			}

			// Success output
			fmt.Printf("%s Work submitted to merge queue (verified)\n", style.Bold.Render("✓"))
			fmt.Printf("  MR ID: %s\n", style.Bold.Render(mrID))

			// G19c: Under merge_strategy=pr the refinery — NOT the polecat —
			// opens the PR once it picks up the MR bead. Without this
			// explicit callout, LLM polecats trained on GitHub-first
			// workflows probe `gh pr list` after `gt done`, see no PR, and
			// improvise with `gh pr create` directly. That exact sequence
			// reproduced on slit's PR #16 (2026-04-20 Telegraph v1 L3).
			// The tap-guard pr-workflow blocks the improvised command
			// (G19b), but the clearer signal here prevents the LLM from
			// reaching for it at all.
			//
			// Banner is config-aware: the step list matches what the rig's
			// MergeQueue actually does. If PRReviewer is unset, the
			// automated-review and review-fix-loop steps drop; if
			// PRApprover is set, the approval step names the specific
			// approver.
			printPRModeNextSteps(townRoot, rigName)

			// NOTE: Refinery nudge is deferred to AFTER the Dolt branch merge
			// (see post-merge nudge below). Nudging here would race with the
			// merge — refinery wakes up and queries main before the polecat's
			// Dolt branch (containing the MR bead) is merged.
		}

		// Write MR checkpoint for resume (gt-aufru)
		if mrID != "" && agentBeadID != "" {
			// Agent bead lives in town DB despite rig prefix — bypass routing.
			cpBd := beads.New(cwd).ForAgentBead()
			writeDoneCheckpoint(cpBd, agentBeadID, CheckpointMRCreated, mrID)
		}

	afterMR:
		fmt.Printf("  Source: %s\n", branch)
		fmt.Printf("  Target: %s\n", target)
		fmt.Printf("  Issue: %s\n", issueID)
		if worker != "" {
			fmt.Printf("  Worker: %s\n", worker)
		}
		fmt.Printf("  Priority: P%d\n", priority)
		fmt.Println()
		fmt.Printf("%s\n", style.Dim.Render("The Refinery will process your merge request."))
	} else {
		// For ESCALATED or DEFERRED, just print status
		fmt.Printf("%s Signaling %s\n", style.Bold.Render("→"), exitType)
		if issueID != "" {
			fmt.Printf("  Issue: %s\n", issueID)
		}
		fmt.Printf("  Branch: %s\n", branch)
	}

notifyWitness:
	// Nudge refinery — MR bead is already on main (transaction-based shared main).
	if shouldNudgeRefinery(exitType, mrID) {
		nudgeRefinery(rigName, "MERGE_READY received - check inbox for pending work",
			"mrID="+mrID, "branch="+branch)
	}

	// Write completion metadata to agent bead for audit trail.
	// Self-managed completion (gt-1qlg): metadata is retained for anomaly
	// detection and crash recovery by witness patrol, but the witness no
	// longer processes routine completions from these fields.
	fmt.Printf("\nNotifying Witness...\n")
	if agentBeadID != "" {
		// Agent bead lives in town DB despite rig prefix — bypass routing.
		completionBd := beads.New(cwd).ForAgentBead()
		meta := &beads.CompletionMetadata{
			ExitType:       exitType,
			MRID:           mrID,
			Branch:         branch,
			HookBead:       issueID,
			MRFailed:       mrFailed,
			PushFailed:     pushFailed,
			CompletionTime: time.Now().UTC().Format(time.RFC3339),
		}
		if err := completionBd.UpdateAgentCompletion(agentBeadID, meta); err != nil {
			style.PrintWarning("could not write completion metadata to agent bead: %v", err)
		}
	}

	// Write witness notification checkpoint for resume (gt-aufru)
	if agentBeadID != "" {
		// Agent bead lives in town DB despite rig prefix — bypass routing.
		cpBd := beads.New(cwd).ForAgentBead()
		writeDoneCheckpoint(cpBd, agentBeadID, CheckpointWitnessNotified, "ok")
	}

	// Log done event (townlog and activity feed)
	if err := LogDone(townRoot, sender, issueID); err != nil {
		style.PrintWarning("could not log done event: %v", err)
	}
	if err := events.LogFeed(events.TypeDone, sender, events.DonePayload(issueID, branch)); err != nil {
		style.PrintWarning("could not log feed event: %v", err)
	}

	// Update agent bead state (ZFC: self-report completion)
	updateAgentStateOnDone(cwd, townRoot, exitType, issueID, pushFailed, mrFailed)

	// Nudge witness only after hook/cleanup state is updated. Otherwise witness can
	// evaluate slot availability against stale hook_bead or cleanup_status and emit
	// false SLOT_BLOCKED/SLOT_OPEN signals.
	nudgeWitness(rigName, fmt.Sprintf("POLECAT_DONE %s exit=%s", polecatName, exitType))
	fmt.Printf("%s Witness notified of %s (via nudge)\n", style.Bold.Render("✓"), exitType)

	// Persistent polecat model (gt-hdf8): polecats transition to IDLE after completion.
	// Session stays alive, sandbox preserved, worktree synced to main for reuse.
	// "done means idle" - not "done means dead".
	isPolecat := false
	if roleInfo, err := GetRoleWithContext(cwd, townRoot); err == nil && roleInfo.Role == RolePolecat {
		isPolecat = true

		fmt.Printf("%s Sandbox preserved for reuse (persistent polecat)\n", style.Bold.Render("✓"))

		if pushFailed || mrFailed {
			fmt.Printf("%s Work needs recovery (push or MR failed) — session preserved\n", style.Bold.Render("⚠"))
		}

		// Sync worktree to main so the polecat is ready for new assignments.
		// Phase 3 of persistent-polecat-pool: DONE→IDLE syncs to main and deletes old branch.
		// Non-fatal: if sync fails, the polecat is still IDLE and the Witness
		// or next gt sling can handle the branch state.
		//
		// GUARD (gt-pvx): Refuse to sync if uncommitted changes remain.
		// If the auto-commit safety net above failed (git add/commit error),
		// switching branches would discard the work. Better to leave the worktree
		// dirty on the feature branch so work can be recovered.
		syncSafe := true
		if cwdAvailable {
			if ws, wsErr := g.CheckUncommittedWork(); wsErr != nil {
				syncSafe = false
				style.PrintWarning("could not inspect worktree before idle sync: %v — skipping sync to preserve work", wsErr)
			} else if ws.HasUncommittedChanges && !ws.CleanExcludingRuntime() {
				syncSafe = false
				style.PrintWarning("uncommitted changes still present — skipping worktree sync to preserve work")
				fmt.Printf("  Files: %s\n", ws.String())
			}
		}
		if exitType == ExitCompleted && issueID != "" && convoyInfo == nil {
			// Use the pr-mode-aware resolver (G22, matches the call sites above)
			// so this idle-sync path also applies the direct/local→mr override
			// under rig pr-mode, rather than the bare getConvoyInfo* lookups
			// upstream added here. (augment review, PR #105)
			convoyInfo = resolveConvoyInfoForIssue(issueID, cwd, townRoot, rigName)
		}
		mergeStrategy := ""
		if convoyInfo != nil {
			mergeStrategy = convoyInfo.MergeStrategy
		}
		if cwdAvailable && shouldSyncIdlePolecatWorktree(exitType, mergeStrategy, pushFailed, mrFailed, syncSafe) {
			// Remember the old branch so we can delete it after switching
			oldBranch := branch

			fmt.Printf("%s Syncing worktree to %s...\n", style.Bold.Render("→"), defaultBranch)
			syncRef := "origin/" + defaultBranch
			if err := g.Fetch("origin"); err != nil {
				style.PrintWarning("could not fetch origin before idle sync: %v (using local refs)", err)
			}
			if err := g.CheckoutDetach(syncRef); err != nil {
				if fallbackErr := g.CheckoutDetach(defaultBranch); fallbackErr != nil {
					style.PrintWarning("could not detach checkout %s: %v; fallback %s also failed: %v (worktree stays on feature branch)", syncRef, err, defaultBranch, fallbackErr)
				} else {
					fmt.Printf("%s Worktree synced to %s (detached fallback)\n", style.Bold.Render("✓"), defaultBranch)
				}
			} else {
				fmt.Printf("%s Worktree synced to %s (detached)\n", style.Bold.Render("✓"), syncRef)
			}

			// Delete the old polecat branch (non-fatal: cleanup only).
			// This prevents stale branch accumulation from persistent polecats.
			if oldBranch != "" && oldBranch != defaultBranch && oldBranch != "master" {
				if err := g.DeleteBranch(oldBranch, true); err != nil {
					style.PrintWarning("could not delete old branch %s: %v", oldBranch, err)
				} else {
					fmt.Printf("%s Deleted old branch %s\n", style.Bold.Render("✓"), oldBranch)
				}
			}

			// The published branch on origin is now the record of a remote
			// polecat's work; drop the host's copy of it (see releaseRemoteWork).
			if err := work.releaseRemoteWork(g); err != nil {
				style.PrintWarning("kept %s: %v", work.srcRef, err)
			}
		}

		fmt.Printf("%s Polecat transitioned to IDLE — ready for new work\n", style.Bold.Render("✓"))
	}

	fmt.Println()
	if !isPolecat {
		fmt.Printf("%s Session exiting\n", style.Bold.Render("→"))
		fmt.Printf("  Witness will handle cleanup.\n")
	}

	// Self-terminate AFTER all cleanup is complete (opt-in via config).
	// When enabled, polecats kill their session after gt done finishes
	// instead of transitioning to IDLE. This gives fresh context windows
	// per task, reduces token waste, and eliminates stale state bugs.
	// Must be the LAST thing gt done does — everything above must complete first.
	if isPolecat {
		daemonCfg := config.LoadOperationalConfig(townRoot).GetDaemonConfig()
		if daemonCfg.PolecatSelfTerminate != nil && *daemonCfg.PolecatSelfTerminate {
			fmt.Printf("%s Self-terminating session (polecat_self_terminate=true)\n", style.Bold.Render("✓"))
			sessionName := session.PolecatSessionName(session.PrefixFor(rigName), polecatName)
			go func() {
				time.Sleep(3 * time.Second)
				t := tmux.NewTmux()
				_ = t.KillSessionWithProcesses(sessionName)
			}()
		}
	}

	return nil
}

// pushSubmoduleChanges detects submodules modified between origin/defaultBranch
// and HEAD, and pushes each submodule's new commit to its remote before the
// parent repo push. This prevents the parent's submodule pointer from
// referencing commits that don't exist on the submodule's remote (gt-dzs).
func pushSubmoduleChanges(g *git.Git, defaultBranch string) {
	subChanges, err := g.SubmoduleChanges("origin/"+defaultBranch, "HEAD")
	if err != nil {
		// Non-fatal: repos without submodules return nil, nil.
		// Only warn if the error is real (not just "no submodules").
		style.PrintWarning("could not detect submodule changes: %v", err)
		return
	}
	for _, sc := range subChanges {
		if sc.NewSHA == "" {
			continue // Submodule removed, nothing to push
		}
		shortSHA := sc.NewSHA
		if len(shortSHA) > 8 {
			shortSHA = shortSHA[:8]
		}
		fmt.Printf("Pushing submodule %s (%s)...\n", sc.Path, shortSHA)
		if subPushErr := g.PushSubmoduleCommit(sc.Path, sc.NewSHA, "origin"); subPushErr != nil {
			style.PrintWarning("submodule push failed for %s: %v (parent push may fail)", sc.Path, subPushErr)
		} else {
			fmt.Printf("%s Submodule %s pushed\n", style.Bold.Render("✓"), sc.Path)
		}
	}
}

func forceCloseIssueWithRetry(closeFn func(string, ...string) error, issueID, reason, successFormat string) error {
	return forceCloseIssueWithRetrySleep(closeFn, issueID, reason, successFormat, time.Sleep)
}

func forceCloseIssueWithRetrySleep(closeFn func(string, ...string) error, issueID, reason, successFormat string, sleep func(time.Duration)) error {
	var closeErr error
	for attempt := 1; attempt <= 3; attempt++ {
		closeErr = closeFn(reason, issueID)
		if closeErr == nil {
			fmt.Printf("%s "+successFormat+"\n", style.Bold.Render("✓"), issueID)
			return nil
		}
		if attempt < 3 {
			style.PrintWarning("close attempt %d/3 failed: %v (retrying in %ds)", attempt, closeErr, attempt*2)
			sleep(time.Duration(attempt*2) * time.Second)
		}
	}
	return closeErr
}

func notifyDoneCloseSkipped(townRoot, rigName, sender, issueID, reason string) {
	if townRoot == "" || rigName == "" || issueID == "" {
		return
	}
	if sender == "" {
		sender = fmt.Sprintf("%s/polecat", rigName)
	}

	router := mail.NewRouter(townRoot)
	defer router.WaitPendingNotifications()
	msg := &mail.Message{
		To:      fmt.Sprintf("%s/witness", rigName),
		From:    sender,
		Subject: fmt.Sprintf("DONE_CLOSE_SKIPPED: %s", issueID),
		Body: fmt.Sprintf("gt done skipped closing %s.\n\nReason: %s\n\nThe bead remains open for witness/mayor review.",
			issueID, reason),
	}
	if err := router.Send(msg); err != nil {
		style.PrintWarning("could not notify witness about skipped close: %v", err)
	} else {
		fmt.Printf("%s Witness notified: DONE_CLOSE_SKIPPED\n", style.Bold.Render("✓"))
	}
}

func noteVerifiedPushFailure(cwd, issueID, branch, commit string, verifyErr error) {
	if issueID == "" || cwd == "" {
		return
	}
	bd := beads.New(cwd)
	inProgress := "in_progress"
	_ = bd.Update(issueID, beads.UpdateOptions{Status: &inProgress})
	msg := fmt.Sprintf("verified_push_failed: commit %s not verified on origin/%s: %v", commit, branch, verifyErr)
	_, _ = bd.Run("comments", "add", issueID, msg)
}

func noteVerifiedPushSkipped(cwd, issueID, branch, commit, reason string) {
	if issueID == "" || cwd == "" {
		return
	}
	msg := fmt.Sprintf("verified_push_skipped: commit %s branch origin/%s reason=%s", commit, branch, reason)
	_, _ = beads.New(cwd).Run("comments", "add", issueID, msg)
}

func verifyPushedCommitWithBareFallback(g *git.Git, townRoot, rigName, branch, commit string) error {
	verifyErr := g.VerifyPushedCommit("origin", branch, commit)
	if verifyErr == nil {
		return nil
	}

	bareRepoPath := filepath.Join(townRoot, rigName, ".repo.git")
	if _, statErr := os.Stat(bareRepoPath); statErr != nil {
		return verifyErr
	}
	bareGit := git.NewGitWithDir(bareRepoPath, "")
	tip, tipErr := bareGit.Rev("refs/heads/" + branch)
	if tipErr == nil && strings.TrimSpace(tip) == strings.TrimSpace(commit) {
		return nil
	}
	return verifyErr
}

// shouldNudgeRefinery reports whether a gt done invocation may wake the
// refinery. Only COMPLETED exits create an MR bead; DEFERRED and ESCALATED
// exits (polecats finishing operational tasks with no code changes) must
// never emit MQ_SUBMIT, or the refinery wakes from backoff to find an empty
// merge queue (gh#3885). The exitType check is defensive: it holds the
// invariant even if a future code path populates mrID outside COMPLETED.
func shouldNudgeRefinery(exitType, mrID string) bool {
	return exitType == ExitCompleted && mrID != ""
}

// setDoneIntentLabel writes a done-intent:<type>:<unix-ts> label on the agent bead
// EARLY in gt done, before push/MR. This allows the Witness to detect polecats that
// crashed mid-gt-done: if the session is dead but done-intent exists, the polecat was
// trying to exit and should be auto-nuked.
//
// Follows the existing idle:N / backoff-until:TIMESTAMP label pattern.
// Non-fatal: if this fails, gt done continues without the safety net.
func setDoneIntentLabel(bd *beads.Beads, agentBeadID, exitType string) {
	if agentBeadID == "" {
		return
	}
	label := fmt.Sprintf("done-intent:%s:%d", exitType, time.Now().Unix())
	if err := bd.Update(agentBeadID, beads.UpdateOptions{
		AddLabels: []string{label},
	}); err != nil {
		// Non-fatal: warn but continue
		fmt.Fprintf(os.Stderr, "Warning: couldn't set done-intent label on %s: %v\n", agentBeadID, err)
	}
}

// clearDoneIntentLabel removes any done-intent:* label from the agent bead.
// Called at the end of updateAgentStateOnDone on clean exit.
// Uses read-modify-write pattern (same as clearAgentBackoffUntil).
func clearDoneIntentLabel(bd *beads.Beads, agentBeadID string) {
	if agentBeadID == "" {
		return
	}
	issue, err := bd.Show(agentBeadID)
	if err != nil {
		return // Agent bead gone, nothing to clear
	}

	var toRemove []string
	for _, label := range issue.Labels {
		if strings.HasPrefix(label, "done-intent:") {
			toRemove = append(toRemove, label)
		}
	}
	if len(toRemove) == 0 {
		return // No done-intent label to clear
	}

	if err := bd.Update(agentBeadID, beads.UpdateOptions{
		RemoveLabels: toRemove,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: couldn't clear done-intent label on %s: %v\n", agentBeadID, err)
	}
}

// clearDoneIntentOnHardFail reverses the early-exit markers when gt done aborts
// with a hard error before reaching notifyWitness/updateAgentStateOnDone (gt-5u4).
//
// gt done writes a done-intent:* label and a HeartbeatExiting heartbeat EARLY
// (before push/MR) to tell the witness the session is exiting cleanly. The MR
// hard-fail returns bypass updateAgentStateOnDone, which is where those markers
// are normally cleared. Left in place, they make a still-alive, failed session
// look like one stuck mid-exit — and the witness may spuriously restart it (or
// leave it wedged as "exiting"). Reset the heartbeat to "working" so the failure
// reads as an active session needing recovery (fix the error, re-run gt done),
// not a stuck exit. Best-effort: every step is non-fatal, mirroring the early
// writers and clearDoneIntentLabel.
func clearDoneIntentOnHardFail(cwd, townRoot, agentBeadID, issueID string) {
	if agentBeadID != "" && cwd != "" {
		// Agent beads live in the town DB despite rig prefix — bypass routing.
		clearDoneIntentLabel(beads.New(cwd).ForAgentBead(), agentBeadID)
	}
	if sessionName := os.Getenv("GT_SESSION"); sessionName != "" && townRoot != "" {
		polecat.TouchSessionHeartbeatWithState(townRoot, sessionName, polecat.HeartbeatWorking, "gt done aborted: MR creation failed", issueID)
	}
}

// MR-creation hard-fail errors (gt-5u4). Extracted as constructors so that the
// production error path and its tests share one source of truth — tests assert
// against the exact values returned by runDone instead of re-encoding the strings.
// All three describe the same condition: the branch was pushed but no usable
// merge slot exists, so the refinery will not pick the work up and the invoking
// command must be re-run after fixing the underlying cause. errMREmptyID and
// errMRReadbackFailed are shared with gt mq submit, so they take the invoking
// command as retryCmd rather than hardcoding "gt done".

// errMRCreateFailed is returned when bd.Create() of the MR bead errors.
func errMRCreateFailed(branch string, cause error) error {
	return fmt.Errorf("failed to create MR bead — branch %s was pushed but no merge slot exists; "+
		"refinery will not pick this up. fix the underlying error and re-run gt done. "+
		"underlying error: %w", branch, cause)
}

// errMREmptyID is returned when bd.Create() succeeds but yields an empty MR ID
// (observed in ephemeral/wisp mode) — there is no slot the refinery can act on.
// retryCmd names the invoking command ("gt done", "gt mq submit") so the
// recovery line tells the operator to re-run what they actually ran.
func errMREmptyID(branch, retryCmd string) error {
	return fmt.Errorf("MR bead creation returned an empty ID — branch %s was pushed but no merge slot exists; "+
		"refinery will not pick this up. re-run %s to retry MR creation", branch, retryCmd)
}

// errMRReadbackFailed is returned when the MR bead is created but the verifying
// read-back fails (GH#1945) — the slot is unconfirmed and may not have persisted.
// retryCmd names the invoking command, as in errMREmptyID.
func errMRReadbackFailed(branch, mrID string, cause error, retryCmd string) error {
	if cause == nil {
		cause = fmt.Errorf("read-back returned no bead")
	}
	return fmt.Errorf("MR bead %s created but verification read-back failed — branch %s was pushed but the merge slot is unconfirmed; "+
		"refinery may not pick this up. re-run %s to retry. underlying error: %w", mrID, branch, retryCmd, cause)
}

// DoneCheckpoint represents a checkpoint stage in the gt done flow (gt-aufru).
// Checkpoints are stored as labels on the agent bead, enabling resume after
// process interruption (context exhaustion, SIGTERM, etc.).
type DoneCheckpoint string

const (
	CheckpointPushed          DoneCheckpoint = "pushed"
	CheckpointMRCreated       DoneCheckpoint = "mr-created"
	CheckpointWitnessNotified DoneCheckpoint = "witness-notified"
)

// writeDoneCheckpoint writes a checkpoint label on the agent bead.
// Format: done-cp:<stage>:<value>:<unix-ts>
// Non-fatal: if this fails, gt done continues without the checkpoint.
func writeDoneCheckpoint(bd *beads.Beads, agentBeadID string, cp DoneCheckpoint, value string) {
	if agentBeadID == "" {
		return
	}
	label := fmt.Sprintf("done-cp:%s:%s:%d", cp, value, time.Now().Unix())
	if err := bd.Update(agentBeadID, beads.UpdateOptions{
		AddLabels: []string{label},
	}); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: couldn't write checkpoint %s on %s: %v\n", cp, agentBeadID, err)
	}
}

// readDoneCheckpoints reads all done-cp:* labels from the agent bead.
// Returns a map of checkpoint stage -> value. Empty map if none found.
func readDoneCheckpoints(bd *beads.Beads, agentBeadID string) map[DoneCheckpoint]string {
	checkpoints := make(map[DoneCheckpoint]string)
	if agentBeadID == "" {
		return checkpoints
	}
	issue, err := bd.Show(agentBeadID)
	if err != nil {
		return checkpoints
	}
	for _, label := range issue.Labels {
		if strings.HasPrefix(label, "done-cp:") {
			// Format: done-cp:<stage>:<value>:<ts>
			parts := strings.SplitN(label, ":", 4)
			if len(parts) >= 3 {
				stage := DoneCheckpoint(parts[1])
				value := parts[2]
				checkpoints[stage] = value
			}
		}
	}
	return checkpoints
}

// clearDoneCheckpoints removes all done-cp:* labels from the agent bead.
// Called on clean exit to prevent stale checkpoints from interfering with future runs.
func clearDoneCheckpoints(bd *beads.Beads, agentBeadID string) {
	if agentBeadID == "" {
		return
	}
	issue, err := bd.Show(agentBeadID)
	if err != nil {
		return
	}
	var toRemove []string
	for _, label := range issue.Labels {
		if strings.HasPrefix(label, "done-cp:") {
			toRemove = append(toRemove, label)
		}
	}
	if len(toRemove) == 0 {
		return
	}
	if err := bd.Update(agentBeadID, beads.UpdateOptions{
		RemoveLabels: toRemove,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: couldn't clear done checkpoints on %s: %v\n", agentBeadID, err)
	}
}

// shouldCloseHookedBead reports whether gt done's completion path should
// close the hooked bead. Never true when the push or MR creation did not
// succeed (gt-35un/gt-xitk MAYOR DESIGN RULING, acceptance item 3): closing
// the source bead when nothing actually landed in the merge queue leaves no
// trace that the work still needs to be resubmitted — evidence 2026-09-27,
// hga-x93f pushed but no MR yet the bead was closed anyway.
func shouldCloseHookedBead(exitType string, isWorkflowStep, pushFailed, mrFailed bool) bool {
	if pushFailed || mrFailed {
		return false
	}
	return exitType != ExitDeferred || isWorkflowStep
}

// shouldForceCloseNoMerge reports whether the no-merge completion path
// (merge_strategy=pr, PR created/reused, no refinery handoff) may
// force-close the work bead. mrFailed means the PR/MR handoff didn't
// verifiably land, so the bead must stay open for dispatcher intervention
// instead of closing here and hiding the failure before
// updateAgentStateOnDone's own mrFailed check ever runs (PR #253 review).
func shouldForceCloseNoMerge(mrFailed bool) bool {
	return !mrFailed
}

// updateAgentStateOnDone closes the hooked work bead and reports cleanup status.
// Uses issueID directly to find the hooked bead instead of reading the agent bead's
// hook_bead slot (hq-l6mm5: direct bead tracking).
//
// Per gt-zecmc: observable states ("done", "idle") removed - use tmux to discover.
// Non-observable states ("stuck", "awaiting-gate") are still set since they represent
// intentional agent decisions that can't be observed from tmux.
//
// Also self-reports cleanup_status for ZFC compliance (#10).
//
// BUG FIX (hq-3xaxy): This function must be resilient to working directory deletion.
// If the polecat's worktree is deleted before gt done finishes, we use env vars as fallback.
// All errors are warnings, not failures - gt done must complete even if bead ops fail.
func updateAgentStateOnDone(cwd, townRoot, exitType, issueID string, pushFailed, mrFailed bool) {
	// Get role context - try multiple sources for resilience
	roleInfo, err := GetRoleWithContext(cwd, townRoot)
	if err != nil {
		// Fallback: try to construct role info from environment variables
		// This handles the case where cwd is deleted but env vars are set
		envRole := os.Getenv("GT_ROLE")
		envRig := os.Getenv("GT_RIG")
		envPolecat := os.Getenv("GT_POLECAT")

		if envRole == "" || envRig == "" {
			// Can't determine role, skip agent state update
			style.PrintWarning("could not determine role for agent state update (env: GT_ROLE=%q, GT_RIG=%q)", envRole, envRig)
			return
		}

		// Parse role string to get Role type
		parsedRole, _, _ := parseRoleString(envRole)

		roleInfo = RoleInfo{
			Role:     parsedRole,
			Rig:      envRig,
			Polecat:  envPolecat,
			TownRoot: townRoot,
			WorkDir:  cwd,
			Source:   "env-fallback",
		}
	}

	ctx := RoleContext{
		Role:     roleInfo.Role,
		Rig:      roleInfo.Rig,
		Polecat:  roleInfo.Polecat,
		TownRoot: townRoot,
		WorkDir:  cwd,
	}

	agentBeadID := getAgentBeadID(ctx)
	if agentBeadID == "" {
		style.PrintWarning("no agent bead ID found for %s/%s, skipping agent state update", ctx.Rig, ctx.Polecat)
		return
	}

	// Use rig path for bd commands.
	// IMPORTANT: Use the rig's directory (not polecat worktree) so bd commands
	// work even if the polecat worktree is deleted.
	var beadsPath string
	switch ctx.Role {
	case RoleMayor, RoleAssistant, RoleDeacon:
		beadsPath = townRoot
	default:
		beadsPath = filepath.Join(townRoot, ctx.Rig)
	}
	bd := beads.New(beadsPath)
	// agentBd bypasses prefix routing — agent beads (gt:agent label) live in
	// the town DB regardless of their ID prefix, but the rig-prefix routing
	// would otherwise misroute them to the rig DB and silently fail with
	// "issue not found". See beads.ForAgentBead docstring for details.
	agentBd := bd.ForAgentBead()

	// Find the hooked bead to close. Use issueID directly instead of reading
	// agent bead's hook_bead slot (hq-l6mm5: direct bead tracking).
	hookedBeadID := issueID
	if hookedBeadID == "" {
		// Fallback: query for hooked beads assigned to this agent
		agentID := roleInfo.ActorString()
		if found := findHookedBeadForAgent(bd, agentID); found != "" {
			hookedBeadID = found
		}
	}

	// Workflow step beads (*-wfs-*) are ephemeral formula steps managed by the workflow
	// engine. For these, DEFERRED means "step complete, no code commits" not "work
	// paused for resumption". Close them on DEFERRED so the convoy can advance.
	isWorkflowStep := strings.Contains(hookedBeadID, "-wfs-")

	if hookedBeadID != "" && shouldCloseHookedBead(exitType, isWorkflowStep, pushFailed, mrFailed) {
		// BUG FIX (gt-pftz): Close hooked bead unless already terminal (closed/tombstone).
		// Previously checked hookedBead.Status == StatusHooked, but polecats update
		// their work bead to in_progress during work. The exact-match check caused
		// gt done to skip closing the bead, leaving it as unassigned open work after
		// the hook was cleared — triggering infinite dispatch loops.
		//
		// DEFERRED exits preserve the bead: work is paused, not done. The bead
		// stays open/in_progress so it can be resumed on the next session.
		// Exception: workflow step beads (*-wfs-*) are always closed — see above.
		if hookedBead, err := bd.Show(hookedBeadID); err == nil && !beads.IssueStatus(hookedBead.Status).IsTerminal() {
			// Guard: never close a rig identity bead. Polecats dispatched with the
			// rig bead as their hook (via mol-polecat-work) must not close permanent
			// infrastructure. Skip close and fall through to idle state update.
			if beads.HasLabel(hookedBead, "gt:rig") {
				fmt.Fprintf(os.Stderr, "Note: hooked bead %s is a rig identity bead (gt:rig) — skipping close\n", hookedBeadID)
				goto doneStateUpdate
			}

			// BUG FIX: Close attached molecule (wisp) BEFORE closing hooked bead.
			// When using formula-on-bead (gt sling formula --on bead), the base bead
			// has attached_molecule pointing to the wisp. Without this fix, gt done
			// only closed the hooked bead, leaving the wisp orphaned.
			// Order matters: wisp closes -> unblocks base bead -> base bead closes.
			attachment := beads.ParseAttachmentFields(hookedBead)
			if attachment != nil && attachment.AttachedMolecule != "" {
				// Close molecule step descendants before closing the wisp root.
				// bd close doesn't cascade — without this, open/in_progress steps
				// from the molecule stay stuck forever after gt done completes.
				// Order: step children -> wisp root -> base bead.
				if n := closeDescendants(bd, attachment.AttachedMolecule); n > 0 {
					fmt.Fprintf(os.Stderr, "Closed %d molecule step(s) for %s\n", n, attachment.AttachedMolecule)
				}

				// Close the wisp root with --force and audit reason.
				// ForceCloseWithReason handles any status (hooked, open, in_progress)
				// and records the reason + session for attribution.
				// Same pattern as gt mol burn/squash (#1879).
				if closeErr := bd.ForceCloseWithReason("done", attachment.AttachedMolecule); closeErr != nil {
					if !errors.Is(closeErr, beads.ErrNotFound) {
						fmt.Fprintf(os.Stderr, "Warning: couldn't close attached molecule %s: %v\n", attachment.AttachedMolecule, closeErr)
						// Don't try to close hookedBeadID - it may still be blocked.
						// But DO clear hooks and update agent state (goto doneStateUpdate)
						// so the polecat isn't stuck in 'working' state (za-o9e).
						goto doneStateUpdate
					}
					// Not found = already burned/deleted by another path, continue
				}
			}

			// Acceptance criteria gate: skip close if criteria are unchecked.
			if unchecked := beads.HasUncheckedCriteria(hookedBead); unchecked > 0 {
				style.PrintWarning("hooked bead %s has %d unchecked acceptance criteria — skipping close", hookedBeadID, unchecked)
				fmt.Fprintf(os.Stderr, "  The bead will remain open for witness/mayor review.\n")
			} else if err := bd.Close(hookedBeadID); err != nil {
				// Non-fatal: warn but continue
				fmt.Fprintf(os.Stderr, "Warning: couldn't close hooked bead %s: %v\n", hookedBeadID, err)
			}
		}
	}

doneStateUpdate:
	// Clear hook_bead on the agent bead (gt-qbh). The hq-l6mm5 refactor made
	// SetHookBead/ClearHookBead no-ops, but the witness still reads the
	// hook_bead field from the agent bead snapshot. If the hooked bead is a
	// wisp that gets reaped, the witness can't verify it was closed and flags
	// the polecat as a zombie. Clearing hook_bead prevents this false positive.
	emptyHook := ""
	if err := agentBd.UpdateAgentDescriptionFields(agentBeadID, beads.AgentFieldUpdates{HookBead: &emptyHook}); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: couldn't clear hook_bead on %s: %v\n", agentBeadID, err)
	}

	// Purge closed ephemeral beads (wisps) accumulated during this and prior sessions.
	// Without this, closed wisps from mol-polecat-work steps, mol-witness-patrol cycles,
	// etc. accumulate across sessions and pollute bd ready/list output (hq-6161m).
	// Best-effort: failures are non-fatal since the work is already done.
	purgeClosedEphemeralBeads(bd)

	// Self-managed completion (gt-1qlg, polecat-self-managed-completion.md Phase 2):
	// Polecat sets agent_state=idle directly, skipping the intermediate "done" state.
	// The witness is no longer in the critical path for routine completions.
	// Completion metadata (exit_type, MR ID, branch) remains on the agent bead
	// for audit purposes and anomaly detection by witness patrol.
	// Exception: ESCALATED exits use "stuck" — the polecat needs help.
	doneState := "idle"
	if exitType == ExitEscalated {
		doneState = "stuck"
	}
	// Use UpdateAgentState to sync both column and description (gt-ulom).
	if err := agentBd.UpdateAgentState(agentBeadID, doneState); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: couldn't set agent %s to %s: %v\n", agentBeadID, doneState, err)
	}

	// ZFC #10: Self-report cleanup status
	// Agent observes git state and passes cleanup status via --cleanup-status flag
	if doneCleanupStatus != "" {
		cleanupStatus := parseCleanupStatus(doneCleanupStatus)
		if cleanupStatus != polecat.CleanupUnknown {
			if err := agentBd.UpdateAgentCleanupStatus(agentBeadID, string(cleanupStatus)); err != nil {
				// Non-fatal: don't return — done-intent labels still need clearing (za-o9e)
				fmt.Fprintf(os.Stderr, "Warning: couldn't update agent %s cleanup status: %v\n", agentBeadID, err)
			}
		}
	}

	// Clear done-intent label and checkpoints on clean exit — gt done completed
	// successfully. If we don't reach here (crash/stuck), the Witness uses the
	// lingering labels to detect the zombie and resume from checkpoints.
	clearDoneIntentLabel(agentBd, agentBeadID)
	clearDoneCheckpoints(agentBd, agentBeadID)
}

// ensureAgentBeadExists recreates a missing agent bead so done-intent labels,
// checkpoints, and active_mr writes don't silently fail (hq-xu4p). Only
// rig-level agents are handled — town agents (mayor/deacon) are owned by
// gt doctor. Best-effort: failures are warned, never fatal.
func ensureAgentBeadExists(bd *beads.Beads, id string, ctx RoleContext) {
	if id == "" {
		return
	}
	if issue, err := bd.Show(id); err == nil && issue != nil && issue.Status != string(beads.StatusClosed) {
		return // exists and is active
	}

	fields := &beads.AgentFields{Rig: ctx.Rig, AgentState: "idle"}
	var title string
	switch ctx.Role {
	case RolePolecat:
		fields.RoleType = "polecat"
		title = fmt.Sprintf("Polecat worker %s in %s - autonomous worker with persistent identity.", ctx.Polecat, ctx.Rig)
	case RoleWitness:
		fields.RoleType = "witness"
		title = fmt.Sprintf("Witness for %s - monitors polecat health and progress.", ctx.Rig)
	case RoleRefinery:
		fields.RoleType = "refinery"
		title = fmt.Sprintf("Refinery for %s - processes merge queue.", ctx.Rig)
	default:
		return
	}

	if _, err := bd.CreateOrReopenAgentBead(id, title, fields); err != nil {
		style.PrintWarning("agent bead %s missing and recreate failed: %v", id, err)
	} else {
		fmt.Printf("%s Recreated/reopened missing agent bead: %s\n", style.Bold.Render("✓"), id)
	}
}

// isStaleBranchIssue reports whether a branch-derived issue id should be
// overridden by the agent's hooked bead (hq-l0fj stale-branch guard).
// True when both ids exist, they differ, and the branch id is not a subtask
// of the hooked bead (e.g. branch gt-abc.1 under hooked gt-abc is fine).
func isStaleBranchIssue(branchIssue, hookedIssue string) bool {
	if branchIssue == "" || hookedIssue == "" {
		return false
	}
	return branchIssue != hookedIssue && !strings.HasPrefix(branchIssue, hookedIssue+".")
}

// selectAssignedIssue returns the one authoritative assignment to use for
// done attribution. Ambiguous assignment state is deliberately not guessed.
func selectAssignedIssue(branchIssue string, assigned []string) (string, bool) {
	unique := make(map[string]bool, len(assigned))
	for _, id := range assigned {
		if id != "" {
			unique[id] = true
		}
	}
	ids := make([]string, 0, len(unique))
	for id := range unique {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	if len(ids) == 0 {
		return "", false
	}
	if branchIssue != "" {
		for _, id := range ids {
			if branchIssue == id || strings.HasPrefix(branchIssue, id+".") {
				return "", false
			}
		}
	}
	if len(ids) > 1 {
		return "", true
	}
	return ids[0], false
}

// findAssignedBeadsForAgent queries the same assignment locations as gt hook:
// the current rig, the target rig for rig agents, then town beads. The assigned
// work bead is authoritative; agent-bead hook slots are intentionally ignored.
func findAssignedBeadsForAgent(workDir, agentID string) []string {
	if agentID == "" {
		return nil
	}

	assigned := assignedIssueIDs(queryAssignedBeads(beads.New(workDir), agentID))
	if len(assigned) > 0 {
		return assigned
	}

	townRoot, err := findTownRoot()
	if err != nil || townRoot == "" {
		return nil
	}

	parts := strings.Split(agentID, "/")
	rigName := ""
	if len(parts) > 0 {
		rigName = parts[0]
	}
	if rigName != "" && rigName != "mayor" && rigName != "assistant" && rigName != "deacon" {
		rigWorkDir := filepath.Join(townRoot, rigName, "mayor", "rig")
		if rigWorkDir != workDir {
			assigned = assignedIssueIDs(queryAssignedBeads(beads.New(rigWorkDir), agentID))
			if len(assigned) > 0 {
				return assigned
			}
		}
	}

	townBeadsDir := filepath.Join(townRoot, ".beads")
	if _, err := os.Stat(townBeadsDir); err == nil {
		assigned = assignedIssueIDs(queryAssignedBeads(beads.New(townBeadsDir), agentID))
		if len(assigned) > 0 {
			return assigned
		}
	}
	if isTownLevelRole(agentID) {
		return assignedIssueIDs(scanAllRigsForHookedBeads(townRoot, agentID))
	}
	return nil
}

func queryAssignedBeads(bd *beads.Beads, agentID string) []*beads.Issue {
	hooked, err := bd.List(beads.ListOptions{
		Status:   beads.StatusHooked,
		Assignee: agentID,
		Priority: -1,
	})
	if err == nil && len(hooked) > 0 {
		return hooked
	}
	inProgress, err := bd.List(beads.ListOptions{
		Status:   "in_progress",
		Assignee: agentID,
		Priority: -1,
	})
	if err == nil {
		return inProgress
	}
	return nil
}

func assignedIssueIDs(assigned []*beads.Issue) []string {
	ids := make([]string, 0, len(assigned))
	for _, issue := range assigned {
		if issue != nil && issue.ID != "" {
			ids = append(ids, issue.ID)
		}
	}
	return ids
}

// findHookedBeadForAgent queries for the agent's current assignment bead.
// This is the authoritative source for what work a polecat is doing, since the
// work bead itself tracks status and assignee (hq-l6mm5).
//
// Both hooked AND in_progress are checked (hq-xa4z): polecats routinely claim
// their assignment with `bd update --status=in_progress` when starting work,
// which made a hooked-only lookup blind to the active assignment — the stale-
// branch guard and the hook fallback silently no-op'd (same class of bug as
// gt-pftz in the close path). Hooked wins over in_progress when both exist.
// Returns empty string if no assignment bead is found.
func findHookedBeadForAgent(bd *beads.Beads, agentID string) string {
	issueID, _ := selectAssignedIssue("", assignedIssueIDs(queryAssignedBeads(bd, agentID)))
	return issueID
}

// parseCleanupStatus converts a string flag value to a CleanupStatus.
// ZFC: Agent observes git state and passes the appropriate status.
// refuseUnverifiedPushRef returns a non-empty, operator-facing reason when
// ref (the fully-qualified local ref about to be published: the polecat branch,
// or a remote polecat's work ref) must not be pushed to origin: it carries a commit made with
// commit hooks bypassed (the durable Gastown-Unverified trailer — typically
// a secret scanner rejected it), or that state could not be checked. Every
// gt done push site consults this because the auto-save's own HooksFailed
// gate only fires when auto-save ran in the same invocation — an unverified
// commit left by an earlier cycle sits on a clean tree (PR #184 review).
func refuseUnverifiedPushRef(g *git.Git, ref string, protectedBranches []string) string {
	badSHA, err := git.HasUnverifiedCommitAt(g, "origin", ref, protectedBranches)
	if err != nil {
		return fmt.Sprintf("could not check the branch for unverified commits — refusing to push until it can be verified: %v", err)
	}
	if badSHA != "" {
		return fmt.Sprintf("commit %s was made with pre-commit hooks bypassed (Gastown-Unverified) and never verified — refusing to push it to origin. Resolve the hook failure, rewrite the marked commit so hooks re-run (e.g. `git commit --amend` / `git rebase -i`), then re-run gt done", badSHA[:8])
	}
	return ""
}

// refuseWIPCommitPush returns a non-empty, operator-facing reason when branch
// (the ref about to be pushed) carries a checkpoint auto-save (WIP) commit —
// one that was only ever meant to live on the preservation ref, never on a
// real branch. Defense in depth alongside AutoPreserveUncommittedWork's
// Ephemeral mode (the primary fix, which never puts such a commit on the
// branch): this catches one that got there anyway, e.g. from a worktree that
// predates the Ephemeral fix.
func refuseWIPCommitPush(g *git.Git, branch string, protectedBranches []string) string {
	return refuseWIPCommitPushRef(g, "refs/heads/"+branch, protectedBranches)
}

// refuseWIPCommitPushRef is refuseWIPCommitPush for a fully-qualified ref, so
// the guard also covers a remote polecat's work ref.
func refuseWIPCommitPushRef(g *git.Git, ref string, protectedBranches []string) string {
	badSHA, err := git.HasWIPCommit(g, "origin", ref, checkpoint.WIPCommitPrefix, protectedBranches)
	if err != nil {
		return fmt.Sprintf("could not check the branch for checkpoint auto-save commits — refusing to push until it can be verified: %v", err)
	}
	if badSHA != "" {
		return fmt.Sprintf("commit %s is a checkpoint auto-save commit (%q) — refusing to push it to origin as part of the real branch. Drop just that commit non-interactively with `git rebase --onto %s^ %s` (or, if it is the branch tip, `git reset --soft HEAD~1` un-commits it and keeps its changes), then re-run gt done", badSHA[:8], checkpoint.WIPCommitPrefix, badSHA[:8], badSHA[:8])
	}
	return ""
}

// classifyUnsavedPaths splits the non-runtime uncommitted paths left behind
// by an auto-save that committed nothing into (a) genuinely new untracked
// files — never captured by the `git add -u` allowlist, worth telling the
// operator to commit themselves — and (b) paths the caller deliberately
// excluded (e.g. the polecat overlay CLAUDE.md), which must NOT be committed
// and must never be reported as "new untracked" (PR #184 review).
func classifyUnsavedPaths(workStatus *git.UncommittedWorkStatus, extraExclude []string) (newUntracked, excluded []string) {
	if workStatus == nil {
		return nil, nil
	}
	untracked := make(map[string]bool, len(workStatus.UntrackedFiles))
	for _, f := range workStatus.UntrackedFiles {
		untracked[f] = true
	}
	for _, f := range workStatus.NonRuntimePaths() {
		switch {
		case slices.Contains(extraExclude, f):
			excluded = append(excluded, f)
		case untracked[f]:
			newUntracked = append(newUntracked, f)
		}
	}
	return newUntracked, excluded
}

func parseCleanupStatus(s string) polecat.CleanupStatus {
	switch strings.ToLower(s) {
	case "clean":
		return polecat.CleanupClean
	case "uncommitted", "has_uncommitted":
		return polecat.CleanupUncommitted
	case "stash", "has_stash":
		return polecat.CleanupStash
	case "unpushed", "has_unpushed":
		return polecat.CleanupUnpushed
	default:
		return polecat.CleanupUnknown
	}
}

// isPolecatActor checks if a BD_ACTOR value represents a polecat.
// Polecat actors have format: rigname/polecats/polecatname
// Non-polecat actors have formats like: gastown/crew/name, rigname/witness, etc.
func isPolecatActor(actor string) bool {
	parts := strings.Split(actor, "/")
	return len(parts) >= 2 && parts[1] == "polecats"
}

// Git identity for the overlay cleanup commit. The cleanup is a tool action,
// not the polecat's work, so it must not be attributed to the polecat
// (git blame / provenance).
const (
	overlayCleanupAuthorName  = "Gas Town"
	overlayCleanupAuthorEmail = "gt@gastown.local"
)

// stripOverlayCLAUDEmd removes Gas Town overlay content from CLAUDE.md and
// CLAUDE.local.md before the branch is pushed. Polecats were committing the
// overlay (polecat lifecycle boilerplate like "Idle Polecat Heresy", "gt done"
// protocol, etc.) into actual repos, overwriting project-specific content.
//
// This runs after all commits but before push. If overlay files differ from
// the target branch, a cleanup commit sets them back to the target branch's
// version (or removes them when the target does not track them). A file the
// target branch already tracks is never deleted: that would be a change nobody
// authored for this task, riding into an unrelated MR.
//
// The cleanup commit contains only the overlay paths: anything else staged
// stays staged and uncommitted. Tracked overlay files are restored on disk from
// origin/<default> as well, so the worktree is not left dirty. The overlay is
// not regenerated after gt done, and if the push then fails the files stay
// stripped.
//
// Returns true if a cleanup commit was created.
func stripOverlayCLAUDEmd(g *git.Git, defaultBranch string) bool {
	originRef := "origin/" + defaultBranch

	// Check which files changed on this branch vs origin/main
	changedFiles, err := g.DiffNameOnly(originRef, "HEAD")
	if err != nil {
		// Can't determine diff — skip silently (push will still work)
		return false
	}

	var overlayPaths []string
	for _, f := range changedFiles {
		switch f {
		case "CLAUDE.md":
			// CLAUDE.md is a project file: only touch it when HEAD carries the overlay.
			if content, showErr := g.ShowFile("HEAD", "CLAUDE.md"); showErr == nil && strings.Contains(content, templates.PolecatLifecycleMarker) {
				overlayPaths = append(overlayPaths, f)
			}
		case "CLAUDE.local.md":
			// Always a runtime artifact.
			overlayPaths = append(overlayPaths, f)
		}
	}
	if len(overlayPaths) == 0 {
		return false
	}

	if commitErr := g.CommitPathsFromRef(originRef, overlayPaths, "chore: strip Gas Town overlay from CLAUDE files",
		overlayCleanupAuthorName, overlayCleanupAuthorEmail); commitErr != nil {
		style.PrintWarning("failed to create overlay cleanup commit: %v", commitErr)
		return false
	}

	fmt.Printf("%s Created cleanup commit stripping Gas Town overlay from %s\n",
		style.Bold.Render("✓"), strings.Join(overlayPaths, ", "))
	return true
}

// isReviewFixDispatch reports whether the bead's attachment fields mark it as
// a review-fix dispatch (slung with --review-pr against an existing PR).
// Review-fix completions are no_merge by contract — the PR branch already has
// an in-flight MR bead, and the regular merge path's same-branch/new-SHA
// supersede semantics would mint a duplicate MR on every completion (ha-z60).
func isReviewFixDispatch(fields *beads.AttachmentFields) bool {
	return fields != nil && fields.ReviewPR > 0
}

// noMergeCompletionTarget describes how the no_merge/review_pr path should
// complete: either create a fresh PR from the polecat's own branch, or reuse
// an already-open PR that a review-fix dispatch is targeting.
type noMergeCompletionTarget struct {
	createPR bool // create a new GitHub PR from the polecat's own branch
	reusePR  int  // > 0: an existing PR to complete against — no new PR, no new MR bead
}

// resolveNoMergeCompletion decides the no_merge/review_pr completion path.
//
// gt-y4gw / ha-z60: a review-fix dispatch (review_pr set) already has an open
// PR AND an MR bead tracking it via review_pr — the polecat force-pushed its
// fix straight to that PR's branch. `gt done` must complete against THAT PR
// rather than opening a fresh PR from the polecat's own worktree branch;
// doing so is exactly what produced the duplicate PRs in #200/#201 and
// #208/#219, because the polecat's local branch is not the PR's branch.
//
// mergeStrategyIsPR only matters for a plain (non-review-fix) no_merge bead:
// it decides whether the work stays on the pushed branch or gets a fresh PR.
func resolveNoMergeCompletion(fields *beads.AttachmentFields, mergeStrategyIsPR bool) (noMergeCompletionTarget, error) {
	if isReviewFixDispatch(fields) {
		if fields.ReviewPR <= 0 {
			// isReviewFixDispatch already requires ReviewPR > 0 — unreachable
			// in practice, but a silent fallback to createPR here is exactly
			// the bug this function exists to prevent, so fail loudly instead.
			return noMergeCompletionTarget{}, fmt.Errorf("review-fix dispatch detected but review_pr is not set")
		}
		return noMergeCompletionTarget{reusePR: fields.ReviewPR}, nil
	}
	return noMergeCompletionTarget{createPR: mergeStrategyIsPR}, nil
}

// reviewFixPRProbe is the GitHub lookups verifyReviewFixTarget needs, as
// function fields so tests can stub them.
type reviewFixPRProbe struct {
	findPRNumber func(branch string) (int, error)
	prHeadSHA    func(prNumber int) (string, error)
}

// verifyReviewFixTarget confirms the work gt done is about to report as
// "completed against PR #reusePR" is actually on that PR's head.
//
// A review-fix polecat may deliver its fix by fast-forwarding it onto the
// PR's branch from its own polecat/<name> branch. The PR is then not found
// by branch name (no PR has the polecat's branch as its head), yet the PR's
// head commit is the polecat's HEAD. So a missing or unreachable branch
// lookup falls back to comparing commit SHAs; only an open PR on the
// polecat's branch that is a DIFFERENT PR is a hard mismatch.
func verifyReviewFixTarget(branch, headSHA, reviewBranch string, reusePR int, probe reviewFixPRProbe) error {
	n, findErr := probe.findPRNumber(branch)
	if findErr == nil && n > 0 {
		if n != reusePR {
			return fmt.Errorf("review-fix bead targets PR #%d but branch %s is on PR #%d", reusePR, branch, n)
		}
		return nil
	}

	// No PR on this branch, or the lookup failed: does the PR's head equal
	// our HEAD? That is the delivered-straight-to-the-PR-branch case.
	prHead, shaErr := probe.prHeadSHA(reusePR)
	if shaErr == nil && headSHA != "" && strings.EqualFold(prHead, headSHA) {
		return nil
	}

	if findErr != nil {
		style.PrintWarning("could not verify branch %s is PR #%d via gh: %v", branch, reusePR, findErr)
		// gh is unusable: accept only when the branch is the one the
		// dispatch bead named, which needs no network.
		if reviewBranch != "" && reviewBranch == branch {
			return nil
		}
		return fmt.Errorf("could not verify branch %s is PR #%d's head (gh lookup failed and branch doesn't match the dispatch bead's review_branch %q) — refusing to report success against an unverified branch",
			branch, reusePR, reviewBranch)
	}
	if shaErr != nil {
		return fmt.Errorf("branch %s has no open PR and PR #%d's head could not be read to compare against HEAD %s: %w", branch, reusePR, headSHA, shaErr)
	}
	return fmt.Errorf("review-fix bead targets PR #%d but branch %s has no open PR and HEAD %s is not PR #%d's head (%s) — the fix was not delivered to the PR branch",
		reusePR, branch, headSHA, reusePR, prHead)
}

// reviewFixMRLookupResult is what gt done needs from FindMRForReviewPR's
// answer to complete a reused-PR (review-fix) run correctly.
type reviewFixMRLookupResult struct {
	mrID              string // set when a live MR bead tracks the reused PR
	refineryOwnsMerge bool   // true: leave the work bead open, don't force-close it
	mrFailed          bool   // true: lookup didn't confirm a live MR bead
	errMsg            string // doneErrors entry to record when mrFailed
}

// reviewFixMRStore is the slice of the beads API completeReviewFixMR reads
// through. It deliberately has no write method: see completeReviewFixMR.
type reviewFixMRStore interface {
	FindMRForReviewPR(prNumber int) (*beads.Issue, error)
}

// completeReviewFixMR looks up the MR bead tracking the reused PR and
// resolves the completion state from it. It never writes to the MR bead.
// In particular it leaves commit_sha alone: await-review detects a pushed fix
// by comparing the MR bead's commit_sha with the PR's live head, so
// advancing commit_sha here would make the two equal and the refinery would
// never re-request review. await-review writes the new value itself once it
// has dispatched the reviewer.
func completeReviewFixMR(store reviewFixMRStore, reusePR int, issueID, branch string) (reviewFixMRLookupResult, error) {
	mrIssue, findErr := store.FindMRForReviewPR(reusePR)
	return resolveReviewFixMRLookup(mrIssue, findErr, reusePR, issueID, branch)
}

// resolveReviewFixMRLookup turns FindMRForReviewPR's result into gt done's
// completion state for the reused-PR path.
//
// PR #221 round 2 findings: mrID must be populated from the found MR bead
// (not discarded) so shouldNudgeRefinery fires and CompletionMetadata.MRID
// is accurate — otherwise the refinery only learns the fix landed on its
// next patrol tick. And when issueID is itself that MR's source_issue
// (resolveReviewFixDispatchBead in refinery_pr_dispatch_review_fix.go
// returns state.SourceIssue whenever it's still open — the routine case,
// not an edge case), refineryOwnsMerge must be true so the caller leaves
// the work bead open instead of force-closing it out from under the live
// MR, which would strand the MR without its source_issue.
//
// Round 3: a lookup ERROR returns a non-nil error so gt done aborts and
// stays retryable. Ownership of the work bead is unknown on that branch —
// a Dolt lock timeout (the routine failure mode) must not fall through to
// the force-close path, which would strand a live MR's source_issue. Only
// a definitive "no live MR bead" (nil issue, nil error) proceeds with
// mrFailed so the orphaned PR is recorded.
func resolveReviewFixMRLookup(mrIssue *beads.Issue, findErr error, reusePR int, issueID, branch string) (reviewFixMRLookupResult, error) {
	if findErr != nil {
		return reviewFixMRLookupResult{}, fmt.Errorf(
			"could not verify an MR bead tracks reused PR #%d: %w\n"+
				"Retry 'gt done' — closing the work bead on an unverified lookup could strand the live MR for branch %s without its source_issue",
			reusePR, findErr, branch)
	}
	if mrIssue == nil {
		return reviewFixMRLookupResult{
			mrFailed: true,
			errMsg: fmt.Sprintf(
				"review-fix dispatch reused PR #%d but no live MR bead tracks it (review_pr=%d); refinery will not pick up branch %s — dispatcher intervention required",
				reusePR, reusePR, branch),
		}, nil
	}
	result := reviewFixMRLookupResult{mrID: mrIssue.ID}
	if fields := beads.ParseMRFields(mrIssue); fields != nil && fields.SourceIssue == issueID {
		result.refineryOwnsMerge = true
	}
	return result, nil
}

// handoffPRArgs bundles the parameters for handoffPRToRefinery so the
// call site stays readable inside the already-dense no-merge path in
// `gt done`.
type handoffPRArgs struct {
	branch            string
	target            string
	sourceIssueID     string
	rigName           string
	prNumber          int
	worker            string
	donePriority      int
	sourceIssueForPri *beads.Issue
}

// handoffPRToRefinery creates (or reuses) an MR bead carrying
// `review_pr: <N>` so the refinery picks up an already-open PR on
// its next queue-scan. Returns the MR bead ID and whether the refinery
// now owns the merge (true only when the bead is verifiably in place).
//
// Idempotent on retry: if an open MR bead already exists for the same
// branch, the existing one is reused rather than creating a duplicate.
// After creation, a read-back verifies the bead is queryable so we
// don't falsely claim the refinery owns merge when the write didn't
// persist (Dolt lock timeouts, corrupt state, etc. — mirrors the
// main MR-creation path's guard around ~line 1142).
//
// Lives in done.go alongside its caller because this is the only
// site that needs it. If a future path needs the same handoff,
// promote to a shared helper.
func handoffPRToRefinery(bd *beads.Beads, args handoffPRArgs) (string, bool) {
	// Idempotent on retry: reuse an existing open MR bead for this
	// branch instead of creating a duplicate. Mirrors the regular
	// MR-creation path's dedup (see ~line 1060).
	if existingMR, findErr := bd.FindMRForBranch(args.branch); findErr != nil {
		style.PrintWarning("could not check for existing MR bead: %v — proceeding with create (may duplicate on retry)", findErr)
	} else if existingMR != nil {
		fmt.Printf("%s MR bead %s already exists for branch %s (idempotent retry) — refinery still owns merge for PR #%d\n",
			style.Bold.Render("✓"), existingMR.ID, args.branch, args.prNumber)
		return existingMR.ID, true
	}

	mrDesc := fmt.Sprintf(
		"branch: %s\ntarget: %s\nsource_issue: %s\nrig: %s\nreview_pr: %d\nworker: %s\nmerge_strategy: pr",
		args.branch, args.target, args.sourceIssueID, args.rigName, args.prNumber, args.worker,
	)
	// Retry count / conflict tracking fields mirror the regular MR-bead
	// path (~line 1089) so the refinery treats this MR identically.
	mrDesc += "\nretry_count: 0\nlast_conflict_sha: null\nconflict_task_id: null"

	// Priority inheritance: prefer explicit --priority, fall back to
	// the source bead's priority, default to 2. Mirrors the main path
	// at ~line 1067.
	mrPriority := 2
	switch {
	case args.donePriority >= 0:
		mrPriority = args.donePriority
	case args.sourceIssueForPri != nil:
		mrPriority = args.sourceIssueForPri.Priority
	}

	mrIssue, mrCreateErr := bd.Create(beads.CreateOptions{
		Title:       fmt.Sprintf("Merge: %s", args.sourceIssueID),
		Labels:      []string{"gt:merge-request"},
		Priority:    mrPriority,
		Description: mrDesc,
		Ephemeral:   true,
		Rig:         args.rigName,
	})
	switch {
	case mrCreateErr != nil:
		style.PrintWarning("could not create MR bead for PR %d: %v — PR is open but refinery won't see it; dispatcher must intervene", args.prNumber, mrCreateErr)
		return "", false
	case mrIssue == nil || mrIssue.ID == "":
		style.PrintWarning("MR bead created with empty ID for PR %d — refinery may not pick up this PR", args.prNumber)
		return "", false
	}

	// Read-back verification: bd.Create can succeed locally but fail
	// to persist (Dolt lock timeout, corrupt state). Mirror the main
	// path's guard (~line 1142) so we don't claim the refinery owns
	// merge unless the bead is queryable.
	if verified, verifyErr := bd.Show(mrIssue.ID); verifyErr != nil || verified == nil {
		style.PrintWarning("MR bead %s created but verification read-back failed: %v — refinery may not pick up PR %d", mrIssue.ID, verifyErr, args.prNumber)
		return "", false
	}

	fmt.Printf("%s MR bead %s queued for PR #%d — refinery will run review+merge\n", style.Bold.Render("✓"), mrIssue.ID, args.prNumber)
	return mrIssue.ID, true
}

// parsePRNumberFromURL extracts the PR number from a GitHub PR URL of
// the shape `https://github.com/<owner>/<repo>/pull/<N>`. Anything
// trailing a fragment or query string is tolerated.
//
// Used by the no-merge+pr path in gt done to hand off the just-created
// PR to the refinery via an MR bead's `review_pr` field (G11 fix).
// Kept local to done.go because this is the only caller; if that
// changes, promote to internal/git or similar.
func parsePRNumberFromURL(url string) (int, error) {
	url = strings.TrimSpace(url)
	if url == "" {
		return 0, fmt.Errorf("empty URL")
	}
	// Strip any fragment/query so "…/pull/10#issuecomment-…" still parses.
	for _, cut := range []string{"#", "?"} {
		if i := strings.Index(url, cut); i >= 0 {
			url = url[:i]
		}
	}
	// Look for "/pull/" so we don't grab numbers from unrelated URL paths.
	idx := strings.LastIndex(url, "/pull/")
	if idx < 0 {
		return 0, fmt.Errorf("URL has no /pull/ segment: %s", url)
	}
	tail := url[idx+len("/pull/"):]
	// Trim any trailing slash.
	tail = strings.TrimRight(tail, "/")
	// Stop at the first non-digit so "/pull/10/files" → "10".
	end := 0
	for end < len(tail) && tail[end] >= '0' && tail[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, fmt.Errorf("no digits after /pull/: %s", url)
	}
	n, err := strconv.Atoi(tail[:end])
	if err != nil {
		return 0, fmt.Errorf("parsing PR number %q: %w", tail[:end], err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("parsed non-positive PR number %d", n)
	}
	return n, nil
}

// purgeClosedEphemeralBeads removes closed ephemeral beads (wisps) that accumulated
// during this and prior sessions. Polecat/witness sessions create mol-polecat-work
// steps, mol-witness-patrol cycles, etc. as wisps. These get closed during normal
// operation but are never deleted, accumulating hundreds of rows that pollute
// bd ready/list output. (hq-6161m)
//
// Best-effort: errors are logged but don't block gt done completion.
func purgeClosedEphemeralBeads(bd *beads.Beads) {
	out, err := bd.Run("purge", "--force", "--quiet")
	if err != nil {
		// Non-fatal: purge failure shouldn't block session completion
		fmt.Fprintf(os.Stderr, "Warning: wisp purge failed: %v\n", err)
		return
	}
	// bd purge --force --quiet outputs the count of purged beads
	outStr := strings.TrimSpace(string(out))
	if outStr != "" && outStr != "0" {
		fmt.Fprintf(os.Stderr, "Purged closed ephemeral beads: %s\n", outStr)
	}
}

// printPRModeNextSteps emits the "what happens next" banner that
// follows a successful MR-bead submission under merge_strategy=pr.
// The goal is to STOP an LLM polecat from improvising a manual
// `gh pr create` after `gt done` — the G19c failure mode from the
// 2026-04-20 Telegraph v1 dogfood.
//
// No-op when the rig config can't be loaded or merge_strategy is
// not "pr". Step list is config-aware: reviewer/approver names are
// substituted from the rig's MergeQueueConfig so the banner matches
// the workflow the specific rig actually runs. If PRReviewer is
// empty the automated-review step is dropped; if PRApprover is
// empty the approval step becomes generic.
//
// Extracted from the inline block at the call site so (1) the logic
// is testable in isolation, and (2) the iter-1 review's "a bare
// `{...}` scope is not idiomatic Go" concern is resolved.
func printPRModeNextSteps(townRoot, rigName string) {
	settingsPath := filepath.Join(townRoot, rigName, "settings", "config.json")
	rigSettings, err := config.LoadRigSettings(settingsPath)
	if err != nil || rigSettings.MergeQueue == nil {
		return
	}
	mq := rigSettings.MergeQueue
	if mq.MergeStrategy != "pr" {
		return
	}

	fmt.Println()
	fmt.Printf("%s This rig is on merge_strategy=pr. The refinery will:\n", style.Bold.Render("→"))
	step := 1
	fmt.Printf("    %d. Pick up your MR bead on its next patrol\n", step)
	step++
	fmt.Printf("    %d. Open the GitHub PR for your branch\n", step)
	step++
	if mq.PRReviewer != "" {
		fmt.Printf("    %d. Trigger automated review (%s)\n", step, mq.PRReviewer)
		step++
		fmt.Printf("    %d. Drive the review-fix loop if needed\n", step)
		step++
	}
	if mq.PRApprover != "" {
		fmt.Printf("    %d. Wait for approval from %s and merge\n", step, mq.PRApprover)
	} else {
		fmt.Printf("    %d. Wait for the configured approver and merge\n", step)
	}
	fmt.Println()
	fmt.Println("  DO NOT run `gh pr create` yourself — the refinery owns PR")
	fmt.Println("  creation. Your work is complete; exit cleanly. The tap-guard")
	fmt.Println("  will block any manual PR-creation attempt regardless.")
}
