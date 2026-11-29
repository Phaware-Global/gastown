# Running a socket-execution worker

A **worker** is a machine that runs polecat agents for a rig whose execution
backend is `socket` (design: `docs/design/remote-polecat-execution-socket.md`).
The orchestrator keeps everything else — witness, refinery, reviewer, deacon,
mayor, and the control plane — on its own host; only polecats move.

This is the operator runbook. macOS is the supported worker platform today; the
same binary runs under systemd on Linux, but `gt worker service` writes a
launchd job only.

## What has to be on the worker

| Piece | How it gets there | Why |
|---|---|---|
| `gt-worker-client` | `make install` on that machine | the worker service itself |
| `gt`, `bd` | created by `gt worker service install` (symlinks to `gt-proxy-client`) | the agent's control-plane calls; see [Binaries](#binaries) |
| `gt-proxy-client` | `make install` on that machine, then kept current by `push_binaries` | it *is* `gt` and `bd` there |
| agent CLI (e.g. `claude`) | operator-provisioned | licensing and auth are the operator's, not gastown's |
| `git` | operator-provisioned | the worktree is cloned through the session relay |
| Docker | only for `exec_mode: container` | Docker Desktop on macOS |

The orchestrator additionally needs `gt-proxy-server`, which `make install`
places next to `gt`: it is what a worker's `gt` and `bd` call
(`docs/proxy-server.md`). The tmux pane runs `gt worker-attach` in place of the
agent, so on macOS only `gt` needs Local Network access on the orchestrator.
(`gt-worker-attach` is the same launcher as a standalone binary.)

## 0. Run the proxy on the orchestrator

Before enrolling a worker, the proxy has to be running and reachable from it.
First put the name or IP the worker will dial into the proxy's certificate —
it is issued at startup — in `<town>/.runtime/proxy/config.json`:

```json
{ "extra_san_hosts": ["orchestrator.local"] }
```

Then, from inside the town:

```bash
gt proxy service install --listen 0.0.0.0:9876
```

`install` first has the server check the config file, and refuses one it
would not start on. It then loads the job and confirms the server stayed up.
Stop any `gt-proxy-server` started by hand before installing: it holds the
same ports, and the job's server would exit at once.

That installs a launchd job (`com.gastown.proxy`) which runs the installed
`gt-proxy-server` in place, from the town root, and keeps it running across
crashes and reboots. `gt proxy service status` shows its state; logs land in
`<town>/.runtime/proxy/proxy-server.log`. After any change to the config file:

```bash
gt proxy service restart
```

The job's environment holds a `PATH` and nothing else. The `PATH` is captured
from the shell that ran `install`, as the daemon's is, so the `gt` and `bd`
commands the proxy runs for a remote polecat find the same `git`, `gh`, `bd`
and toolchain shims the town's own sessions do; install from a shell where
those resolve. No credentials are passed: proxied commands are started with
`HOME` and `PATH` only, and use the operator account's own `git` and `gh`
sign-in.

## 1. Enroll the machine

On the **orchestrator**:

```bash
gt worker enroll mac-mini-1 --generate-token
```

That prints the worker-side command with a single-use join token. Run it on the
**worker**; it generates the machine key and waits for the orchestrator:

```bash
gt-worker-client enroll \
    -listen 0.0.0.0:9899 \
    -tls-dir ~/Library/Application\ Support/gt-worker/tls \
    -join-token-file /path/to/token
```

Then, back on the **orchestrator**, complete the enrollment by dialing the
waiting worker. This is the step that signs its certificate:

```bash
GT_JOIN_TOKEN=<the token> gt worker enroll mac-mini-1 --address mac-mini-1.local:9899
```

The worker generates its own key — only a CSR crosses the wire — and writes
`machine.crt`, `machine.key`, `worker-ca.crt`, `client-ca.crt` and
`worker-name.txt` into `-tls-dir`.

## 2. Provide agent credentials

Create the agent env file on the worker, mode 0600:

```bash
install -m 600 /dev/null ~/Library/Application\ Support/gt-worker/agent.env
cat >> ~/Library/Application\ Support/gt-worker/agent.env <<'EOF'
ANTHROPIC_API_KEY=sk-…
EOF
```

This file is the **only** sanctioned source of agent credentials: the
orchestrator cannot send them, and it cannot send an endpoint either — a wire
`ANTHROPIC_BASE_URL` is refused, because it would redirect this key. If the
agent needs a non-default endpoint, pin it here alongside the key.

Apart from this file and the session variables the orchestrator sends, a native
agent's environment holds only `HOME`, `PATH`, `LANG`, `TERM` and `TMPDIR` from
the worker's own environment, and `USER` and `LOGNAME` for the account the
worker runs as. A line in the file overrides any of them.

## 3. Install the service

On the worker:

```bash
gt worker service install \
    --listen 0.0.0.0:9899 \
    --proxy-url https://orchestrator.local:9876 \
    --worker-name mac-mini-1 \
    --tls-dir ~/Library/Application\ Support/gt-worker/tls \
    --agent-env-file ~/Library/Application\ Support/gt-worker/agent.env
```

`--proxy-url` is the orchestrator's `gt-proxy-server` **as this machine reaches
it** — not a loopback address, unless the worker and orchestrator are the same
box. The proxy's certificate must carry that hostname or IP: set
`extra_san_hosts` / `extra_san_ips` in `~/gt/.runtime/proxy/config.json` and
restart the proxy (`gt proxy service restart`), because the cert is issued at startup.

Then `gt worker service status`, and `gt worker service restart` after any
config change. Logs land in `<state-dir>/worker.log`.

For a **unix-socket** worker (orchestrator and worker on one machine), pass
`--listen unix:///…/worker.sock` and put the pre-shared token in
`<state-dir>/worker.env` as `GT_WORKER_TOKEN=…` (0600). The job sources that
file, so the token never appears in `ps`.

## 4. Point a rig at it

In the rig's `settings/config.json`:

```json
{
  "execution": {
    "backend": "socket",
    "exec_mode": "native",
    "socket": {
      "address": "mac-mini-1.local:9899",
      "tls": { "mode": "auto", "worker_name": "mac-mini-1" }
    }
  }
}
```

`gt polecat start` in that rig now provisions a session on the worker, and the
pane runs `gt worker-attach` against it.

## Binaries

`gt` and `bd` on a worker are **not** the real binaries: they are
`gt-proxy-client` under those names, forwarding every call to the control plane
(`docs/proxy-server.md`). That is what lets a remote agent run `gt done` or
`bd update` with no town on disk and no credentials of its own.

`gt worker service install` sets this up: it copies `gt-worker-client` and
`gt-proxy-client` into `<state-dir>/bin`, points `gt` and `bd` there as relative
symlinks, and puts that directory **first** on the supervised worker's PATH. The
worker runs out of that directory too. Two consequences worth knowing:

- The bin dir is deliberately **not** the `gt` install dir. On a machine that is
  both orchestrator and worker, the real `gt` lives there and must keep living
  there — the agent gets the shim, your shell keeps the real binary.
- They are copies, because that directory is what the orchestrator refreshes.

The agent reaches the control plane in **relay mode**: it holds no certificate
of its own — the worker's local relay holds the session identity and terminates
mTLS upstream — so `gt` needs only `GT_PROXY_URL`, which the worker sets from
the relay it bound. (`gt-proxy-client` also still supports direct mTLS when
`GT_PROXY_CERT`/`KEY`/`CA` are supplied.)

### Keeping them fresh

You do not re-copy binaries after upgrading the orchestrator. The handshake
carries each side's version, and a worker whose version differs is refreshed
before the next session opens (§4.1 `push_binaries`): `gt-proxy-client` is
installed immediately, and `gt-worker-client` — the running service — is always
staged, then applied the first time that worker is genuinely idle (a session
ending, or the orchestrator's connection closing). A restart would abandon a
polecat mid-work, so the worker never takes one while it is being talked to.

`gt worker push-binaries <rig>` does it on demand. Use it when you want the
transfer to happen before someone starts a polecat, or when you need to see the
reason it is being skipped: the automatic path logs failures and carries on
(a version bump must never fail a polecat start), while the command reports them.

A worker on a different OS/architecture than the orchestrator is **refused**
rather than pushed to — this orchestrator only has its own platform's binaries,
and installing one the worker cannot execute is worse than leaving it stale.
Upgrade such a worker in place with `make install` there.

### Code signing (macOS)

On a worker, `gt-worker-client` is the long-lived process macOS attributes the
agent's file access to — the agent, `git` and every build tool are its
children. Privacy (TCC) grants are keyed to a binary's signature, and an
unsigned build has a different code hash every time, so each new binary
invalidates the grants and `tccd` re-evaluates it on every access. Give the
worker a stable signature the same way `gt` gets one (`docs/INSTALLING.md`):

1. Install on the worker with an identity. This signs `gt-worker-client`,
   `gt-proxy-client`, `gt-worker-attach` and `gt-proxy-server` as
   `com.gastown.<binary>`, and fails without replacing anything if signing
   fails:

   ```bash
   make install GT_CODESIGN_IDENTITY=gt-local
   ```

   `gt worker service install` copies those binaries into `<state-dir>/bin`
   byte for byte, so the copies keep the signature.

2. Tell the service to keep it across pushes:

   ```bash
   gt worker service install … --codesign-identity gt-local
   ```

   A pushed binary is built on the orchestrator, so it arrives with the
   orchestrator's signature (or none). With `--codesign-identity` the worker
   re-signs it with its **own** identity, as `com.gastown.<binary>`, while it
   is still staged. If that signing fails the push is refused and the
   installed binary stays, which `gt worker push-binaries <rig>` reports.
   Without the flag, pushed binaries are installed as received.

The identity lives in the worker's login keychain and never leaves the machine.
The service runs as a LaunchAgent in the GUI session, which is where the login
keychain is available; allow `codesign` to use the key without a prompt, as
described in `docs/INSTALLING.md`. Signing is given 60 seconds: a locked
keychain or a permission prompt refuses the push instead of hanging it.

A prompt-free key is not an access boundary. Any process running as this user
can then sign a binary as `com.gastown.<binary>` that inherits the privacy
grants of the one it replaces, and on a worker that includes a native-mode
agent, which handles untrusted repository content. Grant Full Disk Access to
`gt-worker-client` only on workers where that is acceptable, or run agents in
container mode.

### Container mode

A work container is a **Linux** container even when the worker is a Mac, so its
`gt`/`bd` cannot be the worker's own binaries. The worker reports what its docker
daemon runs, the orchestrator pushes that platform's `gt-proxy-client` alongside
the worker's own, and container preparation injects it into the mounted `/opt/gt`
as `gt` and `bd`, links them onto `PATH` inside the container, and sets
`GT_PROXY_RELAY=1` (a container's relay is the bridge gateway, not loopback).

That means the orchestrator needs Linux artifacts even in an all-Mac setup:

```bash
make dist    # darwin/arm64, darwin/amd64, linux/amd64, linux/arm64
```

`make install` keeps this machine's own platform current on its own; `make dist`
is what you run when a worker — or a work container — is a different platform
from the orchestrator. A platform with no artifacts is refused with a message
naming it, rather than shipping a binary that cannot execute there.

The agent CLI is different in kind and stays operator-installed: its version,
licensing and auth are the operator's decision.

## Where a remote polecat's work goes

The worker's clone is on the polecat's work branch, and the host keeps its own
worktree for the polecat checked out on that same branch, at its start point.
The host worktree never receives the agent's files. Instead:

- The session's clone is configured so that `git push origin` sends the branch
  to `refs/remote-work/<branch>` in the rig repo on the host. `gt done` on the
  worker does this push first and refuses to continue if it fails, or if
  tracked files have uncommitted changes.
- A push aimed at `refs/heads/<branch>` is refused, because the host has that
  branch checked out.
- A session that is provisioned again (after a worker restart, say) starts from
  its work ref, so pushed work is not lost with the clone.

Commits in a work ref that origin does not hold count as the polecat's unpushed
work everywhere the host asks that question, although its worktree is clean:

- The witness's recovery, zombie and push-failure checks, `gt doctor`'s stalled
  polecat check and the cleanup status all report them.
- Removing the polecat publishes the work ref to origin as the branch (hooks
  disabled, nothing checked out) after the same commit checks a local branch
  gets, and then deletes the work ref. If that cannot be done it is refused.
  This includes `gt polecat nuke`, which preserves work before it destroys
  the polecat: it publishes a remote polecat's commits too, with hooks
  disabled. `--discard-unpushed` applies only when publishing is not
  possible, and then deletes the work ref unpublished. To keep a worker's
  commits off origin altogether, delete the work ref by hand before removing
  the polecat.
- `gt polecat gc` prunes a work ref that no polecat owns once origin holds all
  of its commits. One that is the only copy of its work is kept and named, for
  an operator to inspect and publish or delete by hand.

Host-side `gt done` completes a remote polecat from that work ref, without
checking it out:

- It is in remote mode when the rig's own execution settings name a remote
  backend and the session is a polecat. Nothing in the request selects it.
- It refuses if nothing has been pushed to the work ref.
- It publishes the work ref to origin as the polecat branch, from the host,
  with client-side hooks disabled, then verifies the branch tip, and creates or
  updates the pull request or merge request exactly as for a local polecat.
  With the direct merge strategy the push goes to the default branch and the
  rig's own pre-push hook still runs, from the host worktree, which never
  holds the worker's files.
- Auto-rebase onto the target, overlay stripping and submodule pushes are
  skipped: they rewrite a worktree, and the work is not in one on the host. A
  branch that is behind its target is rebased on the worker and pushed again;
  the staleness check and the merge-request guards read the work ref.
- When the run succeeds (push and merge request both), the host deletes the
  work ref together with the polecat's local branch, provided origin holds
  every commit the ref points at. The branch on origin is then the record of
  the work. If anything fails, or the worker pushed more in the meantime, the
  work ref is kept.
- A review fix is published to the PR's head branch, whether or not that is the
  polecat's own, because the worker cannot push to it. The PR and branch come
  from a record `gt sling --review-pr --review-branch` writes on the host
  (`<rig>/.runtime/review-dispatch/`), not from the bead, which the agent can
  edit. It is refused when there is no record for the bead, the bead's
  `review_pr` disagrees with it, the bead is not assigned to the polecat, or
  GitHub does not report that PR open with that head branch. Only a
  fast-forward is made, never to a fork, a protected or the default branch. A
  refused fix stays in the work ref: rebase it onto the PR branch on the worker
  and run `gt done` again.
- The record authorizes one publish, for that bead, polecat and PR head, for 24
  hours; the publish, a later dispatch of the bead or to the polecat, and its
  removal drop it. After that, dispatch again. A retry needs none when the open or merged PR's head
  already is the work: nothing is pushed.
- If the host worktree is detached, the branch comes from the polecat's own
  work refs: the one named for the bead, else the dispatched review branch,
  else, for a review fix, the only one. An ambiguous choice is refused.

A polecat that keeps working on the same branch afterwards, for a review fix,
must start from a newly provisioned session: that session takes the branch's
current tip from the host and pushes a fresh work ref.

The publish, the verification and the pull request run inside one proxied
`gt done`, so they must fit in the proxy's `exec_timeout`.

## Restarts and orphans

A worker restart does not preserve running sessions. The orchestrator reports
them orphaned, reaps them, and re-provisions — a polecat's work survives in its
checkpoint ref, but the agent is restarted. Session re-adoption across a worker
restart is a later phase, so prefer restarting a worker while no polecat is
attached.
