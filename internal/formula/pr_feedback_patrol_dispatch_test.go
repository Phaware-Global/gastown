package formula

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// patrolStepBlocks returns the bash blocks of one step of the PR feedback patrol.
func patrolStepBlocks(t *testing.T, stepID string) []string {
	t.Helper()
	content, err := GetEmbeddedFormulaContent("mol-pr-feedback-patrol")
	if err != nil {
		t.Fatal(err)
	}
	f, err := Parse(content)
	if err != nil {
		t.Fatal(err)
	}
	var blocks []string
	for _, step := range f.Steps {
		if step.ID != stepID {
			continue
		}
		for _, m := range regexp.MustCompile("(?s)```bash\n(.*?)```").FindAllStringSubmatch(step.Description, -1) {
			blocks = append(blocks, m[1])
		}
	}
	if len(blocks) == 0 {
		t.Fatalf("step %s has no bash blocks", stepID)
	}
	return blocks
}

// Settings the dispatch tests substitute into the formula: a cap of 2 unclosed
// patrol beads, and a backoff of 100s doubling to a 1000s cap, halting at 3 failures.
const (
	testNow     = 1000000
	testBackoff = 100
)

// runPatrolBlock runs a block with stub bd, gt and date on PATH, and returns its
// output and the calls made. The stubs keep beads as files in $FIX/beads: the
// first line is the status, the others the labels. The bd stub, as bd 1.1.0 does,
// prints a text line when --json is absent. $BD_BASE is the number of unclosed
// patrol beads other than the ones in $FIX/beads, $BD_FAIL fails every bd list,
// $BD_FAIL_COUNT only the patrol-wide count, $BD_FAIL_UPDATE every bd update,
// $GT_FAIL gt sling, $GT_FAIL_ESCALATE gt escalate, and $NOW is the clock.
func runPatrolBlock(t *testing.T, shell, dir, block string, env ...string) (output, calls string) {
	t.Helper()
	for _, tool := range []string{shell, "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	bin := t.TempDir()
	for name, body := range map[string]string{
		"bd": `#!/bin/sh
mkdir -p "$FIX/beads"
case "$1" in
  list)
    [ -z "$BD_FAIL" ] || exit 1
    case "$*" in *--status*) echo "bd list filtered by status" >&2; exit 1 ;; esac
    case "$*" in *--json*) ;; *) echo "No issues found."; exit 0 ;; esac
    want=; prev=
    for a in "$@"; do
      [ "$prev" != --label ] || want="$want $a"
      prev=$a
    done
    perpr=
    case "$*" in *pr-num-*) perpr=1 ;; *) [ -z "$BD_FAIL_COUNT" ] || exit 1 ;; esac
    out=
    for f in "$FIX"/beads/*; do
      [ -e "$f" ] || continue
      [ "$(head -1 "$f")" != closed ] || continue
      ok=1
      for l in $want; do tail -n +2 "$f" | grep -qx -- "$l" || ok=; done
      [ -n "$ok" ] || continue
      out="$out$(jq -nc --arg id "$(basename "$f")" --arg st "$(head -1 "$f")" \
        --arg labels "$(tail -n +2 "$f")" \
        '{id: $id, status: $st, labels: ($labels | split("\n") | map(select(. != "")))}')
"
    done
    if [ -z "$perpr" ]; then
      i=0
      while [ "$i" -lt "${BD_BASE:-0}" ]; do
        out="$out"'{"id":"gt-base","status":"hooked","labels":[]}
'
        i=$((i+1))
      done
    fi
    printf '%s' "$out" | jq -s . ;;
  create)
    case " $* " in *" --silent "*) ;; *) echo "Created issue: gt-new" ;; esac
    n=$(( $(cat "$FIX/seq" 2>/dev/null || echo 0) + 1 )); echo $n > "$FIX/seq"
    id=gt-new$n
    echo open > "$FIX/beads/$id"
    prev=
    for a in "$@"; do
      if [ "$prev" = --label ]; then
        echo "$a" >> "$FIX/beads/$id"
        case "$a" in pr-type-*) echo "$a" >> "$FIX/calls" ;; esac
      fi
      prev=$a
    done
    echo "$id" ;;
  update)
    [ -z "$BD_FAIL_UPDATE" ] || exit 1
    f="$FIX/beads/$2"; shift 2
    while [ $# -gt 0 ]; do
      case "$1" in
        --add-label) echo "$2" >> "$f" ;;
        --remove-label) grep -vx -- "$2" "$f" > "$f.tmp"; mv "$f.tmp" "$f" ;;
      esac
      shift 2
    done ;;
  close)
    echo "bd close $2" >> "$FIX/calls" ;;
esac
`,
		"gt": `#!/bin/sh
case "$1" in
  sling)
    echo "gt $*" >> "$FIX/calls"
    [ -z "$GT_FAIL" ] || exit 1
    sed -i.bak '1s/.*/hooked/' "$FIX/beads/$2"; rm -f "$FIX/beads/$2.bak" ;;
  escalate)
    echo "gt escalate" >> "$FIX/calls"
    echo "$*" >> "$FIX/escalations"
    [ -z "$GT_FAIL_ESCALATE" ] || exit 1 ;;
esac
`,
		"date": "#!/bin/sh\n[ \"$1\" = +%s ] && { echo \"${NOW:-" + strconv.Itoa(testNow) + "}\"; exit 0; }\nexec /bin/date \"$@\"\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := strings.NewReplacer(
		"<PATROL_DIR printed by list-open-prs>", dir,
		"{{rig}}", "app",
		"{{patrol_label}}", "patrol",
		"{{max_open_beads}}", "2",
		"{{sling_backoff_base_seconds}}", strconv.Itoa(testBackoff),
		"{{sling_backoff_cap_seconds}}", "1000",
		"{{sling_max_failures}}", "3",
	).Replace(block)
	cmd := exec.Command(shell, "-c", script)
	cmd.Env = append(append(os.Environ(), "FIX="+dir,
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH")), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s\n%s", err, out, script)
	}
	b, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(out), string(b)
}

// patrolBead returns a bead's lines from the stub store: its status, then labels.
func patrolBead(t *testing.T, dir, id string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "beads", id))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func TestPRFeedbackPatrolDispatch(t *testing.T) {
	blocks := patrolStepBlocks(t, "dispatch-work")
	if len(blocks) != 1 {
		t.Fatalf("dispatch-work has %d bash blocks, want the dispatch loop alone", len(blocks))
	}
	loop := blocks[0]
	const both = `{"type":"review-feedback","number":7,"url":"u","title":"t","checks":[],"feedback":[]}
{"type":"ci-failure","number":7,"url":"u","title":"t","checks":["lint"]}
`
	const reviewOnly = `{"type":"review-feedback","number":7,"url":"u","title":"t","checks":[],"feedback":[]}
`
	const (
		review   = "pr-type-review-feedback\ngt sling gt-new1 app\n"
		ci       = "pr-type-ci-failure\ngt sling gt-new2 app\n"
		resling  = "gt sling gt-new1 app\n"
		escalate = "gt escalate\n"
	)

	setup := func(t *testing.T, findings string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "patrol-findings.txt"), []byte(findings), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	// seed stores a bead for PR 7's review feedback in the stub store.
	seed := func(t *testing.T, dir, id string, lines ...string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, "beads"), 0o700); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, "patrol", "pr-num-7", "pr-type-review-feedback")
		if err := os.WriteFile(filepath.Join(dir, "beads", id), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// cycle runs the loop once and returns the calls of that run alone.
	cycle := func(t *testing.T, shell, dir string, env ...string) (out, calls string) {
		t.Helper()
		if err := os.Remove(filepath.Join(dir, "calls")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return runPatrolBlock(t, shell, dir, loop, env...)
	}
	has := func(lines []string, want ...string) bool {
		for _, w := range want {
			found := false
			for _, l := range lines {
				found = found || l == w
			}
			if !found {
				return false
			}
		}
		return true
	}
	retryAt := func(delay int) string { return "sling-retry-" + strconv.Itoa(testNow+delay) }

	for _, shell := range []string{"bash", "zsh"} {
		// The test cap is 2 unclosed patrol beads.
		for _, tc := range []struct{ name, env, calls, out string }{
			{"no existing beads", "", review + ci, ""},
			{"failed dedup lookup dispatches nothing", "BD_FAIL=1", "", ""},
			{"failed count dispatches nothing", "BD_FAIL_COUNT=1", "", "cannot count patrol beads"},
			{"at the cap", "BD_BASE=2", "", "2 unclosed patrol beads"},
			// The count is taken before each bead, so a cycle that starts
			// under the cap stops at it.
			{"one under the cap creates exactly one", "BD_BASE=1", review, "2 unclosed patrol beads"},
			// A failed sling keeps its bead: nothing is closed, and the PR
			// is not dispatched again before the backoff is over.
			{"failed sling keeps its bead", "GT_FAIL=1", review + ci, "next try in 100s"},
		} {
			t.Run(shell+"/"+tc.name, func(t *testing.T) {
				out, calls := runPatrolBlock(t, shell, setup(t, both), loop, tc.env)
				if calls != tc.calls {
					t.Errorf("calls = %q, want %q\n%s", calls, tc.calls, out)
				}
				if !strings.Contains(out, tc.out) {
					t.Errorf("output = %q, want %q", out, tc.out)
				}
			})
		}

		t.Run(shell+"/dedup is per type", func(t *testing.T) {
			dir := setup(t, both)
			seed(t, dir, "gt-old", "hooked") // a slung review bead
			out, calls := runPatrolBlock(t, shell, dir, loop)
			if want := "pr-type-ci-failure\ngt sling gt-new1 app\n"; calls != want {
				t.Errorf("calls = %q, want %q\n%s", calls, want, out)
			}
		})

		t.Run(shell+"/repeated failure creates no new bead and backs off", func(t *testing.T) {
			dir := setup(t, reviewOnly)
			out, calls := cycle(t, shell, dir, "GT_FAIL=1")
			if calls != review {
				t.Fatalf("first cycle calls = %q, want %q\n%s", calls, review, out)
			}
			if got := patrolBead(t, dir, "gt-new1"); !has(got, "open", "sling-failures-1", retryAt(100)) {
				t.Errorf("bead = %q, want open with failure 1 and retry at +100s", got)
			}

			// Inside the backoff: no new bead, no sling.
			out, calls = cycle(t, shell, dir, "GT_FAIL=1", "NOW="+strconv.Itoa(testNow+99))
			if calls != "" || !strings.Contains(out, "backing off") {
				t.Errorf("cycle inside backoff: calls = %q\n%s", calls, out)
			}

			// After it: the same bead is slung again, and the wait doubles.
			out, calls = cycle(t, shell, dir, "GT_FAIL=1", "NOW="+strconv.Itoa(testNow+100))
			if calls != resling {
				t.Errorf("retry calls = %q, want %q\n%s", calls, resling, out)
			}
			got := patrolBead(t, dir, "gt-new1")
			if !has(got, "open", "sling-failures-2", "sling-retry-"+strconv.Itoa(testNow+300)) ||
				has(got, "sling-failures-1", retryAt(100)) {
				t.Errorf("bead = %q, want failure 2 retrying at +300s and the old labels replaced", got)
			}
			if _, err := os.Stat(filepath.Join(dir, "beads", "gt-new2")); err == nil {
				t.Error("a second bead was created")
			}
		})

		t.Run(shell+"/backoff stops growing at the cap", func(t *testing.T) {
			dir := setup(t, reviewOnly)
			seed(t, dir, "gt-new1", "open", "sling-failures-2", retryAt(0))
			// The test halts at 3 failures; raise the limit to reach the cap.
			loopCap := strings.ReplaceAll(loop, "{{sling_max_failures}}", "9")
			runPatrolBlock(t, shell, dir, loopCap, "GT_FAIL=1")
			if got := patrolBead(t, dir, "gt-new1"); !has(got, "sling-failures-3", retryAt(400)) {
				t.Errorf("bead = %q, want failure 3 waiting 400s", got)
			}
			now := 9999999
			for i := 4; i <= 6; i++ {
				now += 5000
				runPatrolBlock(t, shell, dir, loopCap, "GT_FAIL=1", "NOW="+strconv.Itoa(now))
			}
			if got := patrolBead(t, dir, "gt-new1"); !has(got, "sling-failures-6", "sling-retry-"+strconv.Itoa(now+1000)) {
				t.Errorf("bead = %q, want failure 6 waiting the 1000s cap", got)
			}
		})

		t.Run(shell+"/recovery slings the same bead", func(t *testing.T) {
			dir := setup(t, reviewOnly)
			cycle(t, shell, dir, "GT_FAIL=1")
			out, calls := cycle(t, shell, dir, "NOW="+strconv.Itoa(testNow+100))
			if calls != resling {
				t.Fatalf("recovery calls = %q, want %q\n%s", calls, resling, out)
			}
			got := patrolBead(t, dir, "gt-new1")
			if got[0] != "hooked" || len(got) != 4 {
				t.Errorf("bead = %q, want hooked with only its three dedup labels", got)
			}
			// A slung bead is being handled like any other.
			if _, calls = cycle(t, shell, dir, "NOW="+strconv.Itoa(testNow+99999)); calls != "" {
				t.Errorf("slung bead dispatched again: %q", calls)
			}
		})

		t.Run(shell+"/halts and escalates once", func(t *testing.T) {
			dir := setup(t, reviewOnly)
			now := testNow
			if _, calls := cycle(t, shell, dir, "GT_FAIL=1"); calls != review {
				t.Fatalf("calls = %q", calls)
			}
			for _, wait := range []int{100, 200} {
				now += wait
				cycle(t, shell, dir, "GT_FAIL=1", "NOW="+strconv.Itoa(now))
			}
			got := patrolBead(t, dir, "gt-new1")
			if !has(got, "open", "sling-failures-3", "sling-halted", "sling-escalated") {
				t.Errorf("bead = %q, want halted and escalated", got)
			}
			for _, l := range got {
				if strings.HasPrefix(l, "sling-retry-") {
					t.Errorf("halted bead still has %s", l)
				}
			}
			b, _ := os.ReadFile(filepath.Join(dir, "escalations"))
			if n := strings.Count(string(b), "\n"); n != 1 || !strings.Contains(string(b), "PR #7 (review-feedback)") ||
				!strings.Contains(string(b), "gt-new1") {
				t.Errorf("escalations = %q, want exactly one for PR #7 and gt-new1", b)
			}
			// Later cycles, however late, neither sling nor escalate.
			for _, later := range []int{1000, 100000, 10000000} {
				out, calls := cycle(t, shell, dir, "GT_FAIL=1", "NOW="+strconv.Itoa(now+later))
				if calls != "" || !strings.Contains(out, "halted") {
					t.Errorf("cycle %d after the halt: calls = %q\n%s", later, calls, out)
				}
			}
		})

		t.Run(shell+"/failed escalation is tried again", func(t *testing.T) {
			dir := setup(t, reviewOnly)
			seed(t, dir, "gt-new1", "open", "sling-failures-2", retryAt(0))
			_, calls := cycle(t, shell, dir, "GT_FAIL=1", "GT_FAIL_ESCALATE=1")
			if calls != resling+escalate {
				t.Fatalf("calls = %q, want a sling and an escalation", calls)
			}
			if got := patrolBead(t, dir, "gt-new1"); has(got, "sling-escalated") || !has(got, "sling-halted") {
				t.Errorf("bead = %q, want halted and not escalated", got)
			}
			// The next cycle escalates without slinging, then never again.
			if _, calls = cycle(t, shell, dir, "GT_FAIL=1"); calls != escalate {
				t.Errorf("calls = %q, want only the escalation", calls)
			}
			if _, calls = cycle(t, shell, dir, "GT_FAIL=1"); calls != "" {
				t.Errorf("calls = %q, want none after the escalation", calls)
			}
		})

		t.Run(shell+"/retry is not held back by the cap", func(t *testing.T) {
			dir := setup(t, reviewOnly)
			seed(t, dir, "gt-new1", "open", "sling-failures-1", retryAt(0))
			out, calls := cycle(t, shell, dir, "BD_BASE=5")
			if calls != resling {
				t.Errorf("calls = %q, want %q\n%s", calls, resling, out)
			}
		})

		t.Run(shell+"/closing a halted bead dispatches the PR again", func(t *testing.T) {
			dir := setup(t, reviewOnly)
			seed(t, dir, "gt-old", "open", "sling-failures-3", "sling-halted", "sling-escalated")
			if _, calls := cycle(t, shell, dir); calls != "" {
				t.Fatalf("halted bead dispatched: %q", calls)
			}
			seed(t, dir, "gt-old", "closed", "sling-failures-3", "sling-halted", "sling-escalated")
			if _, calls := cycle(t, shell, dir); calls != "pr-type-review-feedback\ngt sling gt-new1 app\n" {
				t.Errorf("calls = %q, want a new bead slung", calls)
			}
		})

		t.Run(shell+"/failure that cannot be recorded is reported", func(t *testing.T) {
			dir := setup(t, reviewOnly)
			out, _ := cycle(t, shell, dir, "GT_FAIL=1", "BD_FAIL_UPDATE=1")
			if !strings.Contains(out, "could not record the failure on gt-new1") {
				t.Errorf("output = %q", out)
			}
		})
	}
}

func TestPRFeedbackPatrolFindsFailedChecks(t *testing.T) {
	const prs = `[
{"number":1,"url":"u1","title":"t","statusCheckRollup":[
 {"__typename":"CheckRun","name":"unit","status":"COMPLETED","conclusion":"FAILURE"},
 {"__typename":"CheckRun","name":"slow","status":"COMPLETED","conclusion":"TIMED_OUT"},
 {"__typename":"CheckRun","name":"boot","status":"COMPLETED","conclusion":"STARTUP_FAILURE"},
 {"__typename":"CheckRun","name":"ok","status":"COMPLETED","conclusion":"SUCCESS"},
 {"__typename":"StatusContext","context":"ci/legacy","state":"ERROR"},
 {"__typename":"StatusContext","context":"ci/old","state":"FAILURE"}]},
{"number":2,"url":"u2","title":"t","statusCheckRollup":[
 {"__typename":"CheckRun","name":"running","status":"IN_PROGRESS","conclusion":""},
 {"__typename":"CheckRun","name":"dropped","status":"COMPLETED","conclusion":"CANCELLED"},
 {"__typename":"StatusContext","context":"ci/ok","state":"SUCCESS"}]},
{"number":3,"url":"u3","title":"t","statusCheckRollup":null}
]`
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "open-prs-filtered.json"), []byte(prs), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, block := range patrolStepBlocks(t, "check-ci-status") {
		runPatrolBlock(t, "bash", dir, block)
	}
	got, err := os.ReadFile(filepath.Join(dir, "patrol-findings.txt"))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"ci-failure","number":1,"url":"u1","title":"t","checks":["unit","slow","boot","ci/legacy","ci/old"]}` + "\n"
	if string(got) != want {
		t.Errorf("findings = %s, want %s", got, want)
	}
}
