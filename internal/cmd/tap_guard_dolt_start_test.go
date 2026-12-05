package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMatchesDoltServerStart(t *testing.T) {
	blocked := []string{
		"bd dolt start",
		"  bd dolt start  ",
		"bd dolt restart",
		"/Users/agent/.local/bin/bd dolt start",
		"cd /Users/agent/gt/deacon && bd dolt start",
		"cd /x; bd dolt start",
		"bd dolt status || bd dolt start",
		"(bd dolt start)",
		"echo hi\nbd dolt start",
		"nohup bd dolt start &",
		"BEADS_DIR=/x bd dolt start",
		"env FOO=1 bd dolt start",
		"bd --db /x/.beads dolt start",
		"bd -v dolt start",
		"sh -c 'bd dolt start'",
		`bash -lc "bd dolt start"`,
		"if ! gt dolt status; then bd dolt start; fi",
		"dolt sql-server",
		"dolt sql-server --port 3307",
		"nohup dolt sql-server > /tmp/dolt.log 2>&1 &",
		"cd ~/gt/.dolt-data && dolt --data-dir=. sql-server",
		"/opt/homebrew/bin/dolt sql-server",
		"sudo dolt sql-server",
		// Quotes that run code: a shell -c script and a substitution.
		`bash -c "cd /x && bd dolt start"`,
		"bash -c $'bd dolt start'",
		`sh -c 'echo "x"; dolt sql-server'`,
		`bash -c "bash -c 'bd dolt start'"`,
		`echo "$(bd dolt start)"`,
		"echo \"`bd dolt start`\"",
		`echo "ok: $(cd /x && dolt sql-server)"`,
		// Quoted data before a real start command.
		`gt mail send mayor/ -s "hi; there" && bd dolt start`,
		`bd --db "/x/.beads" dolt start`,
		`echo 'it'"'"'s' ; bd dolt start`,
		"bd create --title \"x\"\nbd dolt start",
		// Here-strings and arithmetic << are not heredocs: the lines after
		// them still run.
		"cat <<< hello\nbd dolt start",
		"echo $((1 << 2))\nbd dolt start",
		"x=$((1<<3)); bd dolt start",
		"read -r x <<<\"$y\"\ndolt sql-server",
		// Compound-command and wrapper prefixes.
		"if bd dolt start; then echo up; fi",
		"! bd dolt start",
		"{ bd dolt start; }",
		"while true; do bd dolt start; done",
		"timeout 5 bd dolt start",
		"timeout -s KILL 5 dolt sql-server",
		"nice bd dolt start",
		"nice -n 10 dolt sql-server",
		"echo bd | xargs -I{} bd dolt start",
		"xargs bd dolt start",
		"/usr/bin/env bd dolt start",
		"/usr/bin/env -i FOO=1 dolt sql-server",
		"command bd dolt start",
		"FOO=1 BAR=2 timeout 5 nice -n 5 bd dolt start",
		"stdbuf -oL dolt sql-server",
		"flock /tmp/l bd dolt start",
		"runuser -u nobody -- bd dolt start",
		// -c scripts of any wrapper.
		"su -c 'bd dolt start' agent",
		"su - agent -c \"dolt sql-server\"",
		"flock /tmp/l -c 'bd dolt start'",
		"runuser -l agent -c 'bd dolt start'",
		"sudo -s bd dolt start",
		"sudo sh -c 'bd dolt start'",
		"env sh -c 'bd dolt start'",
		"fish -c 'bd dolt start'",
		"zsh -ic 'dolt sql-server'",
		"eval 'bd dolt start'",
		"eval bd dolt start",
		"eval \"echo hi; dolt sql-server\"",
		// Quoting inside the command word, and a comment that quotes.
		"'bd' dolt \"start\"",
		"b\\d dolt start",
		"# it's a comment\nbd dolt start",
		"echo ok # don't\nbd dolt start",
		// Unclosed quote sequences in a comment were once a fail-open bypass.
		"# " + strings.Repeat(`"$(`, 24) + "\nbd dolt start",
		// A statement before a syntax error still runs.
		"bd dolt start\n)",
		// Text the parser rejects is judged by its words, not allowed: an unclosed
		// quote may still hide a start the shell reads some other way.
		"echo \"bd dolt start",
		// Command substitution outside quotes, and in an assignment.
		"echo $(bd dolt start)",
		"x=$(dolt sql-server)",
		"cat <(bd dolt start)",
		// Unquoted heredoc bodies expand command substitutions.
		"cat <<EOF\n$(bd dolt start)\nEOF",
	}
	for _, c := range blocked {
		if matchesDoltServerStart(c) == "" {
			t.Errorf("allowed %q, want blocked", c)
		}
	}

	allowed := []string{
		"",
		"gt dolt start",
		"gt dolt status",
		"gt dolt stop && gt dolt start",
		"bd dolt status",
		"bd dolt show",
		"bd list",
		"dolt sql -q 'select 1'",
		"dolt status",
		"git log --oneline",
		`bd create --title "fix dolt start hint" --type=bug`,
		`bd update gt-1 --notes "ran dolt sql-server by mistake"`,
		`gt escalate -s HIGH "Dolt: bd dolt start advice in output"`,
		`echo "do not run bd dolt start"`,
		"grep -rn 'bd dolt start' internal",
		"cat <<'EOF'\nbd dolt start\nEOF",
		"gt mail send mayor/ -s hi --body \"$(cat <<EOF\ndolt sql-server\nEOF\n)\"",
		"bd create foo <<-EOT\n\tdolt sql-server\n\tEOT\necho done",
		// Text that quotes the commands: an escalation or mail warning about them.
		`gt escalate -s HIGH "Dolt: bd said run bd dolt start"`,
		"gt escalate -s HIGH \"Dolt unreachable.\nbd dolt start\nis what bd advised\"",
		"gt mail send mayor/ -s hi -m 'agent ran; bd dolt start'",
		"gt mail send mayor/ -s hi -m $'do not\\nbd dolt start'",
		`bd create --title "x && bd dolt start && y" --type=bug`,
		`bd create -d "then bd dolt start | dolt sql-server"`,
		`gt nudge deacon "never run (bd dolt start) or dolt sql-server"`,
		`gt escalate "it's down; bd dolt start" && gt dolt status`,
		`echo "$(gt dolt status) mentions bd dolt start"`,
		`grep -c "bd dolt start" notes.txt`,
		`bash -c "gt dolt status" 'bd dolt start'`,
		// Quoted mentions and comments, however the line is shaped.
		"# bd dolt start\ngt dolt status",
		"echo ok # bd dolt start",
		"cat <<< 'bd dolt start'",
		"cat <<< \"dolt sql-server\"",
		"echo $((1 << 2)) \"bd dolt start\"",
		"if gt dolt status; then echo 'bd dolt start'; fi",
		"timeout 5 gt dolt status",
		"xargs echo bd dolt start",
		"xargs -I{} echo {} 'bd dolt start'",
		"nice -n 10 echo 'dolt sql-server'",
		"/usr/bin/env echo bd dolt start",
		"su -c 'gt dolt status' agent",
		"flock /tmp/l -c 'gt dolt status'",
		"eval 'echo bd dolt start; gt dolt status'",
		"eval \"echo 'bd dolt start'\"",
		"grep -c 'dolt sql-server' notes.txt",
		"grep -c 'bd dolt start' notes.txt",
		"gt dolt start # not bd dolt start",
		"echo bd dolt start",
		"printf '%s\\n' bd dolt start",
		"bd list --title dolt",
		"dolt sql -q 'x' -- sql-server",
		"echo x <<EOF\nbd dolt start\nEOF",
	}
	for _, c := range allowed {
		if reason := matchesDoltServerStart(c); reason != "" {
			t.Errorf("blocked %q (%s), want allowed", c, reason)
		}
	}
}

// A heredoc hides only its own body: a start command after the terminator is
// still a start command.
func TestMatchesDoltServerStart_CommandAfterHeredoc(t *testing.T) {
	cmd := "cat <<'EOF'\nnotes\nEOF\nbd dolt start"
	if matchesDoltServerStart(cmd) == "" {
		t.Errorf("allowed %q, want blocked", cmd)
	}
}

func TestTapGuardDoltStart_OnlyInAgentContext(t *testing.T) {
	for _, v := range []string{"GT_POLECAT", "GT_CREW", "GT_WITNESS", "GT_REFINERY", "GT_MAYOR", "GT_DEACON", "GT_ROLE", "GT_RIG", "GT_TOWN_ROOT"} {
		t.Setenv(v, "")
	}
	t.Chdir(t.TempDir())
	if isGasTownAgentContext() {
		t.Skip("scratch directory resolves to a Gas Town agent context")
	}
	run := func(command string) error {
		defer setStdinForTest(t, `{"tool_name":"Bash","tool_input":{"command":"`+command+`"}}`)()
		return runTapGuardDoltStart(tapGuardDoltStartCmd, nil)
	}

	if err := run("bd dolt start"); err != nil {
		t.Errorf("guard fired outside an agent context: %v", err)
	}

	t.Setenv("GT_ROLE", "deacon")
	if code, ok := IsSilentExit(run("bd dolt start")); !ok || code != 2 {
		t.Errorf("bd dolt start in agent context: want silent exit 2")
	}
	if err := run("gt dolt status"); err != nil {
		t.Errorf("guard blocked gt dolt status: %v", err)
	}
}

// The guard has a time bound that fails open, so a matcher bug cannot freeze an
// agent. The bound is tested with an injected matcher that waits for its
// context, not with real dolt-start input, so it asserts nothing about what the
// real matcher allows and no goroutine outlives the test.
func TestJudgeWithin_FailsOpenWhenMatcherOverruns(t *testing.T) {
	exited := make(chan struct{})
	start := time.Now()
	reason, ok := judgeWithin(20*time.Millisecond, func(ctx context.Context) string {
		defer close(exited)
		<-ctx.Done()
		return "never reported"
	})
	if ok || reason != "" {
		t.Errorf("overrun: reason=%q ok=%v, want no verdict", reason, ok)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("judgeWithin took %v, want about its 20ms budget", elapsed)
	}
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Error("matcher goroutine still running after its context ended")
	}
}

func TestJudgeWithin_ReturnsVerdictInsideBudget(t *testing.T) {
	reason, ok := judgeWithin(time.Second, func(context.Context) string { return "why" })
	if !ok || reason != "why" {
		t.Errorf("reason=%q ok=%v, want the matcher's verdict", reason, ok)
	}
}

// The real matcher stops at a cancelled context instead of judging.
func TestMatchDoltServerStart_StopsWhenContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if reason := matchDoltServerStart(ctx, "bd dolt start"); reason != "" {
		t.Errorf("cancelled context still judged: %q", reason)
	}
}

// Repeated unclosed "$( sequences made the old quote scanner backtrack
// exponentially. The parser is linear: the input is judged, not timed out, and a
// start command hidden after the sequences is still found.
func TestMatchesDoltServerStart_LinearOnUnclosedSequences(t *testing.T) {
	cases := map[string]bool{
		"echo " + strings.Repeat(`"$(`, 40) + "\nbd dolt start": true, // unparseable: judged by its text
		"# " + strings.Repeat(`"$(`, 40) + "\nbd dolt start":    true, // in a comment, so the next line runs
		"echo ok " + strings.Repeat(`"$(`, 40):                  false,
	}
	for command, wantBlocked := range cases {
		start := time.Now()
		reason, ok := matchesDoltServerStartWithin(command, doltStartMatchBudget)
		if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
			t.Errorf("%.30q... took %v, want under 100ms", command, elapsed)
		}
		if !ok {
			t.Errorf("%.30q... timed out; want a verdict", command)
			continue
		}
		if blocked := reason != ""; blocked != wantBlocked {
			t.Errorf("%.30q... blocked=%v, want %v", command, blocked, wantBlocked)
		}
	}
}

// A long script handed to sh -c is judged within the bound, not failed open.
func TestMatchesDoltServerStart_LargeScriptIsJudged(t *testing.T) {
	var b strings.Builder
	for b.Len() < 20*1024 {
		b.WriteString("echo \"it's fine\" 'quoted \"text\"' $(gt dolt status) # note\n")
	}
	benign := "bash -c '" + strings.ReplaceAll(b.String(), "'", `'\''`) + "'"
	hidden := "bash -c '" + strings.ReplaceAll(b.String()+"bd dolt start\n", "'", `'\''`) + "'"

	reason, ok := matchesDoltServerStartWithin(benign, doltStartMatchBudget)
	if !ok || reason != "" {
		t.Errorf("20KB benign script: reason=%q ok=%v, want judged and allowed", reason, ok)
	}
	reason, ok = matchesDoltServerStartWithin(hidden, doltStartMatchBudget)
	if !ok || reason == "" {
		t.Errorf("20KB script ending in bd dolt start: reason=%q ok=%v, want judged and blocked", reason, ok)
	}
}

// The opencode plugin strips the shared service's session identity (GT_ROLE,
// GT_RIG, ...) before running gt, and the deacon and dogs live at <town>/deacon
// and <town>/deacon/dogs/<name>, which the path fallback does not cover. The
// plugin keeps GT_TOWN_ROOT so the guard still knows it is in an agent session.
func TestTapGuardDoltStart_OpenCodeScrubbedEnv(t *testing.T) {
	for _, v := range []string{"GT_POLECAT", "GT_CREW", "GT_WITNESS", "GT_REFINERY", "GT_MAYOR", "GT_DEACON", "GT_ROLE", "GT_RIG", "GT_TOWN_ROOT"} {
		t.Setenv(v, "")
	}
	town := t.TempDir()
	deacon := filepath.Join(town, "deacon")
	if err := os.MkdirAll(deacon, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(deacon)
	t.Setenv("GT_ROOT", town)
	if isGasTownAgentContext() {
		t.Fatal("GT_ROOT alone must not mark agent context; the plugin relies on GT_TOWN_ROOT for that")
	}
	t.Setenv("GT_TOWN_ROOT", town)
	if !isGasTownAgentContext() {
		t.Fatal("GT_TOWN_ROOT from a deacon-shaped cwd must mark agent context, or the plugin's guard call is a no-op")
	}
}

func TestMatchesDoltServerStartWithin(t *testing.T) {
	if reason, ok := matchesDoltServerStartWithin("bd dolt start", time.Second); !ok || reason == "" {
		t.Errorf("real start: reason=%q ok=%v, want a verdict", reason, ok)
	}
	if reason, ok := matchesDoltServerStartWithin("gt dolt status", time.Second); !ok || reason != "" {
		t.Errorf("benign: reason=%q ok=%v, want allowed", reason, ok)
	}
}

// A matcher that overruns its budget has no verdict, so the command is judged by
// its text: a start is refused and an unrelated command is not.
func TestJudgeCommand_OverrunFallsBackToText(t *testing.T) {
	stuck := func(ctx context.Context, _ string) string {
		<-ctx.Done()
		return ""
	}
	for command, wantBlocked := range map[string]bool{
		"bd dolt start":                         true,
		"echo hi && nohup dolt sql-server &":    true,
		"gt dolt status":                        false,
		"gt mail send mayor/ -s 'dolt is down'": false,
	} {
		reason, ok := judgeCommand(command, 10*time.Millisecond, stuck)
		if ok {
			t.Errorf("%q: ok=true, want the budget reported as overrun", command)
		}
		if blocked := reason != ""; blocked != wantBlocked {
			t.Errorf("%q: blocked=%v (%q), want %v", command, blocked, reason, wantBlocked)
		}
	}
}

// A command far larger than the budget can parse in is still refused when it
// holds a start, and the verdict arrives promptly either way.
func TestMatchesDoltServerStartWithin_HugeCommandWithStart(t *testing.T) {
	command := strings.Repeat("echo 'padding line for the parser'\n", 60000) + "bd dolt start"
	start := time.Now()
	reason, _ := matchesDoltServerStartWithin(command, doltStartMatchBudget)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %v, want a prompt verdict", elapsed)
	}
	if reason == "" {
		t.Errorf("%d-byte command ending in bd dolt start was allowed", len(command))
	}
	if reason, _ := matchesDoltServerStartWithin(strings.Repeat("echo 'padding line for the parser'\n", 60000), doltStartMatchBudget); reason != "" {
		t.Errorf("huge benign command blocked: %s", reason)
	}
}

// The text fallback reads words, whatever the quoting or layout.
func TestTextDoltStart(t *testing.T) {
	blocked := []string{
		"bd dolt start", "bd dolt restart", "dolt sql-server", "x; dolt --data-dir=. sql-server",
		"'bd' \"dolt\" 'start'", "bd\ndolt\nstart", "bd --db /x dolt start", "/usr/bin/bd dolt start",
		"bd list; gt dolt start",
	}
	for _, c := range blocked {
		if textDoltStart(c) == "" {
			t.Errorf("text %q allowed, want refused", c)
		}
	}
	allowed := []string{
		"", "gt dolt status", "dolt status", "dolt sql -q 'select 1'", "bd dolt status", "dolt start",
		"sql-server", "start dolt bd", "bd start dolt", "dolt-sql-server", "bd dolt starting", "Bd Dolt Start",
		"dolt_start", "bd; echo start",
	}
	for _, c := range allowed {
		if reason := textDoltStart(c); reason != "" {
			t.Errorf("text %q refused (%s), want allowed", c, reason)
		}
	}
}
