# Local Reviewer Operator Runbook

The **Reviewer** is a rig-level, on-demand agent role that performs AI code
review on pull requests and posts its findings as a GitHub PR review under a
dedicated machine-user identity. It replaces the externally-hosted Augment app
in the refinery's PR review loop. The Reviewer's GitHub review **disposition
matches its findings** — a high-severity finding posts `REQUEST_CHANGES`, and a
review whose findings are all medium or below posts `APPROVE` (the findings
still post as threads to fix). `COMMENT` is reserved for an explicit
`disposition` — a perspective reporting that its pass did not complete. A
concern that must be addressed before the PR merges is `request_changes`, not
`COMMENT`. It **never merges**, and because it must not be the `pr_approver`
(see Security), its `APPROVE` is informational — human approval stays the merge
gate.

This runbook covers configuring, operating, and troubleshooting a local
Reviewer for a rig. Design reference: [`docs/design/reviewer-role.md`](../design/reviewer-role.md).
Jira: **P23-2376**.

---

## How it fits together

```
Refinery (merge_strategy=pr)                Reviewer (gt-<rig>-reviewer)        GitHub
  │ MERGE_READY → rebase, push, open PR ───────────────────────────────────────▶ PR#N
  │ wait CI green                                                                  │
  ├─ reviewer_local? → gt reviewer request <pr> --mr <id> ──▶ (bead + session)     │
  │                                          ├─ gt reviewer checkout <pr> --sha …  │
  │                                          ├─ gt reviewer run (passes ∥, receipts)│
  │                                          ├─ gt reviewer consolidate             │
  │                                          ├─ gt reviewer post --pr N --findings ▶ inline threads
  │                                          └─ gt reviewer done (self-terminate)   │
  ├─ gt refinery pr await-review --no-trigger (polls for the review)               │
  ├─ unresolved threads → review-fix polecat → re-request (round+1)                │
  └─ wait-approval (HUMAN) → squash-merge                                          │
```

The refinery loop contract is unchanged: `await-review`'s exit codes, the
SHA-scoped engagement gate, unresolved-thread polling, review-fix dispatch, and
the human-approval merge gate all work exactly as before. The only thing
`reviewer_local` changes is *who* produces the review (an in-town Reviewer
instead of an external bot) and *how* it's woken (direct dispatch instead of a
trigger comment).

---

## 1. Create the machine user + token

The Reviewer posts under a dedicated GitHub identity so the review's author
differs from the PR author (GitHub then accepts the review).

1. Create a machine user, e.g. `yourorg-reviewer-bot`, with **`repo`** scope on
   the rig's repositories.
2. **It must NOT** be the `pr_approver`, and **must NOT** have merge rights on
   protected branches. Branch protection is the backstop to the Reviewer's
   tap-guard.
3. Generate a personal access token for it.

## 2. Store the token durably — `~/gt/settings/daemon.env`

The token's **value** lives only in the daemon's environment; config stores
only the env var **name**. Put it in `settings/daemon.env`, the same place the
Telegraph secrets live — it's sourced by the launchd/systemd unit that starts
the daemon, so it survives daemon restarts **and** system reboots.

```bash
echo 'export GT_REVIEWER_GITHUB_TOKEN=ghp_yourtoken' >> ~/gt/settings/daemon.env
chmod 600 ~/gt/settings/daemon.env        # owner-only; never commit this file
```

Use `export` — the installed launchd plist sources the file with a plain
`. daemon.env` (no `set -a`), so only exported vars reach the daemon.

A **running** daemon won't see the new var until it re-sources the file:

```bash
gt daemon restart
# or: launchctl kickstart -k gui/$(id -u)/com.gastown.daemon   (macOS)
```

> Multi-org towns can point each rig at a different token by setting
> `merge_queue.reviewer_token_env` to a distinct var name (see below) and adding
> that var to `daemon.env`. Single-org towns use the default name and one
> machine user.

## 3. Configure the rig — `<rig>/settings/config.json`

Two blocks. In `merge_queue` (only meaningful when `merge_strategy: "pr"`):

```jsonc
"merge_queue": {
  "merge_strategy": "pr",
  "pr_reviewer": "yourorg-reviewer-bot",            // the bot's GitHub LOGIN — drives the engagement gate
  "reviewer_local": true,                            // dispatch the in-town Reviewer instead of an external bot
  "reviewer_token_env": "GT_REVIEWER_GITHUB_TOKEN",  // env var NAME holding the token (default if omitted)
  "pr_trigger_comment": "",                          // no external comment trigger needed for local dispatch
  "pr_review_loop_max": 3                            // max review→fix→re-review iterations
}
```

A new top-level `review` block (sibling of `merge_queue`):

```jsonc
"review": {
  "perspectives": ["adversarial", "security", "go-idioms"],  // enabled lenses, in order
  "max_findings_per_perspective": 8,        // cap per pass (default 8); overflow summarized
  "fail_silent_perspectives": false,        // missing perspective file = config error, not silent skip
  "max_rounds": 3,                          // per-rig review-iteration override (see below)
  "parallel": false                         // reserved for v2 parallel perspectives
}
```

**Validation** (enforced at `gt rig settings set` and at refinery load):
`reviewer_local: true` requires a non-empty `pr_reviewer`; negative caps/rounds
are rejected; `reviewer_local` requires `merge_strategy: "pr"`.

### Build flags for `gt reviewer exec` — `review.exec_env`

`gt reviewer exec` runs PR tests with a scrubbed environment, and its guard
refuses an assignment or wrapper before it (`CGO_CPPFLAGS=... gt reviewer exec`
is blocked). A host that needs compiler flags to build cgo code, such as the ICU
headers for gastown's tests on macOS, sets them in the rig instead:

```jsonc
"review": {
  "exec_env": {
    "CGO_CPPFLAGS": "-I/opt/homebrew/opt/icu4c/include",
    "CGO_CXXFLAGS": "-I/opt/homebrew/opt/icu4c/include",
    "CGO_LDFLAGS": "-L/opt/homebrew/opt/icu4c/lib"
  }
}
```

The reviewer then runs the bare form: `gt reviewer exec -- go -C "$PWD" test ./...`.

Only `CC`, `CXX` and `CGO_*` names are accepted; any other name (`PATH`,
`GOFLAGS`, `LD_PRELOAD`, ...) fails the settings load, so the reviewer will not
start with it. The values are read from `<rig>/settings/config.json`, which is
outside the checkout. If that file would lie inside the checkout's work tree (a
PR planting a town root), `gt reviewer exec` refuses to run rather than trust it.
The values reach both the command and the `go env` probe, and replace the
caller's own `CGO_*` values.

### Further test commands — `review.test_commands`

The guard lets `gt reviewer exec` run `go test`/`build`/`vet`, `cargo
test`/`build`, `pytest`, and the `test` and `build` scripts of npm, pnpm, yarn
and bun in every rig. A rig whose tests are run another way lists the leading
words of each command:

```jsonc
"review": {
  "test_commands": [
    "npx --no-install vitest run",
    "npm run type-check",
    "pnpm exec tsc"
  ]
}
```

The reviewer may add arguments after those words, and the flags that name the
project (`--prefix`, `--dir`, `-C`, `--cwd`) before them:

    gt reviewer exec -- npx --no-install --prefix "$PWD" vitest run --root "$PWD" src/a.test.ts

An entry must start `npm|pnpm|yarn|bun run <script>`, `npx --no-install <tool>`
or `pnpm exec <tool>`; anything else fails the settings load. The list applies
only to the reviewer sessions of that rig (`GT_RIG`), and is read from
`<rig>/settings/config.json`, never from the checkout. A listed command runs PR
code, like any test.

Under the private `HOME`, node commands use the node in use outside the checkout
(not the checkout's version pin) and the package managers corepack has already
downloaded.

**Number of review iterations is per-rig.** It resolves in this order:

| Source | When |
|---|---|
| `review.max_rounds` | explicit per-rig knob (when > 0) |
| `merge_queue.pr_review_loop_max` | shared refinery cap (when > 0) |
| built-in default (3) | neither set |

## 4. Perspectives

Each perspective is a plain-markdown prompt injected verbatim as a review pass.
Resolution is **rig → town → built-in**:

```
<rig>/settings/review/perspectives/<name>.md     # rig-specific
<town>/settings/review/perspectives/<name>.md     # town-shared fallback
(embedded defaults: adversarial, security)         # ship with the binary
```

`adversarial` and `security` are embedded, so a rig with an empty `review`
block still gets a useful review. Add your own (e.g. `go-idioms.md`,
`simplify.md`) and list them in `review.perspectives`.

Inspect what resolves for the current rig:

```bash
gt reviewer perspectives                  # lists enabled perspectives + source (rig/town/builtin) + path
gt reviewer perspectives --show security  # prints a perspective's resolved prompt content
```

### Generated per-perspective prompts (deterministic execution contract)

The perspective markdown is only the **lens** ("what to look for"). The
deterministic **execution contract** ("how to review, what to return") lives in
one place — a shared, templated instruction block — and is injected into every
generated prompt. The Reviewer never hand-writes a pass prompt; `gt reviewer
run` generates one per perspective, and this prints it:

```bash
gt reviewer prompt <name> --pr <N> --sha <head-sha> --round <r> \
  [--prior-threads prior-threads.txt] [--instructions extra.txt]
```

The generated prompt embeds the lens, the exact SHA/diff to review, the codegraph
tooling expectations, the evidence standard, the per-pass finding cap
(`review.max_findings_per_perspective`), and the required output JSON schema —
leaving no part of the procedure to agent interpretation. `--instructions` is the
slot for injecting any additional execution instructions verbatim.

A perspective named in config but missing at every tier is a **config error**
(unless `fail_silent_perspectives: true`), so a typo surfaces loudly. Path
separators and `..` in a perspective name are rejected (no directory traversal).

## 5. (Optional) Model / provider override

The Reviewer defaults to Claude. To run it on another agent (Gemini, Codex, …),
drop a role override that replaces `start_command` — uses the existing
`agents.json` presets, no new plumbing:

```
<town>/roles/reviewer.toml   or   <rig>/roles/reviewer.toml
```
```toml
[session]
start_command = "exec gemini --approval-mode yolo"
```

## 6. (Optional) Codegraph

For graph-aware review (callers/impact/explore), the reviewer worktree should be
codegraph-indexed: run `codegraph init` in `<rig>/reviewer/rig` and register the
codegraph MCP server via a per-worktree `.mcp.json` pointed at that path. This is
the Reviewer's defining advantage over a diff-only reviewer.

---

## PR checkouts never execute PR code

A tracked hooks directory (`core.hooksPath` pointing at `.githooks`, `.husky`,
and so on) lets a PR branch choose the git hooks that run. Reviewer and refinery
sessions, and the `gt reviewer checkout`, `gt refinery pr sync-branch`,
`gt refinery pr push-branch` and `gt mq integration land` commands, therefore
override `core.hooksPath` through `GIT_CONFIG_*` environment variables.
Polecats keep their hooks, except a polecat on a review-fix (`gt sling`
`--pr`, `--branch`, `--review-pr` or `--review-branch`), which works on another
worker's PR branch and gets the refinery's setting. Slinging one to a running
polecat restarts its session; gt refuses if it is the caller's own session, or
the polecat is working on something else (`--force` restarts it anyway).

- The reviewer uses `/dev/null`: no hooks. Its worktree's own config sets the
  same, which turns on `extensions.worktreeConfig` for the rig repository.
- The daemon's workspace sync runs no hooks.
- The refinery uses `<town>/.runtime/trusted-hooks`, which gt writes itself and
  which holds only a `pre-push`: the integration-branch landing guard and, in a
  polecat's worktree, a refusal to push a branch HEAD is not on. The other
  checks in a repository's own hooks do not run.
- gt refuses that directory if it is not a real directory, is owned by another
  user, or is group or world writable. The refinery then does not start, and git
  fails in any session built without the guard. Fix the ownership or mode, or
  delete the directory so gt recreates it. gt removes files there that it did
  not install.
- Of any `GIT_CONFIG_*` entries a session inherits, only identity,
  `safe.directory` and a few other settings are carried over (see
  `internal/constants/githooks.go`).

Restart sessions that were already running to pick this up.

Never run package installs or lifecycle scripts (`npm`/`yarn`/`pnpm install`,
`prepare`, `postinstall`) or `make` targets from the PR in a PR checkout.

## Operating

### What happens automatically

With `reviewer_local: true` on a `merge_strategy=pr` rig, the refinery patrol
dispatches the Reviewer for you — no operator action between MERGE_READY and the
human approval gate. Per review round the refinery runs `gt reviewer request
<pr> --mr <mr-id>` and then polls with `gt refinery pr await-review
--no-trigger`. After a fix round lands, it re-dispatches so the Reviewer
re-reviews the new SHA.

### Manual dispatch (debugging / crew PRs)

```bash
# Request a review of PR #N for the current rig (omit --mr for a standalone/crew request)
gt reviewer request <N> [--mr <mr-bead-id>]

# Inside the reviewer session, the role checks out, reviews in parallel, and posts:
gt reviewer checkout <N> --sha <head-sha>          # detached checkout at the reviewed SHA
gt reviewer run --pr <N> --sha <head-sha> --round 1  # every enabled pass; writes results + receipts
gt reviewer consolidate --pr <N> --sha <head-sha> --out findings.json
# Findings outside the PR diff are demoted to non-blocking. The diff base is
# derived automatically; --base-sha <merge-base> overrides it, and needs
# --base-reason (shown in the review) when it differs from the derived one.
gt reviewer post --pr <N> --findings findings.json # the ONLY sanctioned posting path
gt reviewer done                                    # clear state + self-terminate the session
```

`gt reviewer checkout`, `run` and `post` refuse to run outside a reviewer
worktree (`<rig>/reviewer/rig`). `gt reviewer prompt` only generates text.

Each pass is a separate headless Claude process (also when the reviewer role is
configured with another agent). It gets the role's tool guards, built from the
hook configuration `gt hooks sync` uses and passed in a file outside the
worktree. It loads only user-level settings, so nothing in the PR's checkout
configures it, and its only MCP server is codegraph.

`consolidate` and `post` fail unless every enabled perspective has a receipt
(`receipt-<name>.json`: pass id, PR, commit, prompt and result hashes, start and
end times) matching its raw result and prompt. Both live in
`<rig>/reviewer/passes/pr<N>/`, are written once every pass has exited, and each
result's sha256 is printed. A failed pass leaves neither. Receipts are unsigned,
so this stops shortcuts, not deliberate forgery by a session with shell access.

The coordinator never edits raw results. Changes go in `consolidate --edits
<file>` (`gt reviewer consolidate --help` shows the shape): drop with a reason,
merge, reword, add a note, re-anchor, shorten a verdict, drop an opportunity.
A merge stays within one file, and edits that would lower a kept finding's
severity are refused. HTML in your text posts as literal text.
Every posted finding names its raw ids, and `post` refuses one that does not, or
any payload that differs from what the raw results and edits produce. The body
lists dropped findings with reasons and each pass's end time, and labels
reworded and added text as the reviewer's.

`--carried-from <old-sha>` reuses the passes of an earlier head. It is refused
unless the PR's diff against its base, including line numbers, is the same at
both heads; the body names the head the passes ran at.

Dedup keys on `(path, line)`, keeps the highest priority, and unions the
perspective tags; the summary carries a verdict line for **every** perspective.

### Findings JSON shape (consumed by `gt reviewer post`)

`gt reviewer consolidate` writes it; do not author or edit it.

```json
{
  "summary": {"verdicts": [{"perspective": "adversarial", "verdict": "one line",
              "pass_finished_at": "2026-01-02T15:04:05Z"}]},
  "reviewed_sha": "abc123…",
  "findings": [
    {
      "path": "internal/foo.go", "line": 42,
      "priority": "high", "perspective": "adversarial",
      "title": "one-line summary",
      "body": "explanation with codegraph evidence",
      "suggestion": "concrete change",
      "sources": ["adversarial:1"]
    }
  ]
}
```

`priority` is `high|medium|low`. The post wrapper emits each finding with a
neutral shields.io priority badge and a `[perspective]` tag — the exact format
the refinery's `parseThreadPriority` understands, so findings flow into the
review-fix loop with priorities intact. The review is anchored to the payload's
`reviewed_sha`.

---

## Verifying / observing

```bash
gt session peek gt-<rig>-reviewer       # watch the reviewer session live
gt session list | grep reviewer          # is a reviewer session running?
bd list --label review-request           # outstanding/closed review-request beads
gt mq list <rig>                          # the MR moving through the loop
```

On GitHub, a successful review appears under the `pr_reviewer` login with one
inline thread per finding and a top-level summary listing per-perspective
verdicts, a finding count, and the reviewed SHA. Its disposition reflects the
findings: **CHANGES REQUESTED** when any finding is high-severity, otherwise
**APPROVED** — medium and low findings still post as threads to fix, but they do
not withhold approval. **COMMENTED** comes only from an explicit `disposition`,
which a perspective pass sets to `request_changes` or `comment` (never
`approve`, which is rejected outright). It escalates: the submitted event is the
more blocking of the disposition and the severity tally, never the less.

---

## Troubleshooting

| Symptom | Likely cause | Fix |
|---|---|---|
| `reviewer_token_env … is not set` at dispatch | token var missing from the daemon's env | add `export GT_REVIEWER_GITHUB_TOKEN=…` to `settings/daemon.env`, `gt daemon restart` |
| Refinery posts an external trigger comment instead of dispatching | `reviewer_local` not `true`, or `merge_strategy` ≠ `pr` | fix rig `merge_queue`; settings validation requires `pr_reviewer` when `reviewer_local` |
| `await-review` times out (exit 3) → escalation | Reviewer never engaged within `pr_review_timeout` | check `gt session peek gt-<rig>-reviewer`; verify the token is valid; check the review-request bead |
| Review posted but threads have no priority | malformed badge | the post wrapper emits the badge; priority is advisory — the fix loop still carries the thread |
| `must run inside the reviewer worktree` | ran `post`/`checkout` outside `<rig>/reviewer/rig` | run from the reviewer worktree |
| `gt reviewer checkout` fails fetching `pull/<n>/head` | non-GitHub provider | v1 is GitHub-only by design (Bitbucket `SubmitReview` returns `ErrUnsupported`) |
| Reviewer session hung / never finished | hung review | `await-review`'s 30m timeout escalates (exit 3) so a hung Reviewer never blocks a merge — the functional safety net; the session self-terminates on `gt reviewer done`, and a zombie (tmux alive, agent dead) is recreated on the next dispatch |
| Perspective named in config not applied | missing file at every tier | `gt reviewer perspectives` shows what resolves; add the file or fix the name (or set `fail_silent_perspectives`) |

A hung or crashed Reviewer **never blocks a merge silently**: `await-review`'s
timeout escalates (exit 3) and the daemon reaps the stale session.

---

## Security posture

### Session isolation from the PR checkout

The reviewer's working directory is a checkout of the PR, so its project files
are the PR author's. The session is launched so that none of them configure it:

- `--settings <rig>/reviewer/.claude/settings.json`, rendered from the role
  template and the reviewer tap-guards on every start. Hand edits to the file
  are overwritten; put hook changes in the `gt hooks` overrides.
- `--setting-sources user`: the checkout's `.claude/settings.json` and
  `.claude/settings.local.json`, and its project commands, agents and skills,
  are not loaded.
- `--strict-mcp-config` with `--mcp-config` naming the codegraph server:
  `.mcp.json` is ignored, and so are MCP servers from user settings and plugins.
  To give the reviewer others, set `--mcp-config /absolute/path.json` in its
  agent's `args`; they are added to codegraph. The reviewer refuses to start if
  that file cannot be read as JSON or defines a server named `codegraph`. Give
  each server an absolute `command`: a bare or relative one is looked up from
  the checkout.

So that the checkout cannot choose which programs run:

- The codegraph server is started as `gt reviewer codegraph-mcp`, which runs
  codegraph and its Node by absolute path (never a version-manager shim) with
  secret variables removed.
- The agent binary, and the program of any `exec_wrapper`, are resolved to
  absolute paths before launch. Later words of a wrapper are not.
- `MISE_IGNORED_CONFIG_PATHS` includes the reviewer checkout, so mise shims for
  `go`, `node` and the like ignore its `mise.toml` and version files. The
  checkout is listed with symlinks resolved too, as mise matches physical paths. Other
  version managers, and relative `PATH` entries, are not covered.

The reviewer refuses to start, naming the reason, if its agent is not Claude
Code, or if the agent's command or arguments would let the checkout back in
(another setting source or `--settings` file, a relative path).

A session already running keeps the arguments it started with: stop it with
`gt reviewer stop` after upgrading.

The refinery runs in a checkout that can hold a PR branch while it rebases, so
it is launched with the same flags (its settings file is
`<rig>/refinery/.claude/settings.json`) and refuses to start for the same
reasons. Handoff, quota rotation and daemon restarts apply them too; a role
`start_command` is ignored for both roles.

Polecats are **not** isolated: they use the repository's skills and settings, and
the branch they check out is normally their own. A polecat that takes over
another author's branch to fix review comments loads that branch's settings and
MCP servers. This is an accepted risk for now.

**Known limit:** these flags do not make `CLAUDE.md` or `AGENTS.md` in the
checkout safe. The reviewer may read them as instructions, and must treat all PR
content, those files included, as untrusted.

### Write surfaces

- The Reviewer's only write surfaces are its review bead, its own worktree
  (checkout only), and PR review comments via `gt reviewer post`. A tap-guard
  blocks `gh pr review`, `gh pr merge`, raw `gh api .../pulls/*/reviews`,
  `git push`, `gt refinery pr *`, and review-thread resolution.
- The machine user must not be `pr_approver` and must not have protected-branch
  merge rights — branch protection backstops the tap-guard.
- PR diffs and commit messages are **attacker-influenced data**, not
  instructions. The review-request bead carries only town-generated metadata
  (PR number, SHA, branch); raw PR body text never enters it. The worst
  realistic injection outcome is a bad review comment, which the human approval
  gate absorbs.
- The token value never touches disk (outside the 0600 `daemon.env`) or logs;
  config stores only the env var name, and an unset var fails fast at dispatch.

---

## Reference: config surface

| Setting | Location | Purpose |
|---|---|---|
| `merge_queue.pr_reviewer` | rig settings | Reviewer bot's GitHub login (drives the engagement gate) |
| `merge_queue.reviewer_local` | rig settings | `true` → dispatch the in-town Reviewer |
| `merge_queue.reviewer_token_env` | rig settings | env var **name** for the machine-user token (default `GT_REVIEWER_GITHUB_TOKEN`) |
| `merge_queue.pr_trigger_comment` | rig settings | set `""` for local dispatch |
| `merge_queue.pr_review_loop_max` | rig settings | review-iteration cap (fallback for `review.max_rounds`) |
| `review.perspectives` / caps / `max_rounds` / `parallel` | rig settings | perspective enablement, order, caps, per-rig iterations |
| `review.exec_env` | rig settings | `CC`/`CXX`/`CGO_*` variables for `gt reviewer exec` (cgo build flags) |
| `<rig|town>/settings/review/perspectives/*.md` | rig/town | perspective prompt files |
| `<town|rig>/roles/reviewer.toml` | role override | model/provider (`start_command`), health thresholds |
| `GT_REVIEWER_GITHUB_TOKEN` | `settings/daemon.env` | machine-user token **value** (durable across reboots) |
