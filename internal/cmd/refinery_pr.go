package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/git"
	"github.com/steveyegge/gastown/internal/refinery"
	"github.com/steveyegge/gastown/internal/rig"
	"github.com/steveyegge/gastown/internal/style"
	"github.com/steveyegge/gastown/internal/workspace"
)

// refinery_pr.go: thin wrappers that expose PRProvider operations as CLI
// subcommands. The refinery patrol formula drives these from bash — the Go
// command layer keeps the provider-specific quirks (gh api graphql for
// resolved threads, gh pr view --json for rollup) out of the formula text.

var (
	// gt refinery pr create
	refPrCreateBranch   string
	refPrCreateBase     string
	refPrCreateTitle    string
	refPrCreateBody     string
	refPrCreateBodyFile string
	refPrCreateJSON     bool
	refPrCreateMR       string

	// gt refinery pr wait-ci
	refPrWaitCITimeout  time.Duration
	refPrWaitCIInterval time.Duration

	// gt refinery pr request-review
	refPrRequestReviewers []string

	// gt refinery pr threads
	refPrThreadsUnresolved bool
	refPrThreadsJSON       bool

	// gt refinery pr wait-approval
	refPrWaitApproverUser string
	refPrWaitApprovalMin  int
	refPrWaitApprovalTO   time.Duration
	refPrWaitApprovalInt  time.Duration
	refPrWaitApprovalEsc  bool

	// gt refinery pr merge
	refPrMergeMethod string
	refPrMergeMR     string

	// gt refinery pr await-review
	refPrAwaitReviewer       string
	refPrAwaitTriggerComment string
	refPrAwaitWait           time.Duration
	refPrAwaitTimeout        time.Duration
	refPrAwaitNoTrigger      bool
	refPrAwaitMR             string
)

var refineryPrCmd = &cobra.Command{
	Use:   "pr",
	Short: "PR primitives used by the refinery patrol formula",
	Long: `Thin wrappers around the configured VCS provider.

These commands are invoked from the refinery patrol formula when a rig has
merge_strategy=pr. They encapsulate the provider-specific details
(gh CLI flags, graphql queries, review-thread resolution) so the formula
can orchestrate without embedding gh plumbing.

All subcommands run in the current rig (inferred from cwd).`,
	RunE: requireSubcommand,
}

var refineryPrCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a PR (idempotent — returns existing PR if already open)",
	Long: `Create a pull request for the given branch against base.

If an open PR already exists for --branch, returns its number and URL
without creating a new one.

When --mr is given, the opened PR number is persisted as review_pr onto
that MR bead so the refinery's await-review / dispatch-review-fix steps can
read it. Without this, dispatch-review-fix exits 4 ("MR missing review_pr
field") and the review loop never runs (gt-5le).

Examples:
  gt refinery pr create --branch polecat/nux --base main \
    --title "Add widget (gt-abc)" --body "Closes gt-abc"

  gt refinery pr create --branch polecat/nux --base main \
    --title "Add widget (gt-abc)" --body-file "$BODY_FILE" --mr gt-mr-xyz --json`,
	RunE: runRefineryPrCreate,
}

var refineryPrWaitCICmd = &cobra.Command{
	Use:   "wait-ci <pr-number>",
	Short: "Block until CI checks on the PR reach a terminal state",
	Args:  cobra.ExactArgs(1),
	RunE:  runRefineryPrWaitCI,
}

var refineryPrRequestReviewCmd = &cobra.Command{
	Use:   "request-review <pr-number>",
	Short: "Request reviews from the given users/teams",
	Args:  cobra.ExactArgs(1),
	RunE:  runRefineryPrRequestReview,
}

var refineryPrThreadsCmd = &cobra.Command{
	Use:   "threads <pr-number>",
	Short: "List review threads on a PR (default: unresolved only)",
	Args:  cobra.ExactArgs(1),
	RunE:  runRefineryPrThreads,
}

var refineryPrWaitApprovalCmd = &cobra.Command{
	Use:   "wait-approval <pr-number>",
	Short: "Block until the PR is approved by the configured approver",
	Args:  cobra.ExactArgs(1),
	RunE:  runRefineryPrWaitApproval,
}

var refineryPrMergeCmd = &cobra.Command{
	Use:   "merge <pr-number>",
	Short: "Merge the PR via the VCS provider API",
	Args:  cobra.ExactArgs(1),
	RunE:  runRefineryPrMerge,
}

var refineryPrAwaitReviewCmd = &cobra.Command{
	Use:   "await-review <pr-number>",
	Short: "Post the reviewer trigger, then enforce wait + thread gate (one-shot, patrol-resumable)",
	Long: `Run one cycle of the imperative review-wait gate on a PR.

Single-shot, NOT a blocking poll: each invocation takes at most one
action and returns immediately. State (when the trigger was posted)
lives on the MR bead's description so the patrol formula re-enters
on each cycle without busy-waiting. This keeps the merge queue
unblocked while one PR awaits its reviewer.

State machine:
  - first call (no await_review_started_at on the MR bead) → post the
    trigger comment, record the timestamp, exit 1 (still waiting).
  - subsequent call inside --wait window → exit 1 (still waiting).
  - subsequent call past --wait, threads clean, reviewer engaged →
    exit 0 (advance).
  - threads unresolved at any point past --wait → exit 2 (review-fix
    loop required).
  - --timeout elapsed with reviewer still absent → exit 3 (escalate).

Exit codes:
  0  ready to advance
  1  still waiting (post-trigger or inside the wait window)
  2  unresolved threads — caller dispatches review-fix
  3  reviewer never engaged — caller escalates
  4  operational/config error — caller escalates (does NOT silently retry)`,
	Args: cobra.ExactArgs(1),
	RunE: runRefineryPrAwaitReview,
}

func init() {
	refineryCmd.AddCommand(refineryPrCmd)
	refineryPrCmd.AddCommand(refineryPrCreateCmd)
	refineryPrCmd.AddCommand(refineryPrWaitCICmd)
	refineryPrCmd.AddCommand(refineryPrRequestReviewCmd)
	refineryPrCmd.AddCommand(refineryPrThreadsCmd)
	refineryPrCmd.AddCommand(refineryPrWaitApprovalCmd)
	refineryPrCmd.AddCommand(refineryPrMergeCmd)
	refineryPrCmd.AddCommand(refineryPrAwaitReviewCmd)

	refineryPrCreateCmd.Flags().StringVar(&refPrCreateBranch, "branch", "", "head branch (required)")
	refineryPrCreateCmd.Flags().StringVar(&refPrCreateBase, "base", "main", "target branch")
	refineryPrCreateCmd.Flags().StringVar(&refPrCreateTitle, "title", "", "PR title (required)")
	refineryPrCreateCmd.Flags().StringVar(&refPrCreateBody, "body", "", "PR body")
	refineryPrCreateCmd.Flags().StringVar(&refPrCreateBodyFile, "body-file", "", "read PR body from file")
	refineryPrCreateCmd.Flags().BoolVar(&refPrCreateJSON, "json", false, "output {number,url} as JSON")
	refineryPrCreateCmd.Flags().StringVar(&refPrCreateMR, "mr", "",
		"MR bead ID to persist review_pr onto (so dispatch-review-fix can read it); "+
			"omit only for one-off CLI debugging")

	refineryPrWaitCICmd.Flags().DurationVar(&refPrWaitCITimeout, "timeout", 15*time.Minute, "give up after this duration")
	refineryPrWaitCICmd.Flags().DurationVar(&refPrWaitCIInterval, "interval", 30*time.Second, "poll interval")

	refineryPrRequestReviewCmd.Flags().StringSliceVar(&refPrRequestReviewers, "user", nil, "reviewer username (repeatable)")

	refineryPrThreadsCmd.Flags().BoolVar(&refPrThreadsUnresolved, "unresolved", true, "show only unresolved threads")
	refineryPrThreadsCmd.Flags().BoolVar(&refPrThreadsJSON, "json", true, "output JSON (default)")

	refineryPrWaitApprovalCmd.Flags().StringVar(&refPrWaitApproverUser, "approver", "", "GitHub user whose approval gates the merge")
	refineryPrWaitApprovalCmd.Flags().IntVar(&refPrWaitApprovalMin, "min-approvals", 1, "minimum approving reviews required")
	refineryPrWaitApprovalCmd.Flags().DurationVar(&refPrWaitApprovalTO, "timeout", 24*time.Hour, "give up after this duration")
	refineryPrWaitApprovalCmd.Flags().DurationVar(&refPrWaitApprovalInt, "interval", 60*time.Second, "poll interval")
	refineryPrWaitApprovalCmd.Flags().BoolVar(&refPrWaitApprovalEsc, "escalate", false, "open an escalation on first call (reserved; Phase 3)")

	refineryPrMergeCmd.Flags().StringVar(&refPrMergeMethod, "method", "squash", "merge method: squash, merge, or rebase")
	refineryPrMergeCmd.Flags().StringVar(&refPrMergeMR, "mr", "",
		"MR bead ID; when set, a hold on the MR or its source bead also blocks the merge")

	refineryPrAwaitReviewCmd.Flags().StringVar(&refPrAwaitMR, "mr", "",
		"MR bead ID for state persistence (required for patrol-resumable use; "+
			"omit only for one-off CLI debugging — without --mr each call posts a fresh trigger)")
	refineryPrAwaitReviewCmd.Flags().StringVar(&refPrAwaitReviewer, "reviewer", "",
		"GitHub user whose review must land (defaults to rig merge_queue.pr_reviewer)")
	refineryPrAwaitReviewCmd.Flags().StringVar(&refPrAwaitTriggerComment, "trigger-comment", "",
		"body to post as the external-bot review trigger (defaults to rig merge_queue.pr_trigger_comment; "+
			"empty/unset posts nothing — the in-town Reviewer needs no trigger comment)")
	refineryPrAwaitReviewCmd.Flags().DurationVar(&refPrAwaitWait, "wait", 0,
		"min wait between trigger and first check (defaults to rig merge_queue.pr_review_wait or 5m)")
	refineryPrAwaitReviewCmd.Flags().DurationVar(&refPrAwaitTimeout, "timeout", 0,
		"max total wait before escalating (defaults to rig merge_queue.pr_review_timeout or 30m)")
	refineryPrAwaitReviewCmd.Flags().BoolVar(&refPrAwaitNoTrigger, "no-trigger", false,
		"skip posting the trigger comment (use when request-review already triggered the bot)")
}

// getRefineryPRContext builds the PRProvider for the rig inferred from cwd.
// Returns the provider + the rig-level MergeQueueConfig (needed for approval
// gate enforcement in the CLI merge path, G21 fix) + the *rig.Rig handle
// (used by callers that need rig metadata beyond MergeQueue).
func getRefineryPRContext() (refinery.PRProvider, *refinery.MergeQueueConfig, *rig.Rig, error) {
	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("not in a Gas Town workspace: %w", err)
	}
	rigName, err := inferRigFromCwd(townRoot)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("could not determine rig: %w", err)
	}
	_, r, err := getRig(rigName)
	if err != nil {
		return nil, nil, nil, err
	}

	eng := refinery.NewEngineer(r)
	if lerr := eng.LoadConfig(); lerr != nil {
		return nil, nil, nil, fmt.Errorf("loading rig merge_queue config: %w", lerr)
	}
	provider, err := eng.PRProvider()
	if err != nil {
		return nil, nil, nil, err
	}
	if provider == nil {
		return nil, nil, nil, fmt.Errorf("no PR provider for rig %s (merge_strategy=%q)", rigName, eng.Config().MergeStrategy)
	}
	return provider, eng.Config(), r, nil
}

// approvalCoverageForCLI builds the gate that proves approvals cover the PR's
// head. mrID may be empty; the MR is then found by PR number.
func approvalCoverageForCLI(r *rig.Rig, mrID, approver string, minApprovals int) (*refinery.ApprovalCoverage, error) {
	eng := refinery.NewEngineer(r)
	if err := eng.LoadConfig(); err != nil {
		return nil, fmt.Errorf("loading rig merge_queue config: %w", err)
	}
	if _, err := eng.PRProvider(); err != nil {
		return nil, err
	}
	coverage := eng.ApprovalCoverage(mrID, approver, minApprovals)
	dir := r.BeadsPath()
	if mrID != "" {
		dir = resolveBeadDir(mrID)
	}
	bd := beads.New(dir)
	coverage.Store = refinery.NewMRHandoffStore(bd, mrID)
	coverage.Target = refinery.MRTarget(bd, mrID, r.DefaultBranch(), eng.Config().AllowedTargets)
	return coverage, nil
}

// recordHandoffWhenReviewable records the approval handoff once the PR can be
// reviewed, so that an approval given before the approval gate first runs counts
// against it. A held PR gets neither a record nor a review request. It never
// fails its caller: the gate records a missing or stale handoff itself, and
// refuses until the PR is approved against it.
func recordHandoffWhenReviewable(prNumber int, notHeld, record func() error, warn io.Writer) {
	err := notHeld()
	if err == nil {
		err = record()
	}
	if err == nil || refinery.IsHoldRefusal(err) || errors.Is(err, refinery.ErrUnsupported) {
		return
	}
	_, _ = fmt.Fprintf(warn, "Warning: PR #%d: approval handoff not recorded, so approvals given before it is will not count: %v\n", prNumber, err)
}

// recordHandoffForCLI is recordHandoffWhenReviewable for a rig with an approval
// gate. Messages go to stderr, keeping stdout for the command's own output.
func recordHandoffForCLI(provider refinery.PRProvider, cfg *refinery.MergeQueueConfig, r *rig.Rig, prNumber int, mrID string) {
	approver, minApprovals := cfg.PRApprover, cfg.GetPRRequiredApprovals()
	if approver == "" && minApprovals <= 0 {
		return
	}
	recordHandoffWhenReviewable(prNumber,
		func() error { return verifyNotHeldForCLI(provider, r, prNumber, mrID) },
		func() error {
			coverage, err := approvalCoverageForCLI(r, mrID, approver, minApprovals)
			if err != nil {
				return err
			}
			coverage.Out = os.Stderr
			return coverage.RecordHandoff(prNumber)
		},
		os.Stderr)
}

// verifyNotHeldForCLI is the draft/hold gate for the refinery CLI commands. When
// mrID is empty (the patrol formula passes no --mr) the MR bead is looked up by
// PR number so a hold set while the refinery waited is still seen.
func verifyNotHeldForCLI(provider refinery.PRProvider, r *rig.Rig, prNumber int, mrID string) error {
	findMR := func(pr int) (*beads.Issue, error) {
		return beads.New(r.BeadsPath()).FindMRForReviewPR(pr)
	}
	show := func(id string) (*beads.Issue, error) {
		return beads.New(resolveBeadDir(id)).Show(id)
	}
	return verifyNotHeld(provider, prNumber, mrID, findMR, show)
}

// verifyNotHeld is verifyNotHeldForCLI with its bead access injected. A failed
// MR lookup fails closed; no MR tracking the PR leaves only the draft check.
func verifyNotHeld(provider refinery.PRProvider, prNumber int, mrID string,
	findMR func(prNumber int) (*beads.Issue, error), show refinery.BeadShower) error {
	if mrID == "" && findMR != nil {
		mr, err := findMR(prNumber)
		if err != nil {
			return fmt.Errorf("finding the MR bead for PR #%d for the hold check: %w", prNumber, err)
		}
		if mr != nil {
			mrID = mr.ID
		}
	}
	return refinery.VerifyPRNotHeld(provider, prNumber, mrID, show)
}

func parsePRNumber(arg string) (int, error) {
	raw := arg
	arg = strings.TrimPrefix(arg, "#")
	// strconv.Atoi rejects trailing garbage (unlike fmt.Sscanf("%d", ...)),
	// so "123abc" fails fast instead of being silently treated as PR 123.
	n, err := strconv.Atoi(arg)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid PR number %q", raw)
	}
	return n, nil
}

func runRefineryPrCreate(cmd *cobra.Command, args []string) error {
	if refPrCreateBranch == "" {
		return fmt.Errorf("--branch is required")
	}
	if refPrCreateTitle == "" {
		return fmt.Errorf("--title is required")
	}
	body := refPrCreateBody
	if refPrCreateBodyFile != "" {
		data, err := os.ReadFile(refPrCreateBodyFile) //nolint:gosec // path comes from caller
		if err != nil {
			return fmt.Errorf("reading --body-file: %w", err)
		}
		body = string(data)
	}

	provider, cfg, r, err := getRefineryPRContext()
	if err != nil {
		return err
	}

	number, url, err := provider.CreatePR(refinery.CreatePROptions{
		Branch: refPrCreateBranch,
		Base:   refPrCreateBase,
		Title:  refPrCreateTitle,
		Body:   body,
	})
	if err != nil {
		return err
	}

	// Persist review_pr onto the MR bead so the refinery's await-review and
	// dispatch-review-fix steps can find the PR. pr-create is idempotent, so
	// re-running it just rewrites the same review_pr value (SetMRFields
	// replaces the managed line rather than appending a duplicate). A failure
	// here is fatal: returning the PR number while leaving the MR bead without
	// review_pr is exactly the gt-5le state that made dispatch-review-fix exit
	// 4 and forced refinery to hand-patch the field.
	if refPrCreateMR != "" {
		if err := writeReviewPRToMR(refPrCreateMR, number); err != nil {
			return fmt.Errorf("PR #%d created but persisting review_pr to MR %s failed: %w",
				number, refPrCreateMR, err)
		}
		recordHandoffForCLI(provider, cfg, r, number, refPrCreateMR)
	}

	if refPrCreateJSON {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"number": number, "url": url})
	}
	fmt.Fprintf(os.Stdout, "%d\t%s\n", number, url)
	return nil
}

// writeReviewPRToMR persists the opened PR number as review_pr on the MR
// bead via a locked read-modify-write, mirroring writeAwaitReviewStateUpdates:
// the bead lock serializes against concurrent writers of other MR fields
// (review_loop_iter, commit_sha, etc.) so we don't clobber them on
// last-writer-wins.
func writeReviewPRToMR(mrID string, prNumber int) error {
	// Guard before touching the bead: a non-positive PR number would make
	// FormatMRFields omit review_pr entirely, which on an MR bead that already
	// carries review_pr would CLEAR it — re-breaking dispatch-review-fix (the
	// exact gt-5le failure this command fixes). A 0/negative number here means
	// the provider returned a bogus PR; fail loudly instead of corrupting state.
	if prNumber <= 0 {
		return fmt.Errorf("refusing to persist non-positive review_pr %d to MR %s", prNumber, mrID)
	}
	if err := validateBeadIDShape(mrID); err != nil {
		return fmt.Errorf("invalid --mr %q: %w", mrID, err)
	}
	bd := beads.New(resolveBeadDir(mrID))

	unlock, err := bd.LockBead(mrID)
	if err != nil {
		return fmt.Errorf("acquiring bead lock: %w", err)
	}
	defer unlock()

	issue, err := bd.Show(mrID)
	if err != nil {
		return fmt.Errorf("loading MR bead: %w", err)
	}
	if issue == nil {
		return fmt.Errorf("MR bead %s not found", mrID)
	}
	fields := beads.ParseMRFields(issue)
	if fields == nil {
		fields = &beads.MRFields{}
	}
	fields.ReviewPR = prNumber

	newDesc := beads.SetMRFields(issue, fields)
	return bd.Update(mrID, beads.UpdateOptions{Description: &newDesc})
}

func runRefineryPrWaitCI(cmd *cobra.Command, args []string) error {
	prNumber, err := parsePRNumber(args[0])
	if err != nil {
		return err
	}
	provider, _, _, err := getRefineryPRContext()
	if err != nil {
		return err
	}

	deadline := time.Now().Add(refPrWaitCITimeout)
	for {
		state, done, err := provider.ChecksRollup(prNumber)
		if err != nil {
			return fmt.Errorf("polling checks: %w", err)
		}
		if done {
			fmt.Fprintf(os.Stdout, "%s\n", state)
			if state == "SUCCESS" {
				return nil
			}
			return fmt.Errorf("CI not green: %s", state)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for CI (last state: %s)", state)
		}
		time.Sleep(refPrWaitCIInterval)
	}
}

func runRefineryPrRequestReview(cmd *cobra.Command, args []string) error {
	prNumber, err := parsePRNumber(args[0])
	if err != nil {
		return err
	}
	if len(refPrRequestReviewers) == 0 {
		return fmt.Errorf("at least one --user is required")
	}
	provider, cfg, r, err := getRefineryPRContext()
	if err != nil {
		return err
	}
	if err := verifyNotHeldForCLI(provider, r, prNumber, ""); err != nil {
		return err
	}
	// Record what the approver is being handed before asking them to look.
	if cfg.PRApprover != "" && slices.ContainsFunc(refPrRequestReviewers, func(u string) bool {
		return strings.EqualFold(u, cfg.PRApprover)
	}) {
		coverage, err := approvalCoverageForCLI(r, "", cfg.PRApprover, 0)
		if err != nil {
			return err
		}
		coverage.Out = os.Stdout
		if err := coverage.RecordHandoff(prNumber); err != nil {
			return fmt.Errorf("recording the approval handoff: %w", err)
		}
	}
	if err := provider.RequestReview(prNumber, refPrRequestReviewers); err != nil {
		return err
	}
	fmt.Fprintf(os.Stdout, "%s Review requested on PR #%d from %s\n",
		style.Bold.Render("✓"), prNumber, strings.Join(refPrRequestReviewers, ", "))
	return nil
}

func runRefineryPrThreads(cmd *cobra.Command, args []string) error {
	prNumber, err := parsePRNumber(args[0])
	if err != nil {
		return err
	}
	provider, _, _, err := getRefineryPRContext()
	if err != nil {
		return err
	}

	var threads []refinery.ReviewThread
	if refPrThreadsUnresolved {
		threads, err = provider.UnresolvedThreads(prNumber)
	} else {
		threads, err = provider.AllThreads(prNumber)
	}
	if err != nil {
		return err
	}

	if refPrThreadsJSON {
		return json.NewEncoder(os.Stdout).Encode(threads)
	}
	if len(threads) == 0 {
		if refPrThreadsUnresolved {
			fmt.Fprintln(os.Stdout, "no unresolved threads")
		} else {
			fmt.Fprintln(os.Stdout, "no review threads")
		}
		return nil
	}
	for _, t := range threads {
		fmt.Fprintf(os.Stdout, "%s\t%s:%d\t%s\n", t.URL, t.Path, t.Line, firstLine(t.Body))
	}
	return nil
}

func runRefineryPrWaitApproval(cmd *cobra.Command, args []string) error {
	prNumber, err := parsePRNumber(args[0])
	if err != nil {
		return err
	}
	approver := refPrWaitApproverUser
	minApprovals := refPrWaitApprovalMin
	if minApprovals < 0 {
		return fmt.Errorf("--min-approvals must be non-negative, got %d", minApprovals)
	}
	// Require at least one active gate so callers can't accidentally bypass
	// the approval wait by omitting --approver and setting --min-approvals=0
	// (or letting it default to 0). An explicit "no gates" configuration is
	// almost always a scripting error.
	if approver == "" && minApprovals == 0 {
		return fmt.Errorf("wait-approval requires at least one gate: " +
			"set --approver=<user> and/or --min-approvals=<n≥1>")
	}
	provider, _, r, err := getRefineryPRContext()
	if err != nil {
		return err
	}
	coverage, err := approvalCoverageForCLI(r, "", approver, minApprovals)
	if err != nil {
		return err
	}

	// Phase 1: --escalate is reserved; escalation wiring lands in Phase 3
	// when gt escalate integration is done. Silently ignore for now so the
	// formula can pass the flag and the command works.
	_ = refPrWaitApprovalEsc

	return pollForApproval(provider, prNumber, approver, minApprovals, func() error {
		// A held PR gets neither a handoff record nor a review request.
		if err := verifyNotHeldForCLI(provider, r, prNumber, ""); err != nil {
			return err
		}
		_, err := coverage.Check(prNumber)
		return err
	})
}

// pollForApproval waits until the approval gates pass and cover reports that
// the approvals cover what would merge. A refusal that waiting cannot clear,
// such as a wrong PR base, is returned at once.
func pollForApproval(provider refinery.PRProvider, prNumber int, approver string, minApprovals int, cover func() error) error {
	var err error
	// Two gates, both must pass to return success:
	//   1. --approver set  → that specific user must have an active APPROVED
	//   2. --min-approvals → distinct APPROVED reviewers count >= min
	deadline := time.Now().Add(refPrWaitApprovalTO)
	lastUncovered := ""
	for {
		approverOK := true
		if approver != "" {
			approverOK, err = provider.IsPRApprovedBy(prNumber, approver)
			if err != nil {
				return fmt.Errorf("polling approval by %s: %w", approver, err)
			}
		}

		countOK := true
		var count int
		if minApprovals > 0 {
			count, err = provider.CountApprovals(prNumber)
			if err != nil {
				return fmt.Errorf("counting approvals: %w", err)
			}
			countOK = count >= minApprovals
		}

		// The coverage check runs on every poll, approved or not: the first one
		// records the handoff that later approvals are measured against.
		coverErr := cover()
		var needsApproval *refinery.NeedsApprovalError
		if coverErr != nil && !errors.As(coverErr, &needsApproval) && !refinery.IsHoldRefusal(coverErr) {
			return coverErr
		}
		if coverErr != nil && coverErr.Error() != lastUncovered {
			lastUncovered = coverErr.Error()
			fmt.Fprintln(os.Stdout, lastUncovered)
		}

		if approverOK && countOK && coverErr == nil {
			// The no-gate case is unreachable — we reject it above.
			switch {
			case approver != "" && minApprovals > 0:
				fmt.Fprintf(os.Stdout, "%s PR #%d approved by %s (%d/%d total approvals)\n",
					style.Bold.Render("✓"), prNumber, approver, count, minApprovals)
			case approver != "":
				fmt.Fprintf(os.Stdout, "%s PR #%d approved by %s\n",
					style.Bold.Render("✓"), prNumber, approver)
			case minApprovals > 0:
				fmt.Fprintf(os.Stdout, "%s PR #%d has %d/%d required approvals\n",
					style.Bold.Render("✓"), prNumber, count, minApprovals)
			}
			return nil
		}

		if time.Now().After(deadline) {
			var parts []string
			if approver != "" && !approverOK {
				parts = append(parts, fmt.Sprintf("approval from %s pending", approver))
			}
			if minApprovals > 0 && !countOK {
				parts = append(parts, fmt.Sprintf("have %d/%d approvals", count, minApprovals))
			}
			if coverErr != nil {
				parts = append(parts, coverErr.Error())
			}
			return fmt.Errorf("timeout waiting for approval: %s", strings.Join(parts, ", "))
		}
		time.Sleep(refPrWaitApprovalInt)
	}
}

func runRefineryPrMerge(cmd *cobra.Command, args []string) error {
	prNumber, err := parsePRNumber(args[0])
	if err != nil {
		return err
	}
	provider, cfg, r, err := getRefineryPRContext()
	if err != nil {
		return err
	}

	// Never merge a draft, or a PR whose MR or source bead is on hold.
	if err := verifyNotHeldForCLI(provider, r, prNumber, refPrMergeMR); err != nil {
		return err
	}

	// Unresolved threads block merge, checked BEFORE the approval gate
	// so the refinery LLM sees the thread list first — if threads are
	// outstanding, fixing them often produces the missing approval as a
	// side effect, whereas approving without thread resolution lets
	// reviewer guidance slip through to main.
	if err := refinery.VerifyReviewThreadsResolved(provider, prNumber, nil); err != nil {
		var needsResolution *refinery.NeedsReviewResolutionError
		if errors.As(err, &needsResolution) {
			return fmt.Errorf("%w\nResolve each thread (fix the issue + mark resolved on GitHub) "+
				"before retrying `gt refinery pr merge`. The refinery patrol formula's PR.5 "+
				"review-fix loop exists for this — do not merge around unresolved threads", err)
		}
		return err
	}

	// A PR aimed at the wrong branch is reported as that, before the approval
	// gate can call it merely unapproved.
	coverage, err := approvalCoverageForCLI(r, refPrMergeMR, cfg.PRApprover, cfg.GetPRRequiredApprovals())
	if err != nil {
		return err
	}
	if err := coverage.CheckBase(prNumber); err != nil {
		return err
	}

	// G21 fix: enforce the same approval gate the patrol formula asserts at
	// PR.6 (wait-approval). Before this check, the CLI subcommand called
	// provider.MergePR() directly — making `gt refinery pr merge <n>` a
	// one-step review bypass if the refinery LLM reached it without running
	// request-review / wait-approval first. Sharing VerifyPRApproval with
	// doMergePR ensures both paths reject on the same gates.
	//
	// Rigs that leave both PRApprover and PRRequiredApprovals unconfigured
	// get no gate (opt-in) — existing behavior for rigs that haven't
	// adopted the approval policy is preserved. The CHANGES_REQUESTED check
	// inside VerifyPRApproval honors the same opt-in: it is scoped to
	// pr_reviewer/pr_approver, so a rig naming neither gets no blocking gate
	// from it either. An earlier unconditional form broke that promise, and
	// on a public repo let any account block the queue indefinitely.
	if err := refinery.VerifyPRApproval(provider, cfg, prNumber, nil); err != nil {
		var needsApproval *refinery.NeedsApprovalError
		if errors.As(err, &needsApproval) {
			return fmt.Errorf("%w\n\n"+
				"The refinery patrol formula requires `gt refinery pr await-review` (PR.4) "+
				"and `gt refinery pr wait-approval` (PR.6) to run between pr-create and pr-merge. "+
				"If PR #%d is genuinely ready to land, re-run those steps; if this is an operator "+
				"adoption path for an orphan branch, merge via `gh pr merge` on the CLI outside "+
				"the refinery session", err, prNumber)
		}
		return err
	}

	// The approval must cover what is about to merge, not just exist.
	head, err := coverage.Check(prNumber)
	if err != nil {
		return err
	}

	sha, err := coverage.Merge(prNumber, refPrMergeMethod, head)
	if err != nil {
		return err
	}
	if sha == "" {
		sha = "<unknown>"
	}
	fmt.Fprintf(os.Stdout, "%s PR #%d merged (%s): %s\n",
		style.Bold.Render("✓"), prNumber, refPrMergeMethod, sha)
	return nil
}

func runRefineryPrAwaitReview(cmd *cobra.Command, args []string) error {
	// Two-tier exit code scheme so the formula can distinguish "still
	// waiting" (retry next patrol) from "operational/config error"
	// (escalate). awaitReviewInner returns regular errors and
	// SilentExitErrors for the known status codes (1/2/3); this wrapper
	// catches non-silent errors and converts them to exit 4 with the
	// underlying message printed to stderr. Without this split, exit 1
	// would conflate AwaitStatusWaiting with a config-load failure and
	// the patrol would silently retry an unrecoverable failure forever.
	err := awaitReviewInner(args)
	if err == nil {
		return nil
	}
	if _, isSilent := IsSilentExit(err); isSilent {
		return err
	}
	fmt.Fprintf(os.Stderr, "Error: await-review (operational): %v\n", err)
	return NewSilentExit(4)
}

// branchMatchesReviewBypass reports whether branch matches any of the
// path.Match glob patterns in patterns (e.g. "release/*"). An empty branch or
// empty pattern never matches; a malformed pattern is skipped (treated as
// non-matching) so a config typo fails safe by running the review rather than
// silently skipping it.
func branchMatchesReviewBypass(patterns []string, branch string) bool {
	if branch == "" {
		return false
	}
	for _, p := range patterns {
		if p == "" {
			continue
		}
		if ok, err := path.Match(p, branch); err == nil && ok {
			return true
		}
	}
	return false
}

// mrHeadBranchForPR returns the PR head branch recorded on the MR bead, but
// only when the bead's review_pr matches prNumber — guarding against a
// mismatched --mr bypassing review for an unrelated PR (the dispatch-review-fix
// path makes the same association check before acting). Returns "" on any
// uncertainty (empty/invalid MR id, unreadable bead, missing or mismatched
// review_pr, or no branch field), which fails safe to running the review.
func mrHeadBranchForPR(mrID string, prNumber int) string {
	if mrID == "" {
		return ""
	}
	// Validate the bead ID shape before it reaches resolveBeadDir — defensive
	// against a malformed/path-traversing MR ID; a bad shape just means no
	// bypass (fail safe).
	if err := validateBeadIDShape(mrID); err != nil {
		return ""
	}
	bd := beads.New(resolveBeadDir(mrID))
	issue, err := bd.Show(mrID)
	if err != nil || issue == nil {
		return ""
	}
	// Confirm the MR belongs to this PR before trusting its branch for the
	// bypass decision.
	if pr, perr := parsePRNumber(extractDescField(issue.Description, "review_pr")); perr != nil || pr != prNumber {
		return ""
	}
	fields := beads.ParseMRFields(issue)
	if fields == nil {
		return ""
	}
	return fields.Branch
}

func awaitReviewInner(args []string) error {
	prNumber, err := parsePRNumber(args[0])
	if err != nil {
		return err
	}
	provider, cfg, r, err := getRefineryPRContext()
	if err != nil {
		return err
	}

	// A draft or held PR gets no review request, trigger comment or re-request.
	// Held is a wait (exit 1, patrol again), not an operational failure that
	// would escalate every patrol.
	if err := verifyNotHeldForCLI(provider, r, prNumber, refPrAwaitMR); err != nil {
		var held *refinery.PRHeldError
		if errors.As(err, &held) {
			fmt.Fprintf(os.Stdout, "PR #%d: %s — not requesting review; will look again next patrol\n",
				prNumber, held.Reason)
			return NewSilentExit(1)
		}
		var missing *refinery.SourceIssueNotFoundError
		if errors.As(err, &missing) {
			fmt.Fprintf(os.Stdout, "PR #%d: %v — not requesting review; will look again next patrol\n",
				prNumber, missing)
			return NewSilentExit(1)
		}
		return err
	}

	// Record before any review is dispatched below, so an approval that follows
	// that review counts. A head that moved since the last record gets a new one.
	recordHandoffForCLI(provider, cfg, r, prNumber, refPrAwaitMR)

	// Release-branch bypass: when the PR's head branch matches a configured
	// review-bypass glob, skip the automated review loop entirely so
	// already-reviewed commits riding a release branch aren't relitigated.
	// The approval and unresolved-threads gates downstream still apply.
	if branch := mrHeadBranchForPR(refPrAwaitMR, prNumber); branchMatchesReviewBypass(cfg.ReviewBypassBranches, branch) {
		fmt.Fprintf(os.Stdout,
			"PR #%d: head branch %q matches a review-bypass pattern — skipping automated review loop\n",
			prNumber, branch)
		return nil
	}

	reviewer := firstNonEmpty(refPrAwaitReviewer, cfg.PRReviewer)
	if reviewer == "" {
		return fmt.Errorf("await-review: --reviewer required (or set merge_queue.pr_reviewer in rig config)")
	}
	triggerComment := firstNonEmpty(refPrAwaitTriggerComment, cfg.PRTriggerComment)
	if refPrAwaitNoTrigger {
		triggerComment = ""
	}
	// Reject negative --wait / --timeout explicitly. firstNonZero would
	// happily pass a negative value through, which would either make
	// elapsed >= MinWait trivially true (defeating the min-wait gate
	// the formula relies on, reintroducing the original race) or push
	// the timeout into the past.
	if refPrAwaitWait < 0 {
		return fmt.Errorf("await-review: --wait must be non-negative, got %v", refPrAwaitWait)
	}
	if refPrAwaitTimeout < 0 {
		return fmt.Errorf("await-review: --timeout must be non-negative, got %v", refPrAwaitTimeout)
	}
	wait := firstNonZero(refPrAwaitWait, cfg.PRReviewWait)
	timeout := firstNonZero(refPrAwaitTimeout, cfg.PRReviewTimeout)
	if timeout > 0 && wait > 0 && timeout <= wait {
		return fmt.Errorf(
			"await-review: timeout (%v) must be greater than wait (%v); "+
				"otherwise the timeout fires inside the min-wait window",
			timeout, wait)
	}

	beadState, mrBd, err := readAwaitReviewState(refPrAwaitMR)
	if err != nil {
		return err
	}

	// G37: pass the PR's CURRENT head SHA into AwaitReviewStep so the
	// reviewer-engagement check is SHA-scoped. Querying the provider
	// (rather than reading the MR bead's commit_sha field) sidesteps G36
	// — bead state can drift after a force-push, while the upstream PR
	// always has the live HEAD. Tolerate ErrUnsupported (Bitbucket) by
	// passing an empty SHA, which retains the legacy "any review counts"
	// semantics; refinery-pr-workflow.md §G37 marks SHA-scoping as
	// load-bearing only for the GitHub path the reviewer runs on.
	headSHA, sErr := provider.CurrentHeadSHA(prNumber)
	if sErr != nil && !errors.Is(sErr, refinery.ErrUnsupported) {
		return fmt.Errorf("await-review: fetching current head SHA: %w", sErr)
	}

	// Local reviewer dispatch (P23-2376): when merge_queue.reviewer_local is set,
	// the in-town Reviewer produces the review instead of an external bot. At the
	// trigger-posting moment — the first call for a round, or a drift-reset after
	// a fix landed at a new SHA — dispatch a review request; await-review then
	// polls with no trigger comment. "Once per round" falls out of the same
	// StartedAt/SHA-drift gate that governs trigger posting, so the patrol formula
	// needs no change and the exit-code contract is untouched.
	if cfg.ReviewerLocal {
		triggerComment = "" // local dispatch never posts a PR comment
		driftReset := beadState.CommitSHA != "" && headSHA != "" &&
			!strings.EqualFold(beadState.CommitSHA, headSHA)
		if beadState.StartedAt.IsZero() || driftReset {
			round := dispatchRound(beadState)
			if derr := dispatchLocalReviewer(prNumber, refPrAwaitMR, headSHA, round); derr != nil {
				return fmt.Errorf("await-review: dispatching local reviewer: %w", derr)
			}
		}
	}

	res, err := refinery.AwaitReviewStep(provider, prNumber, refinery.AwaitReviewStepInput{
		Reviewer:       reviewer,
		TriggerComment: triggerComment,
		MinWait:        wait,
		Timeout:        timeout,
		StartedAt:      beadState.StartedAt,
		HeadSHA:        headSHA,
		BeadCommitSHA:  beadState.CommitSHA,
	})
	if err != nil {
		return err
	}

	if !res.NewStartedAt.IsZero() || res.NewBeadCommitSHA != "" {
		if err := writeAwaitReviewStateUpdates(mrBd, refPrAwaitMR, res.NewStartedAt, res.NewBeadCommitSHA); err != nil {
			return fmt.Errorf("persisting await-review state to MR %s: %w", refPrAwaitMR, err)
		}
	}

	refinery.EmitAwaitReviewProgress(os.Stdout, res)

	switch res.Status {
	case refinery.AwaitStatusReady:
		fmt.Fprintf(os.Stdout, "%s PR #%d review gate satisfied (reviewer=%s)\n",
			style.Bold.Render("✓"), prNumber, reviewer)
		return nil
	case refinery.AwaitStatusTriggerPosted, refinery.AwaitStatusWaiting:
		return NewSilentExit(1)
	case refinery.AwaitStatusNeedsResolution:
		fmt.Fprintf(os.Stdout, "%d unresolved review thread(s) — run the review-fix loop\n",
			len(res.UnresolvedThreads))
		for i, t := range res.UnresolvedThreads {
			loc := t.URL
			if t.Path != "" {
				loc = fmt.Sprintf("%s:%d", t.Path, t.Line)
			}
			prio := ""
			if t.Priority != "" {
				prio = fmt.Sprintf("[%s] ", strings.ToUpper(t.Priority))
			}
			fmt.Fprintf(os.Stdout, "  %d. %s%s@%s — %s\n", i+1, prio, t.Author, loc, t.Preview)
		}
		return NewSilentExit(2)
	case refinery.AwaitStatusTimedOut:
		fmt.Fprintf(os.Stdout,
			"reviewer %q never engaged — escalate; do NOT proceed to merge\n", reviewer)
		return NewSilentExit(3)
	default:
		return fmt.Errorf("await-review: unrecognized status %d", res.Status)
	}
}

// dispatchLocalReviewer runs `gt reviewer request` to dispatch the in-town
// Reviewer for a PR (P23-2376). Exec'ing the positive-half command keeps the
// bead+mail+session-start and token-env resolution in one place. A non-nil
// error (e.g. the reviewer token env unset) propagates out of await-review as
// an operational error so the misconfiguration surfaces immediately.
func dispatchLocalReviewer(prNumber int, mrID, headSHA string, round int) error {
	cmdArgs := []string{"reviewer", "request", strconv.Itoa(prNumber),
		"--round", strconv.Itoa(round), "--origin", "refinery"}
	if mrID != "" {
		cmdArgs = append(cmdArgs, "--mr", mrID)
	}
	if headSHA != "" {
		cmdArgs = append(cmdArgs, "--sha", headSHA)
	}
	// Re-invoke THIS gt binary (os.Executable) rather than relying on "gt" being
	// on PATH in the daemon/service env, which avoids version skew and a
	// PATH-dependent failure mode.
	execPath, err := os.Executable()
	if err != nil || execPath == "" {
		execPath = "gt"
	}
	c := exec.Command(execPath, cmdArgs...)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	return c.Run()
}

// awaitReviewBeadState bundles the await-review fields the patrol loop
// reads from the MR bead and writes back. Returning a struct (rather
// than separate scalars) keeps the call sites stable as new persisted
// fields are added — every caller already needs the bd handle, so
// passing the snapshot in the same payload is the lighter shape.
type awaitReviewBeadState struct {
	StartedAt time.Time
	CommitSHA string
	// ReviewLoopIter is the MR bead's review_loop_iter: the number of
	// review-fix dispatches already completed for this PR. It is the only
	// durable, monotonic record of how many fix rounds have happened, which
	// makes it the sole trustworthy basis for the dispatched round number
	// (see dispatchRound).
	ReviewLoopIter int
}

// readAwaitReviewState reads the persisted await-review state from the
// MR bead — the timestamp the trigger was posted (StartedAt) and the
// HEAD commit SHA the bead currently believes is up for review
// (CommitSHA, used for G35/G36 drift detection). Both fields default to
// zero values when no MR is passed or the bead is unset. The bd handle
// is returned so the caller can pass it back to writeAwaitReviewStateUpdates
// without re-resolving the bead directory.
func readAwaitReviewState(mrID string) (awaitReviewBeadState, *beads.Beads, error) {
	if mrID == "" {
		return awaitReviewBeadState{}, nil, nil
	}
	if err := validateBeadIDShape(mrID); err != nil {
		return awaitReviewBeadState{}, nil, fmt.Errorf("invalid --mr %q: %w", mrID, err)
	}
	bd := beads.New(resolveBeadDir(mrID))
	issue, err := bd.Show(mrID)
	if err != nil {
		return awaitReviewBeadState{}, nil, fmt.Errorf("loading MR bead %s: %w", mrID, err)
	}
	if issue == nil {
		return awaitReviewBeadState{}, nil, fmt.Errorf("MR bead %s not found", mrID)
	}
	fields := beads.ParseMRFields(issue)
	if fields == nil {
		return awaitReviewBeadState{}, bd, nil
	}
	state := awaitReviewBeadState{
		CommitSHA:      fields.CommitSHA,
		ReviewLoopIter: fields.ReviewLoopIter,
	}
	if fields.AwaitReviewStartedAt != "" {
		t, perr := time.Parse(time.RFC3339, fields.AwaitReviewStartedAt)
		if perr != nil {
			return awaitReviewBeadState{}, nil, fmt.Errorf(
				"MR %s has invalid await_review_started_at %q: %w",
				mrID, fields.AwaitReviewStartedAt, perr)
		}
		state.StartedAt = t
	}
	return state, bd, nil
}

// writeAwaitReviewStateUpdates persists any non-empty await-review fields
// produced by an AwaitReviewStep cycle. Both inputs are optional —
// callers pass zero/empty for "leave as-is" so the helper supports the
// common case where only one moves on a given cycle (StartedAt updates
// every time a trigger posts; CommitSHA updates on initial-set or on a
// drift-reset). Read-modify-write happens under bd.LockBead so we don't
// clobber a concurrent writer's changes to other MR fields
// (review_loop_iter, review_fix_polecat, etc.).
func writeAwaitReviewStateUpdates(bd *beads.Beads, mrID string, startedAt time.Time, commitSHA string) error {
	if bd == nil || mrID == "" {
		return nil
	}
	if startedAt.IsZero() && commitSHA == "" {
		return nil
	}
	unlock, err := bd.LockBead(mrID)
	if err != nil {
		return fmt.Errorf("acquiring bead lock: %w", err)
	}
	defer unlock()

	latest, err := bd.Show(mrID)
	if err != nil {
		return fmt.Errorf("re-reading MR under lock: %w", err)
	}
	if latest == nil {
		return fmt.Errorf("MR %s vanished under lock", mrID)
	}
	latestFields := beads.ParseMRFields(latest)
	if latestFields == nil {
		latestFields = &beads.MRFields{}
	}
	if !startedAt.IsZero() {
		latestFields.AwaitReviewStartedAt = startedAt.UTC().Format(time.RFC3339)
	}
	if commitSHA != "" {
		latestFields.CommitSHA = commitSHA
	}

	newDesc := beads.SetMRFields(latest, latestFields)
	return bd.Update(mrID, beads.UpdateOptions{Description: &newDesc})
}

// Keep the git dependency referenced so `go vet` doesn't complain about unused
// imports when the file is edited during development.
var _ = git.NewGit

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func firstNonZero(vals ...time.Duration) time.Duration {
	for _, v := range vals {
		if v != 0 {
			return v
		}
	}
	return 0
}

func firstLine(s string) string {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return s[:idx]
	}
	return s
}

func fallback(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// dispatchRound returns the review round number to send with a reviewer
// dispatch, derived from the MR bead's durable review_loop_iter counter.
//
// review_loop_iter counts review-fix dispatches ALREADY completed for this PR,
// so the round now being dispatched is exactly one past it: iter 0 (no fix has
// landed) is round 1, iter 3 is round 4.
//
// It replaces a derivation that read await_review_started_at:
//
//	round := 1
//	if !beadState.StartedAt.IsZero() {
//	    round = 2 // a re-review after a fix round
//	}
//
// That branch was unreachable. Step PR.5 (dispatch-review-fix) clears
// await_review_started_at via `gt mq set-review-state --clear-await-started-at`
// as soon as a review-fix polecat's push completes — which is precisely the
// event that precedes a re-review. So by the time PR.4 re-entered to dispatch,
// StartedAt was always zero and the round was always 1, on every round forever.
//
// The consequences were not cosmetic. The execution contract keys its
// anti-relitigation rules off the round: at round 1 it renders "There are no
// prior threads to consider" and omits the instruction not to re-raise findings
// on code unchanged since the last reviewed SHA. Every fix round was therefore
// reviewed as a fresh first review of the whole diff, re-raising findings that
// already existed as open threads and corrupting the fix loop's convergence
// signal (hga-y1b; observed on PRs #110, #112, #113, #114 in a single patrol
// cycle, and on PR #132 at an actual round 26 still dispatched as round 1).
//
// Deriving from the counter rather than a timestamp also makes the round
// monotonic and restart-safe: it survives the clearing of await state, and two
// dispatches for the same fix round report the same number instead of drifting.
//
// A negative iter (a hand-edited or corrupt bead field) would otherwise produce
// round 0 or lower, which BuildPerspectivePrompt silently floors to 1 —
// reintroducing the very bug this fixes, but quietly. Clamp here so the floor
// is explicit and the dispatched round is never below 1.
func dispatchRound(state awaitReviewBeadState) int {
	if state.ReviewLoopIter < 0 {
		return 1
	}
	return state.ReviewLoopIter + 1
}
