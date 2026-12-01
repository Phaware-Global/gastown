package formula

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// patrolBlocks returns the bash blocks of one step of the PR feedback patrol.
func patrolBlocks(t *testing.T, stepID string) []string {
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

// runPatrolBlock runs a block with stub bd and gt on PATH, and returns its output
// and the dispatch calls made. The bd stub lists $BD_LIST, or, as bd 1.1.0 does,
// prints a text line when --json is absent. $BD_OWNED names a label that has an
// existing bead.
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
case "$1" in
  list)
    [ -z "$BD_FAIL" ] || exit 1
    case "$*" in *--status*) echo "bd list filtered by status" >&2; exit 1 ;; esac
    case "$*" in *--json*) ;; *) echo "No issues found."; exit 0 ;; esac
    if [ -n "$BD_OWNED" ]; then
      case "$*" in *"$BD_OWNED"*) echo '[{"id":"gt-old"}]'; exit 0 ;; esac
    fi
    echo "${BD_LIST:-[]}" ;;
  create)
    case " $* " in *" --silent "*) ;; *) echo "Created issue: gt-new" ;; esac
    while [ $# -gt 0 ]; do
      case "$1" in pr-type-*) echo "$1" >> "$FIX/calls" ;; esac
      shift
    done
    echo gt-new ;;
esac
`,
		"gt": "#!/bin/sh\necho \"gt $*\" >> \"$FIX/calls\"\n",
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

func TestPRFeedbackPatrolDispatch(t *testing.T) {
	blocks := patrolBlocks(t, "dispatch-work")
	if len(blocks) != 2 {
		t.Fatalf("dispatch-work has %d bash blocks, want safety valve and loop", len(blocks))
	}
	valve, loop := blocks[0], blocks[1]
	const findings = `{"type":"review-feedback","number":7,"url":"u","title":"t","checks":[],"feedback":[]}
{"type":"ci-failure","number":7,"url":"u","title":"t","checks":["lint"]}
`
	const review = "pr-type-review-feedback\ngt sling gt-new app\n"
	const ci = "pr-type-ci-failure\ngt sling gt-new app\n"

	for _, shell := range []string{"bash", "zsh"} {
		for _, tc := range []struct{ name, env, calls string }{
			{"no existing beads", "", review + ci},
			{"dedup is per type", "BD_OWNED=pr-type-ci-failure", review},
			{"failed lookup dispatches nothing", "BD_FAIL=1", ""},
		} {
			t.Run(shell+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, "patrol-findings.txt"), []byte(findings), 0o600); err != nil {
					t.Fatal(err)
				}
				out, calls := runPatrolBlock(t, shell, dir, loop, tc.env)
				if calls != tc.calls {
					t.Errorf("calls = %q, want %q\n%s", calls, tc.calls, out)
				}
			})
		}

		for _, tc := range []struct{ name, env, want string }{
			{"empty list", "", ""},
			{"at the limit", "BD_LIST=[{},{}]", "2 unclosed patrol beads"},
			{"failed lookup", "BD_FAIL=1", "cannot count patrol beads"},
		} {
			t.Run(shell+"/safety valve/"+tc.name, func(t *testing.T) {
				out, _ := runPatrolBlock(t, shell, t.TempDir(), valve, tc.env)
				if (tc.want == "" && out != "") || !strings.Contains(out, tc.want) {
					t.Errorf("output = %q, want %q", out, tc.want)
				}
			})
		}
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
	for _, block := range patrolBlocks(t, "check-ci-status") {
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
