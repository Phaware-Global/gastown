package cmd

import (
	"strings"
	"testing"
)

// When the matcher cannot judge a command, the guard refuses it if the text names
// a start. Each row here once let a start through (P23-3249 review of #468).
func TestMatchesDoltServerStart_FailsClosedWhenUnjudgeable(t *testing.T) {
	blocked := map[string][]string{
		// A parse error in bash and zsh alike: nothing after it is parsed, so the
		// text is all there is to judge.
		"parse error": {
			") ; bd dolt start",
			"echo $((cmd) ; dolt sql-server",
			"echo ${(f)x} $((1+\ndolt sql-server",
			"fi\nbd dolt start",
			"echo \"unterminated; bd dolt start",
			"echo ok; bd dolt start; )",
			"x=( ; sudo dolt sql-server",
			"echo $(; bd dolt restart",
		},
		// zsh-only syntax that bash rejects still parses as zsh and is judged.
		"zsh dialect": {
			"print ${(f)x}\nbd dolt start",
			"echo ${(f)x}\ndolt sql-server",
		},
		// More nesting than the bound, by eval and by -c.
		"depth": {
			strings.Repeat("eval ", 17) + "bd dolt start",
			strings.Repeat("eval ", 40) + "dolt sql-server",
			strings.Repeat("sudo sh -c ", 1) + `"` + strings.Repeat("eval ", 20) + `bd dolt start"`,
		},
		// The command word is built at run time or by a glob or brace expansion.
		"dynamic command word": {
			`"$(command -v dolt)" sql-server`,
			`$DOLT sql-server`,
			`"${BD}" dolt start`,
			`$BD dolt restart`,
			`/opt/homebrew/bin/d*lt sql-server`,
			`d?lt sql-server`,
			`/opt/homebrew/bin/[d]olt sql-server`,
			`{dolt,x} sql-server`,
			`sudo "$X" sql-server`,
			`nohup $(which dolt) sql-server &`,
			`env FOO=1 "$B" dolt start`,
			// The subcommand is built at run time or by a glob or brace expansion.
			`bd dolt {start,status}`,
			`bd dolt $SUB`,
			`dolt $SUB`,
			`dolt --data-dir=. s*`,
		},
		// A flag whose value is partly dynamic is still a flag.
		"dynamic flag value": {
			`dolt --data-dir=$D sql-server`,
			`dolt --data-dir="$HOME/x" sql-server`,
			`bd --db=$DB dolt start`,
			`bd --db "$DB" dolt start`,
		},
		// A dynamic part inside a -c script or eval does not hide the rest.
		"script with expansion": {
			`bash -c "cd $HOME && bd dolt start"`,
			`sh -c "dolt sql-server --data-dir $D"`,
			`eval "cd $HOME; bd dolt start"`,
			`eval $X bd dolt start`,
			`su -c "cd $HOME; dolt sql-server" agent`,
		},
		// A shell reads its script from stdin.
		"stdin script": {
			"bash <<EOF\nbd dolt start\nEOF",
			"sh <<'EOF'\ndolt sql-server\nEOF",
			"sh <<-EOF\n\tdolt sql-server\n\tEOF",
			"bash <<< 'bd dolt start'",
			"bash -s <<< \"dolt sql-server\"",
			"zsh <<<'bd dolt start'",
			"sudo bash <<EOF\nbd dolt start\nEOF",
			"env FOO=1 sh <<EOF\ndolt sql-server\nEOF",
			"bash -x <<EOF\nbd dolt start\nEOF",
			"bash <<EOF\ncd /x\nsudo env FOO=1 dolt sql-server\nEOF",
			"bash <<EOF\n$(bd dolt start)\nEOF",
			"bash <<EOF\n  eval 'bd dolt start'\nEOF",
			"echo 'bd dolt start' | bash",
			"printf 'dolt sql-server' | sh -s",
			"echo bd dolt start | sudo bash",
			"echo bd dolt start | env FOO=1 bash -x",
			"cat <<'EOF' | bash\nbd dolt start\nEOF",
			"echo 'dolt sql-server' |& bash",
			"echo x | tee /dev/null | sh\nbd dolt start",
			"echo 'bd dolt start' | bash | cat",
		},
		// Launchers: assignments, value-taking flags, and the end of options.
		"launchers": {
			"sudo VAR=value dolt sql-server",
			"sudo FOO=1 bd dolt start",
			"sudo -E FOO=1 bd dolt start",
			"sudo -u agent FOO=1 bd dolt start",
			"sudo --user agent bd dolt start",
			"sudo --user=agent bd dolt start",
			"sudo --group staff --user agent dolt sql-server",
			"sudo -uagent bd dolt start",
			"sudo -nu agent bd dolt start",
			"sudo -Hu agent dolt sql-server",
			"sudo -D /tmp bd dolt start",
			"sudo --chdir /tmp bd dolt start",
			"sudo -- bd dolt start",
			"sudo -u agent -- dolt sql-server",
			"sudo -s 'bd dolt start'",
			"sudo -i 'dolt sql-server'",
			"doas -u agent bd dolt start",
			"env -P /usr/bin bd dolt start",
			"env --unset FOO bd dolt start",
			"env -u FOO -C /tmp dolt sql-server",
			"env -- FOO=1 bd dolt start",
			"env -S 'bd dolt start'",
			"env -S'dolt sql-server'",
			"env --split-string='bd dolt start'",
			"env --split-string 'dolt sql-server'",
			"timeout --signal=KILL 5 bd dolt start",
			"timeout --kill-after 1 5 dolt sql-server",
			"timeout -k 1 -s KILL 5 bd dolt start",
			`timeout "$T" bd dolt start`,
			"timeout -- 5 bd dolt start",
			"nice -n 5 -- bd dolt start",
			"nice -n5 bd dolt start",
			"ionice -c 3 -n 7 bd dolt start",
			"su --command 'bd dolt start' agent",
			"su --command='dolt sql-server' agent",
			"su -c'bd dolt start' agent",
			"su agent -c 'dolt sql-server'",
			"env -i -- FOO=1 sudo -u x bd dolt start",
			"xargs -n1 -P4 bd dolt start",
		},
		// A shell option or -- before the script does not hide it.
		"shell options": {
			"bash -c -- 'bd dolt start'",
			"sh -c -x 'dolt sql-server'",
			"bash --rcfile /x -c 'bd dolt start'",
			"bash --norc --noprofile -c 'bd dolt start'",
			"bash -c -- 'bd dolt start' arg0",
			"bash -o pipefail -c 'dolt sql-server'",
			"bash -O extglob -lc 'bd dolt start'",
			"zsh -f -c -- 'bd dolt start'",
			"bash -eu -c 'bd dolt start'",
		},
	}
	for group, commands := range blocked {
		for _, c := range commands {
			if matchesDoltServerStart(c) == "" {
				t.Errorf("%s: allowed %q, want blocked", group, c)
			}
		}
	}
}

// The matcher stays quiet about commands that only look like the cases above.
func TestMatchesDoltServerStart_FailClosedKeepsAllowedCommands(t *testing.T) {
	allowed := []string{
		// Dynamic or glob words that are not the command, or not a start.
		`$EDITOR notes.txt`,
		`"$CMD" status`,
		`"$HOME/bin/gt" dolt status`,
		`"$(brew --prefix)/bin/gt" dolt status`,
		`ls *.go`,
		`grep -rn "bd dolt start" internal/*`,
		`gt dolt status "$X"`,
		`echo "$(gt dolt status)"`,
		`bd list --label="$L"`,
		`bd create --title "x" --description "$D"`,
		`find . -name '*.go' -exec grep -l 'dolt sql-server' {} +`,
		`cat {a,b}.txt`,
		// A shell with its own script, or with its stdin as data.
		"bash script.sh <<EOF\nbd dolt start\nEOF",
		"bash ./run.sh <<< 'bd dolt start'",
		"bash -c 'gt dolt status' <<EOF\nbd dolt start\nEOF",
		"bash -c 'gt dolt status' <<< 'dolt sql-server'",
		"bash <<EOF\ngt dolt status\nEOF",
		"bash <<EOF\necho 'a note about bd dolt start' | wc -l\nEOF",
		"sh <<< 'echo hello'",
		"bash -s <<< 'gt dolt status'",
		"echo hi | bash",
		"echo hi | sudo bash -s",
		"cat x.sh | sh",
		"gt dolt status | bash",
		"echo 'gt dolt status' | bash -c 'cat'",
		"echo 'bd dolt start' | cat",
		"echo 'bd dolt start' | grep start | wc -l",
		"echo 'bd dolt start' | bash script.sh",
		// Valid zsh that bash rejects is judged as zsh, not by its text.
		"print ${(f)x}\necho 'bd dolt start'",
		"echo ${(f)x}\ngt mail send mayor/ -s hi -m 'dolt sql-server is down'",
		// Launchers around commands that are not a start.
		"sudo VAR=value gt dolt status",
		"sudo -u agent gt dolt status",
		"sudo --user agent ls",
		"env -P /usr/bin gt dolt status",
		"env -S 'gt dolt status'",
		"su --command 'gt dolt status' agent",
		"timeout --signal=KILL 5 gt dolt status",
		`timeout "$T" gt dolt status`,
		"nice -n 5 -- gt dolt status",
		"sudo -s 'gt dolt status'",
		"bash -c -- 'gt dolt status'",
		"bash --rcfile /x -c 'gt dolt status'",
		"bash -c -- 'echo bd dolt start'",
		// Quoted mentions.
		`echo "bd dolt start" | cat`,
		"cat <<'EOF'\nbd dolt start\nEOF",
		"gt mail send mayor/ -s hi -m 'dolt sql-server is down'",
	}
	for _, c := range allowed {
		if reason := matchesDoltServerStart(c); reason != "" {
			t.Errorf("blocked %q (%s), want allowed", c, reason)
		}
	}
}

// One text fallback covers every script the parser cannot see: a script built at
// run time, a shell fed through stdin by something other than a heredoc, and a
// run-time word that xargs appends (P23-3249, round 3 of #468).
func TestMatchesDoltServerStart_TextFallbackForRunTimeScripts(t *testing.T) {
	blocked := map[string][]string{
		"script built at run time": {
			"bash -c \"$(cat <<'EOF'\nbd dolt start\nEOF\n)\"",
			`eval "$(echo dolt sql-server)"`,
			"CMD='dolt sql-server'; eval \"$CMD\"",
			`X='bd dolt start'; bash -c "$X"`,
			`X='bd dolt start'; sudo sh -c "$X"`,
			`X='bd dolt start'; eval $X`,
			`bash <<< "$(echo bd dolt start)"`,
			`X='dolt sql-server'; source "$X"`,
			`X='bd dolt start'; . "$X"`,
			`X='bd dolt start'; bash "$X"`,
			`X='dolt sql-server'; echo hi | xargs bash -c`,
		},
		"stdin from something other than a heredoc": {
			`bash /dev/stdin <<< 'dolt sql-server'`,
			`bash /dev/stdin <<< "$(echo dolt sql-server)"`,
			`. /dev/stdin <<< 'bd dolt start'`,
			`source /dev/stdin <<< 'bd dolt start'`,
			`bash <(echo bd dolt start)`,
			`bash < <(echo bd dolt start)`,
			`source <(echo bd dolt start)`,
			"echo 'bd dolt start' > /tmp/x.sh; bash < /tmp/x.sh",
			"{ bash; } <<'EOF'\nbd dolt start\nEOF",
			"( sh ) <<< 'dolt sql-server'",
			"{ bash; } < <(echo bd dolt start)",
			"if true; then bash; fi <<EOF\ndolt sql-server\nEOF",
		},
		"run-time subcommand in first position": {
			`bd $X start`,
			`bd "$(printf dolt)" start`,
			`bd -q $X start`,
			`bd --db x $X restart`,
			`dolt --no-tls "$(echo sql-server)"`,
			`sudo bd $X start`,
		},
		"xargs appends run-time words": {
			`echo sql-server | xargs dolt`,
			`echo start | xargs bd dolt`,
			`echo sql-server | sudo xargs -n1 dolt`,
		},
	}
	for group, commands := range blocked {
		for _, c := range commands {
			if matchesDoltServerStart(c) == "" {
				t.Errorf("%s: allowed %q, want blocked", group, c)
			}
		}
	}
}

// A run-time command word is refused only when what follows it makes a Dolt
// start; common $SUDO, $GT and service-script idioms pass (P23-3249 round 3).
func TestMatchesDoltServerStart_DynamicCommandWordScopedToDolt(t *testing.T) {
	allowed := []string{
		`"$SUDO" systemctl restart nginx`,
		`"$GT" rig start gastown`,
		`./$SCRIPT start`,
		`$(which gt) dolt start`,
		`"$(command -v gt)" dolt start`,
		`$SERVICE restart`,
		`sudo "$SVC" start`,
		`env FOO=1 "$GT" rig restart gastown`,
		`$GT dolt status`,
		// Run-time scripts, stdin and subcommands that name no start.
		`bash -c "$X"`,
		`eval "$CMD"`,
		`source "$HOME/.profile"`,
		`. "$HOME/.profile"`,
		`bash /dev/stdin <<< 'echo hi'`,
		`bash <(echo hi)`,
		`bash < ./script.sh`,
		"{ bash; } <<'EOF'\necho hi\nEOF",
		`bd show $ID`,
		`bd -q $X show`,
		`bd update "$ID" --status=in_progress`,
		`dolt --data-dir "$D" status`,
		`echo hi | xargs echo`,
		`echo x | xargs dolt status`,
		`echo x | xargs bd show`,
		`git ls-files | xargs grep -l 'bd dolt start'`,
	}
	for _, c := range allowed {
		if reason := matchesDoltServerStart(c); reason != "" {
			t.Errorf("blocked %q (%s), want allowed", c, reason)
		}
	}
	// A run-time command word still stands for bd or dolt when the rest is a start.
	blocked := []string{
		`$DOLT sql-server`,
		`"${BD}" dolt start`,
		`$BD dolt restart`,
		`"$(command -v dolt)" sql-server`,
		`$(which bd) dolt start`,
		`sudo "$X" sql-server`,
		// command without -v or -V runs its arguments, so its output is unknown.
		`dolt $(command echo sql-server)`,
		`bd dolt $(command printf start)`,
	}
	for _, c := range blocked {
		if matchesDoltServerStart(c) == "" {
			t.Errorf("allowed %q, want blocked", c)
		}
	}
}
