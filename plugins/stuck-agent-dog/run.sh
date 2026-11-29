#!/usr/bin/env bash
# stuck-agent-dog/run.sh — Context-aware stuck/crashed agent detection.
#
# SCOPE: Only polecats and deacon. NEVER touches crew, mayor, witness, or refinery.
# The daemon detects; this plugin inspects context before acting.

set -euo pipefail

TOWN_ROOT="${GT_TOWN_ROOT:-$(gt town root 2>/dev/null)}"
RIGS_JSON_PATH="${TOWN_ROOT}/mayor/rigs.json"

log() { echo "[stuck-agent-dog] $*"; }

heartbeat_epoch() {
  local file="$1"
  local ts=""

  ts=$(jq -r '(.timestamp // empty) | sub("\\.[0-9]+Z$"; "Z") | fromdateiso8601? // empty' "$file" 2>/dev/null || true)
  if [ -n "$ts" ]; then
    echo "$ts"
    return 0
  fi

  # Fallback for malformed legacy files: use mtime rather than failing open.
  # GNU stat (-c %Y) first: on GNU, 'stat -f' is filesystem mode and dumps a
  # multi-line "File: ..." block to stdout BEFORE failing, polluting the
  # command substitution and breaking downstream arithmetic (hq-wisp-0vrp).
  # BSD/macOS stat (-f %m) is the fallback.
  stat -c %Y "$file" 2>/dev/null || stat -f %m "$file" 2>/dev/null
}

has_in_progress_work() {
  local locations=("$TOWN_ROOT")
  local rig=""
  local loc=""
  local output=""
  local count=""

  while IFS='|' read -r rig _prefix; do
    [ -z "$rig" ] && continue
    [ -d "$TOWN_ROOT/$rig" ] && locations+=("$TOWN_ROOT/$rig")
  done <<< "$RIG_PREFIX_MAP"

  for loc in "${locations[@]}"; do
    output=$(cd "$loc" && bd list --status=in_progress --json --limit=1 2>/dev/null) || return 0
    count=$(printf '%s' "$output" | jq 'length' 2>/dev/null || echo 1)
    if [ "${count:-1}" -gt 0 ]; then
      return 0
    fi
  done

  return 1
}

# --- Beads resolution helpers -------------------------------------------------
# Plugin scripts may run outside a beads workspace. Resolve hook lookups from
# the target rig workspace, and make missing/inactive rigs
# non-fatal so one bad rig does not abort the dog under `set -e` (hq-9e770).

rig_workdir() {
  local rig="$1"

  if [ -d "$TOWN_ROOT/$rig/mayor/rig" ]; then
    printf '%s\n' "$TOWN_ROOT/$rig/mayor/rig"
    return 0
  fi

  if [ -d "$TOWN_ROOT/$rig" ]; then
    printf '%s\n' "$TOWN_ROOT/$rig"
    return 0
  fi

  return 1
}

# Hook lookups are batched: one `bd list` (plus one wisps query) per rig and
# status instead of a `gt hook show` + `bd show` pair per polecat directory.
# After a town-wide down nearly every session is dead and every dead session
# needs a hook lookup, so a per-polecat process (~5s each) cannot finish inside
# the plugin timeout.
#
# HOOK_MAP holds one tab-separated "location assignee bead_id status" line per
# hooked or in_progress bead. Location is the rig whose DB the row came from, or
# "@town". Fields are emitted with jq @tsv, which escapes tabs and newlines, and
# rows with control characters in any field are dropped, so a bead cannot forge
# another record by what it puts in its assignee. Beads in these two statuses
# are exactly the restartable ones; closed or unhooked work never appears.
HOOK_MAP=""

# Wisps live in their own table that `bd list` cannot see (beads v1.1.0+), so
# hooked formula wisps are read with a constant-predicate query.
WISP_HOOK_SQL="SELECT assignee, id, status FROM wisps WHERE status = 'hooked' AND assignee IS NOT NULL AND assignee <> ''"

# Prints tab-separated hook rows for the JSON array on stdin, tagged with $1.
hook_rows() {
  jq -r --arg loc "$1" '.[]
    | select((.assignee // "") != "")
    | [$loc, .assignee, .id, .status]
    | select(all(.[]; type == "string" and ((explode | any(. < 32 or . == 127)) | not)))
    | @tsv' 2>/dev/null || true
}

load_hook_map() {
  local rig="" dir="" status="" out="" lines="" loc="" tag=""
  local locations=()

  while IFS='|' read -r rig _prefix; do
    [ -z "$rig" ] && continue
    if dir=$(rig_workdir "$rig"); then
      locations+=("$rig|$dir")
    fi
  done <<< "$RIG_PREFIX_MAP"
  # Town beads: convoys hooked for convoy-driver mode live there.
  locations+=("@town|$TOWN_ROOT")

  for loc in "${locations[@]}"; do
    tag="${loc%%|*}"
    dir="${loc#*|}"
    for status in hooked in_progress; do
      if ! out=$(cd "$dir" 2>/dev/null && bd list --status="$status" --json --limit=0 2>/dev/null); then
        log "  WARN: could not list $status beads for $tag; its polecats are not checked"
        continue
      fi
      lines=$(printf '%s' "$out" | hook_rows "$tag")
      [ -n "$lines" ] && HOOK_MAP+="$lines"$'\n'
    done
    if out=$(cd "$dir" 2>/dev/null && bd sql --json "$WISP_HOOK_SQL" 2>/dev/null); then
      lines=$(printf '%s' "$out" | hook_rows "$tag")
      [ -n "$lines" ] && HOOK_MAP+="$lines"$'\n'
    else
      log "  WARN: could not list hooked wisps for $tag; its polecats on wisps are not checked"
    fi
  done
  return 0
}

# Prints "location<TAB>bead_id" for the bead hooked to the given polecat, or
# nothing. Only the polecat's own rig DB and town beads are consulted, and the
# winner follows `gt hook show`: rig hooked, rig in_progress, town hooked, town
# in_progress.
rig_hook_bead() {
  local rig="$1" pcat="$2"

  printf '%s' "$HOOK_MAP" \
    | awk -F'\t' -v rig="$rig" -v a="$rig/polecats/$pcat" '
        $2 == a && ($1 == rig || $1 == "@town") {
          r = ($1 == "@town" ? 2 : 0) + ($4 == "hooked" ? 0 : 1)
          if (best == "" || r < best) { best = r; row = $1 "\t" $3 }
        }
        END { if (best != "") print row }'
}

# Prints the bead's current status, read from the DB its hook row came from.
hook_bead_status() {
  local loc="$1" bead="$2" dir=""

  if [ "$loc" = "@town" ]; then
    dir="$TOWN_ROOT"
  elif ! dir=$(rig_workdir "$loc"); then
    return 0
  fi

  ( cd "$dir" 2>/dev/null && bd show "$bead" --json 2>/dev/null ) \
    | jq -r '.[0].status // empty' 2>/dev/null || true
}

# The hook map is read once, before the per-polecat session checks, so a polecat
# that ran `gt done` since then still looks hooked. Re-read the one bead's status
# before acting on it; a closed bead means the polecat completed normally.
bead_restartable() {
  local session="$1" loc="$2" bead="$3" status=""

  status=$(hook_bead_status "$loc" "$bead")

  case "$status" in
    open|hooked|in_progress) return 0 ;;
    closed) log "  SKIP $session: bead closed (completed normally)" ;;
    "") log "  SKIP $session: hook=$bead status unavailable" ;;
    *) log "  SKIP $session: hook=$bead status=$status not actionable" ;;
  esac
  return 1
}

# gt done exits the session after a deferred or normal completion but leaves
# the hook bead hooked, so a dead session on a hooked bead is not by itself a
# crash. The polecat's agent bead says whether it exited cleanly:
#
#   - exit_type DEFERRED (pushed, awaiting review) or COMPLETED, written by
#     gt done. The witness clears it on its next patrol (DiscoverCompletions ->
#     clearCompletionMetadata), so this only covers the first few minutes.
#   - agent_state idle with last_source_issue equal to the hooked bead. gt done
#     sets both and the witness never clears them; sling moves the state to
#     spawning/working and a new hook no longer matches, so this holds exactly
#     until the polecat is given other work.
#
# Anything else, including a missing agent bead, keeps the polecat reportable.

# Prints the polecat's agent bead as a JSON array, "[]" when there is none. Fails
# when it cannot be read: the bead may carry the restart hold, so the caller
# leaves the polecat alone. bd gives a missing bead and a failed read the same
# stdout, so they are told apart by stderr.
polecat_agent_json() {
  local rig="$1" prefix="$2" pcat="$3" id="" out="" errfile="" rc=0

  if [ "$rig" = "$prefix" ]; then
    id="$prefix-polecat-$pcat"
  else
    id="$prefix-$rig-polecat-$pcat"
  fi

  errfile=$(mktemp) || return 1
  # Agent beads live in the town DB, not the rig's: a lookup from the rig
  # workdir finds no issue.
  if out=$(cd "$TOWN_ROOT" 2>/dev/null && bd show "$id" --json 2>"$errfile"); then
    printf '%s' "$out" | jq -se 'length == 1 and (.[0] | type) == "array"' >/dev/null 2>&1 || rc=1
  elif grep -qF "no issue found matching \"$id\"" "$errfile"; then
    out='[]'
  else
    rc=1
  fi
  rm -f "$errfile"
  [ "$rc" -eq 0 ] || return 1
  printf '%s' "$out"
}

# A polecat whose agent bead carries the restart-hold label is not restarted,
# and its session is left as it is. Arguments: session agent_bead_json.
polecat_restart_held() {
  printf '%s' "$2" | jq -e '.[0].labels // [] | index("restart-hold")' >/dev/null 2>&1 || return 1
  log "  SKIP $1: on restart hold"
}

# Prints the value of a "key: value" line of an agent bead description. Keys are
# matched at line start, as beads.ParseAgentFields does; the last one wins.
agent_field() {
  awk -F: -v want="$1" '{
      key = $1; gsub(/^[ \t]+|[ \t]+$/, "", key)
      if (tolower(key) == want) {
        val = substr($0, index($0, ":") + 1); gsub(/^[ \t]+|[ \t]+$/, "", val)
        found = val
      }
    }
    END { print found }'
}

# Succeeds, after logging a SKIP, when the polecat exited cleanly and is only
# waiting on review. Arguments: session agent_bead_json hook_bead.
polecat_awaiting_review() {
  local session="$1" hook_bead="$3" desc="" exit_type="" state="" source=""

  desc=$(printf '%s' "$2" | jq -r '.[0].description // empty' 2>/dev/null || true)

  # A failed push or MR leaves the same markers as a clean exit (exit_type
  # COMPLETED, agent_state idle, last_source_issue set) but the work may exist
  # only in the worktree, so it stays reportable.
  if [ "$(printf '%s\n' "$desc" | agent_field push_failed)" = "true" ] \
    || [ "$(printf '%s\n' "$desc" | agent_field mr_failed)" = "true" ]; then
    return 1
  fi

  exit_type=$(printf '%s\n' "$desc" | agent_field exit_type)
  case "$exit_type" in
    DEFERRED|COMPLETED)
      log "  SKIP $session: exited $exit_type, awaiting review"
      return 0 ;;
  esac

  state=$(printf '%s\n' "$desc" | agent_field agent_state)
  source=$(printf '%s\n' "$desc" | agent_field last_source_issue)
  if [ "$state" = "idle" ] && [ -n "$source" ] && [ "$source" = "$hook_bead" ]; then
    log "  SKIP $session: finished $hook_bead, awaiting review"
    return 0
  fi
  return 1
}

# --- Enumerate agents ---------------------------------------------------------

log "=== Checking agent health ==="

if [ ! -f "$RIGS_JSON_PATH" ]; then
  log "SKIP: rigs.json not found"
  exit 0
fi

# Build rig_name|prefix mapping
RIG_PREFIX_MAP=$(jq -r '.rigs | to_entries[] | "\(.key)|\(.value.beads.prefix // .key)"' "$RIGS_JSON_PATH" 2>/dev/null)
if [ -z "$RIG_PREFIX_MAP" ]; then
  log "SKIP: no rigs in rigs.json"
  exit 0
fi

# --- Check polecat health ----------------------------------------------------

load_hook_map

CRASHED=()
STUCK=()
HEALTHY=0

while IFS='|' read -r RIG PREFIX; do
  [ -z "$RIG" ] && continue
  POLECAT_DIR="$TOWN_ROOT/$RIG/polecats"
  [ -d "$POLECAT_DIR" ] || continue

  for PCAT_PATH in "$POLECAT_DIR"/*/; do
    [ -d "$PCAT_PATH" ] || continue
    PCAT_NAME=$(basename "$PCAT_PATH")
    SESSION_NAME="${PREFIX}-${PCAT_NAME}"

    if ! tmux has-session -t "$SESSION_NAME" 2>/dev/null; then
      # Session dead — check hook
      HOOK_ROW=$(rig_hook_bead "$RIG" "$PCAT_NAME")
      HOOK_LOC="${HOOK_ROW%%$'\t'*}"
      HOOK_BEAD="${HOOK_ROW#*$'\t'}"

      if [ -n "$HOOK_ROW" ] && bead_restartable "$SESSION_NAME" "$HOOK_LOC" "$HOOK_BEAD"; then
        if ! AGENT_JSON=$(polecat_agent_json "$RIG" "$PREFIX" "$PCAT_NAME"); then
          log "  SKIP $SESSION_NAME: hold unreadable (agent bead read failed)"
        elif ! polecat_restart_held "$SESSION_NAME" "$AGENT_JSON" \
          && ! polecat_awaiting_review "$SESSION_NAME" "$AGENT_JSON" "$HOOK_BEAD"; then
          CRASHED+=("$SESSION_NAME|$RIG|$PCAT_NAME|$HOOK_BEAD")
          log "  CRASHED: $SESSION_NAME (hook=$HOOK_BEAD)"
        fi
      fi
    else
      # Session alive — check process
      PANE_PID=$(tmux list-panes -t "$SESSION_NAME" -F '#{pane_pid}' 2>/dev/null | head -1 || true)
      if [ -n "$PANE_PID" ]; then
        PROC_COMM=$(ps -o comm= -p "$PANE_PID" 2>/dev/null || true)
        if [ -z "$PROC_COMM" ]; then
          # Zombie: process dead, session alive
          HOOK_ROW=$(rig_hook_bead "$RIG" "$PCAT_NAME")
          HOOK_LOC="${HOOK_ROW%%$'\t'*}"
          HOOK_BEAD="${HOOK_ROW#*$'\t'}"
          if [ -n "$HOOK_ROW" ] && bead_restartable "$SESSION_NAME" "$HOOK_LOC" "$HOOK_BEAD"; then
            if ! AGENT_JSON=$(polecat_agent_json "$RIG" "$PREFIX" "$PCAT_NAME"); then
              log "  SKIP $SESSION_NAME: hold unreadable (agent bead read failed)"
            elif ! polecat_restart_held "$SESSION_NAME" "$AGENT_JSON"; then
              STUCK+=("$SESSION_NAME|$RIG|$PCAT_NAME|$HOOK_BEAD|agent_dead")
              log "  ZOMBIE: $SESSION_NAME (pid=$PANE_PID dead, hook=$HOOK_BEAD)"
            fi
          fi
        else
          HEALTHY=$((HEALTHY + 1))
        fi
      else
        HEALTHY=$((HEALTHY + 1))
      fi
    fi
  done
done <<< "$RIG_PREFIX_MAP"

log ""
log "Polecat health: ${#CRASHED[@]} crashed, ${#STUCK[@]} stuck, $HEALTHY healthy"

# --- Check deacon health -----------------------------------------------------

log ""
log "=== Deacon Health ==="

DEACON_SESSION="hq-deacon"
DEACON_ISSUE=""
DEACON_DIVERGENCE=""
DEACON_PROCESS_ALIVE=0

if ! tmux has-session -t "$DEACON_SESSION" 2>/dev/null; then
  log "  CRASHED: Deacon session is dead"
  DEACON_ISSUE="crashed"
else
  DEACON_PID=$(tmux list-panes -t "$DEACON_SESSION" -F '#{pane_pid}' 2>/dev/null | head -1 || true)
  DEACON_COMM=$(ps -o comm= -p "$DEACON_PID" 2>/dev/null || true)
  if [ -z "$DEACON_COMM" ]; then
    log "  ZOMBIE: Deacon process dead (pid=$DEACON_PID), session alive"
    DEACON_ISSUE="zombie"
  else
    log "  Process alive: pid=$DEACON_PID comm=$DEACON_COMM"
    DEACON_PROCESS_ALIVE=1
  fi

  HEARTBEAT_FILE="$TOWN_ROOT/deacon/heartbeat.json"
  if [ -z "$DEACON_ISSUE" ] && [ -f "$HEARTBEAT_FILE" ]; then
    HEARTBEAT_TIME=$(heartbeat_epoch "$HEARTBEAT_FILE" || true)
    NOW=$(date +%s)
    HEARTBEAT_AGE=$(( NOW - ${HEARTBEAT_TIME:-0} ))

    if [ "$HEARTBEAT_AGE" -gt 1200 ]; then
      # Cross-check tmux activity before declaring stuck: heartbeat.json is
      # only ONE of three heartbeat stores (hq-qxl9). A live session with
      # recent activity means the file-write path diverged (e.g. a long
      # turn, or the agent refreshing a different store) — not a stuck
      # Deacon. Escalating that as stuck caused a false-positive storm.
      ACTIVITY_TIME=$(tmux display-message -t "$DEACON_SESSION" -p '#{window_activity}' 2>/dev/null || true)
      case "$ACTIVITY_TIME" in
        ''|*[!0-9]*) ACTIVITY_AGE="" ;;
        *) ACTIVITY_AGE=$(( NOW - ACTIVITY_TIME )) ;;
      esac
      if [ -n "$ACTIVITY_AGE" ] && [ "$ACTIVITY_AGE" -le 1200 ]; then
        log "  DIVERGENCE: heartbeat file stale (${HEARTBEAT_AGE}s) but session active ${ACTIVITY_AGE}s ago — write divergence, not stuck"
        DEACON_DIVERGENCE="heartbeat_write_divergence_${HEARTBEAT_AGE}s_active_${ACTIVITY_AGE}s"
      elif [ "$DEACON_PROCESS_ALIVE" -eq 1 ] && ! has_in_progress_work; then
        log "  SKIP: Deacon heartbeat stale (${HEARTBEAT_AGE}s old) but process is alive and no in_progress work exists"
      else
        log "  STUCK: Deacon heartbeat stale (${HEARTBEAT_AGE}s old, >20m threshold), no recent session activity"
        DEACON_ISSUE="stuck_heartbeat_${HEARTBEAT_AGE}s"
      fi
    else
      log "  OK: Deacon heartbeat ${HEARTBEAT_AGE}s old"
    fi
  fi
fi

# --- Mass death check ---------------------------------------------------------

TOTAL_ISSUES=$(( ${#CRASHED[@]} + ${#STUCK[@]} ))
if [ "$TOTAL_ISSUES" -ge 3 ]; then
  log ""
  log "MASS DEATH: $TOTAL_ISSUES agents down — escalating instead of restarting"
  gt escalate "Mass agent death: $TOTAL_ISSUES agents down" \
    -s CRITICAL 2>/dev/null || true
fi

# --- Take action --------------------------------------------------------------

# Crashed polecats: notify witness to restart
# Note: `"${arr[@]:-}"` expands an empty array to a single empty string under
# `set -u`, which would fire a phantom `RESTART_POLECAT: /` notification (root
# cause of hq-wisp-ekvkez, hq-s8oa8). The `${arr[@]+"${arr[@]}"}` form expands
# to nothing when the array is empty. (Converged to upstream's form during sync;
# equivalent to the fork's prior `[ ${#arr[@]} -gt 0 ]` length guard.)
for ENTRY in ${CRASHED[@]+"${CRASHED[@]}"}; do
  IFS='|' read -r SESSION RIG PCAT HOOK <<< "$ENTRY"
  log "Requesting restart for $RIG/polecats/$PCAT (hook=$HOOK)"
  gt mail send "$RIG/witness" -s "RESTART_POLECAT: $RIG/$PCAT" --stdin <<BODY
Polecat $PCAT crash confirmed by stuck-agent-dog plugin.
hook_bead: $HOOK
action: restart requested
BODY
done

# Zombie polecats: kill zombie session, then request restart
# Same empty-array guard as the CRASHED loop above.
for ENTRY in ${STUCK[@]+"${STUCK[@]}"}; do
  IFS='|' read -r SESSION RIG PCAT HOOK REASON <<< "$ENTRY"
  log "Killing zombie session $SESSION and requesting restart"
  tmux kill-session -t "$SESSION" 2>/dev/null || true
  gt mail send "$RIG/witness" -s "RESTART_POLECAT: $RIG/$PCAT (zombie cleared)" --stdin <<BODY
Polecat $PCAT zombie session cleared by stuck-agent-dog plugin.
hook_bead: $HOOK
reason: $REASON
action: restart requested
BODY
done

# Deacon issues: escalate
if [ -n "$DEACON_ISSUE" ]; then
	log "Escalating deacon issue: $DEACON_ISSUE"
	DEACON_SEVERITY="HIGH"
	DEACON_FINGERPRINT="stuck-agent-dog:deacon:$DEACON_ISSUE"
	case "$DEACON_ISSUE" in
		stuck_heartbeat_*)
			DEACON_SEVERITY="MEDIUM"
			DEACON_FINGERPRINT="stuck-agent-dog:deacon:stuck-heartbeat"
			;;
	esac
	gt escalate "Deacon $DEACON_ISSUE detected by stuck-agent-dog" \
		-s "$DEACON_SEVERITY" \
		--source "plugin:stuck-agent-dog" \
		--fingerprint "$DEACON_FINGERPRINT" 2>/dev/null || true
fi

# --- Report -------------------------------------------------------------------

SUMMARY="Agent health: ${#CRASHED[@]} crashed, ${#STUCK[@]} stuck, $HEALTHY healthy"
[ -n "$DEACON_ISSUE" ] && SUMMARY="$SUMMARY, deacon=$DEACON_ISSUE"
[ -n "$DEACON_DIVERGENCE" ] && SUMMARY="$SUMMARY, deacon=$DEACON_DIVERGENCE (not escalated)"
log ""
log "=== $SUMMARY ==="

_rid="$(bd create "stuck-agent-dog: $SUMMARY" -t chore --ephemeral \
  -l type:plugin-run,plugin:stuck-agent-dog,result:success \
  -d "$SUMMARY" --silent 2>/dev/null)" || true
[ -n "${_rid:-}" ] && bd close "$_rid" --reason "plugin run recorded" >/dev/null 2>&1 || true
