package cmd

import (
	"context"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// The dolt-start matcher reads the command with a real shell parser and judges
// the commands it would run. Quoted text, comments and heredoc bodies are data
// by construction, and a script handed to a wrapper (sh -c, su -c, eval, ...)
// is parsed again. The parse is linear, so a crafted command cannot make the
// guard slow.
//
// A guard must not allow what it cannot read, so there is one fallback:
// textDoltStart over the whole raw command line, heredoc and substitution bodies
// included. It refuses when the line names a start (dolt ... sql-server, or
// bd ... dolt ... start, as words in that order) and is used wherever the parser
// cannot see the text a shell would run:
//   - a syntax error in both dialects, nesting past the bound, or an overrun budget;
//   - a script built at run time for -c, eval, source or ".", or a script operand
//     built at run time;
//   - a shell whose script comes from a pipe, /dev/stdin, a process substitution
//     or a redirect that is not a heredoc or here-string, also when a compound
//     command's redirect feeds it;
//   - a here-string with a run-time part.
//
// Everything else is judged by the words the shell runs. A command word built at
// run time stands for bd or dolt, so it is refused only when the words after it
// make a start, not for a bare start or restart. A subcommand built at run time
// (also the words xargs appends) counts as the start.

// maxDoltStartDepth bounds nested -c/eval scripts. Each level is strictly
// shorter than its parent, so this only bounds the work of pathological input.
const maxDoltStartDepth = 16

const (
	doltStartReasonBd      = "bd dolt start ignores dolt.auto-start and binds the shared port to this directory's store"
	doltStartReasonDolt    = "dolt sql-server binds the shared port to this directory's store"
	doltStartReasonDynamic = "a command word built at run time is given a dolt start argument"
	doltStartReasonText    = "the command cannot be fully judged and its text names a dolt server start"
)

// matchDoltServerStart returns why command starts a Dolt server, or "". It
// returns early with "" when ctx ends; the caller then judges the text.
func matchDoltServerStart(ctx context.Context, command string) string {
	return matchDoltStartScript(context.WithValue(ctx, doltStartRootKey{}, command), command, 0)
}

type doltStartRootKey struct{}

// textFallback is the one judgment for text the parser cannot read: it judges
// the whole command line being matched, which holds script (a part of it).
func textFallback(ctx context.Context, script string) string {
	if root, ok := ctx.Value(doltStartRootKey{}).(string); ok {
		return textDoltStart(root)
	}
	return textDoltStart(script)
}

func matchDoltStartScript(ctx context.Context, script string, depth int) string {
	if strings.TrimSpace(script) == "" || ctx.Err() != nil {
		return ""
	}
	if depth > maxDoltStartDepth {
		return textFallback(ctx, script)
	}
	reason, err := judgeParsed(ctx, script, depth, syntax.LangBash)
	if err == nil || reason != "" || ctx.Err() != nil {
		return reason
	}
	// bash rejected the script. zsh accepts syntax bash does not, so its parse is
	// the better reading when it succeeds.
	reason, err = judgeParsed(ctx, script, depth, syntax.LangZsh)
	if err == nil || reason != "" || ctx.Err() != nil {
		return reason
	}
	return textFallback(ctx, script)
}

// judgeParsed judges script as one shell dialect. Stmts hands over each
// statement as soon as it parses, so statements before a syntax error are still
// judged: the shell runs them before it fails. err is the syntax error, if any.
func judgeParsed(ctx context.Context, script string, depth int, lang syntax.LangVariant) (reason string, err error) {
	parser := syntax.NewParser(syntax.Variant(lang))
	err = parser.Stmts(strings.NewReader(script), func(stmt *syntax.Stmt) bool {
		syntax.Walk(stmt, func(node syntax.Node) bool {
			if reason != "" || ctx.Err() != nil {
				return false
			}
			switch n := node.(type) {
			case *syntax.Stmt:
				reason = judgeStmt(ctx, n, script, depth)
			case *syntax.BinaryCmd:
				reason = judgePipe(ctx, n, script, depth)
			}
			return reason == ""
		})
		return reason == "" && ctx.Err() == nil
	})
	return reason, err
}

// dynamicArg marks, inside a word, a part whose value is only known at run time
// (a variable, a substitution, a glob). A word that is nothing else is exactly
// dynamicArg. It cannot equal a subcommand and is never a flag.
const dynamicArg = "\x00"

func hasDynamic(w string) bool { return strings.IndexByte(w, 0) >= 0 }

// scriptText turns a word's text into shell source, giving dynamic parts a
// harmless literal so the rest of the script still parses.
func scriptText(w string) string { return strings.ReplaceAll(w, dynamicArg, "_") }

func staticWords(words []*syntax.Word) []string {
	args := make([]string, len(words))
	for i, w := range words {
		args[i] = staticWord(w)
	}
	return args
}

// judgeStmt judges the command a statement runs. A shell that reads its script
// from stdin gets the heredoc or here-string it is fed re-parsed as that script,
// and any other stdin it is fed is judged by the text fallback.
func judgeStmt(ctx context.Context, stmt *syntax.Stmt, script string, depth int) string {
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 {
		// A redirect on a compound command ({ bash; } <<EOF) feeds the shells in it.
		if stmt.Cmd != nil && hasStdinRedir(stmt) && containsStdinShell(ctx, stmt.Cmd, depth) {
			return textFallback(ctx, script)
		}
		return ""
	}
	reason, stdinShell := judgeArgs(ctx, staticWords(call.Args), depth, true)
	if reason != "" || !stdinShell {
		return reason
	}
	for _, r := range stmt.Redirs {
		if !isStdinRedir(r) {
			continue
		}
		var body string
		switch {
		case (r.Op == syntax.Hdoc || r.Op == syntax.DashHdoc) && r.Hdoc != nil:
			start, end := int(r.Hdoc.Pos().Offset()), int(r.Hdoc.End().Offset())
			if start < 0 || start > end || end > len(script) {
				return textFallback(ctx, script)
			}
			body = script[start:end]
		case r.Op == syntax.WordHdoc && r.Word != nil:
			word := staticWord(r.Word)
			if reason := judgeScript(ctx, word, depth); reason != "" {
				return reason
			}
			continue
		default:
			// a file or a process substitution: a script the parser cannot see
			return textFallback(ctx, script)
		}
		if reason := matchDoltStartScript(ctx, body, depth+1); reason != "" {
			return reason
		}
	}
	return ""
}

// isStdinRedir reports whether r feeds a command's stdin.
func isStdinRedir(r *syntax.Redirect) bool {
	if r.N != nil && r.N.Value != "0" {
		return false
	}
	switch r.Op {
	case syntax.Hdoc, syntax.DashHdoc, syntax.WordHdoc, syntax.RdrIn, syntax.RdrInOut:
		return true
	}
	return false
}

func hasStdinRedir(stmt *syntax.Stmt) bool {
	return slices.ContainsFunc(stmt.Redirs, isStdinRedir)
}

// containsStdinShell reports whether node holds a shell that reads its script
// from stdin.
func containsStdinShell(ctx context.Context, node syntax.Node, depth int) bool {
	found := false
	syntax.Walk(node, func(n syntax.Node) bool {
		if stmt, ok := n.(*syntax.Stmt); ok && !found {
			if call, ok := stmt.Cmd.(*syntax.CallExpr); ok && len(call.Args) > 0 {
				_, found = judgeArgs(ctx, staticWords(call.Args), depth, false)
			}
		}
		return !found
	})
	return found
}

// judgePipe refuses, by its text, a pipeline whose receiving end is a shell
// reading its script from the pipe: the script is the output of another
// command, which the parser cannot see.
func judgePipe(ctx context.Context, pipe *syntax.BinaryCmd, script string, depth int) string {
	if (pipe.Op != syntax.Pipe && pipe.Op != syntax.PipeAll) || pipe.Y == nil {
		return ""
	}
	if containsStdinShell(ctx, pipe.Y, depth) {
		return textFallback(ctx, script)
	}
	return ""
}

// judgeScript judges a script given to a shell or eval as one word. Its static
// text is parsed; a part built at run time is unknown, so the text fallback
// judges the whole command line as well.
func judgeScript(ctx context.Context, script string, depth int) string {
	if reason := matchDoltStartScript(ctx, scriptText(script), depth+1); reason != "" {
		return reason
	}
	if hasDynamic(script) {
		return textFallback(ctx, script)
	}
	return ""
}

// judgeArgs judges one command line, peeling launchers (sudo, env, nohup, ...)
// until the command they run. reason is why it starts a server, or "".
// stdinShell is true when the command is a shell that reads its script from
// stdin. With scripts false it does not re-parse the scripts it is handed, so a
// caller that only wants stdinShell does not repeat that work.
func judgeArgs(ctx context.Context, args []string, depth int, scripts bool) (reason string, stdinShell bool) {
	// Each pass peels one launcher off the front, so args shrinks every time.
	for len(args) > 0 {
		if ctx.Err() != nil {
			return "", false
		}
		name := baseCommandName(args[0])
		rest := args[1:]
		if hasDynamic(name) {
			// The command is built at run time: it could be bd or dolt. It is judged
			// by the words it is given.
			if dynamicWordStarts(rest) {
				return doltStartReasonDynamic, false
			}
			return "", false
		}
		switch {
		case name == "bd":
			if doltSubcommand(rest, "dolt", "start", "restart") {
				return doltStartReasonBd, false
			}
			return "", false
		case name == "dolt":
			if doltRunsServer(rest) {
				return doltStartReasonDolt, false
			}
			return "", false
		case name == "eval":
			if !scripts {
				return "", false
			}
			return judgeScript(ctx, strings.Join(rest, " "), depth), false
		case name == "source" || name == ".":
			stdin := len(rest) > 0 && isShellStdinPath(rest[0])
			if scripts && slices.ContainsFunc(rest, hasDynamic) {
				return textFallback(ctx, strings.Join(rest, " ")), false
			}
			return "", stdin
		case isShellRunner(name):
			if script, ok := cScript(rest); ok {
				if !scripts {
					return "", false
				}
				return judgeScript(ctx, script, depth), false
			}
			if scripts && slices.ContainsFunc(rest, hasDynamic) {
				// the script operand may be built at run time
				if reason := textFallback(ctx, strings.Join(rest, " ")); reason != "" {
					return reason, false
				}
			}
			return "", shellReadsStdin(rest)
		}
		next, script, ok := unwrapLauncher(name, rest)
		if !ok {
			return "", false
		}
		if script != "" && scripts {
			if reason := matchDoltStartScript(ctx, scriptText(script), depth+1); reason != "" {
				return reason, false
			}
		}
		args = next
	}
	return "", false
}

// dynamicWordStarts reports whether the words after a command word built at run
// time make a Dolt start, taking that word for bd or for dolt. It is how a
// command word the parser cannot resolve is judged: a bare start or restart is
// not enough, so "$SUDO" systemctl restart nginx and "$GT" rig start pass.
func dynamicWordStarts(words []string) bool {
	text := strings.Join(words, " ")
	return textDoltStart("bd "+text) != "" || textDoltStart("dolt "+text) != ""
}

// textDoltStart is the judgment of last resort, for text the parser cannot
// read. It ignores quoting and structure and refuses when the words bd, dolt and
// start occur in that order, or dolt and sql-server do, anywhere in text.
func textDoltStart(text string) string {
	seenDolt := false
	stage := 0 // 1 after bd, 2 after bd ... dolt
	for i := 0; i < len(text); {
		if !isTextWordByte(text[i]) {
			i++
			continue
		}
		j := i
		for j < len(text) && isTextWordByte(text[j]) {
			j++
		}
		switch text[i:j] {
		case "bd":
			if stage == 0 {
				stage = 1
			}
		case "dolt":
			seenDolt = true
			if stage == 1 {
				stage = 2
			}
		case "sql-server":
			if seenDolt {
				return doltStartReasonText
			}
		case "start", "restart":
			if stage == 2 {
				return doltStartReasonText
			}
		}
		i = j
	}
	return ""
}

func isTextWordByte(c byte) bool {
	return c == '_' || c == '-' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// baseCommandName is the command word without its directory, so
// /usr/bin/env and /opt/homebrew/bin/dolt are env and dolt.
func baseCommandName(word string) string {
	if i := strings.LastIndexByte(word, '/'); i >= 0 {
		return word[i+1:]
	}
	return word
}

// doltSubcommand reports whether args, after the tool's own flags, are the
// subcommand first followed by one of subs. A flag may carry a value in the next
// word ("bd --db /x dolt start"); the first word that is not a flag or a flag
// value must be first, so 'bd create "fix dolt start"' never matches. A word
// built at run time may be that value or the subcommand, so both readings are
// judged. A subcommand built at run time counts as first, and as one of subs:
// it could be the start.
func doltSubcommand(args []string, first string, subs ...string) bool {
	for _, dynValue := range []bool{true, false} {
		rest := skipFlags(args, dynValue, first)
		if len(rest) == 0 || (rest[0] != first && !hasDynamic(rest[0])) {
			continue
		}
		for _, dynSub := range []bool{true, false} {
			after := skipFlags(rest[1:], dynSub, subs...)
			if len(after) > 0 && (slices.Contains(subs, after[0]) || hasDynamic(after[0])) {
				return true
			}
		}
	}
	return false
}

// doltRunsServer reports whether args, after dolt's own flags, begin with the
// sql-server subcommand, or with a subcommand built at run time. A run-time word
// after a flag may be the flag's value, so as the only word left it counts as the
// subcommand too ("dolt --no-tls $(echo sql-server)", "xargs dolt").
func doltRunsServer(args []string) bool {
	rest := skipFlags(args, true, "sql-server")
	if len(rest) > 0 && (rest[0] == "sql-server" || hasDynamic(rest[0])) {
		return true
	}
	rest = skipFlags(args, false, "sql-server")
	return len(rest) == 1 && hasDynamic(rest[0])
}

// skipFlags drops leading flags and their values. A word in stops ends the
// flags even where it could be a flag's value, and so does a run-time word when
// dynValue is false.
func skipFlags(args []string, dynValue bool, stops ...string) []string {
	for len(args) > 0 && isFlag(args[0]) {
		hasValue := !strings.Contains(args[0], "=")
		args = args[1:]
		if hasValue && len(args) > 0 && !isFlag(args[0]) && !slices.Contains(stops, args[0]) && (dynValue || !hasDynamic(args[0])) {
			args = args[1:]
		}
	}
	return args
}

func isFlag(w string) bool {
	return len(w) > 1 && w[0] == '-'
}

// isShellRunner reports whether name is a shell that runs a script given with -c.
func isShellRunner(name string) bool {
	switch name {
	case "sh", "bash", "zsh", "dash", "ksh", "mksh", "ash", "fish", "csh", "tcsh":
		return true
	}
	return false
}

// isShellValueOption reports whether a shell option takes the next word as its
// value, which is therefore not the script.
func isShellValueOption(a string) bool {
	switch a {
	case "-o", "+o", "-O", "+O", "--rcfile", "--init-file":
		return true
	}
	return false
}

func isShellOption(a string) bool {
	return len(a) > 1 && (a[0] == '-' || a[0] == '+')
}

// cScript returns the script a shell runs through -c: the first word after the
// options, as in "bash -lc 'script'" and "bash -c -- 'script'". After that word
// the rest are the script's own arguments. A script built wholly at run time is
// not returned.
func cScript(args []string) (string, bool) {
	sawC := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			if sawC && i+1 < len(args) {
				return args[i+1], true
			}
			return "", false
		case isShellValueOption(a):
			i++
		case isShortCluster(a, 'c'):
			sawC = true
		case a == dynamicArg && sawC:
			return a, true // the script, built at run time
		case isShellOption(a) || a == dynamicArg:
			// another option, or a word that may stand for options
		default:
			if sawC {
				return a, true
			}
			return "", false
		}
	}
	return "", false
}

// shellReadsStdin reports whether a shell run with args reads its script from
// stdin: no -c script and no script file, or -s.
func shellReadsStdin(args []string) bool {
	sFlag := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return sFlag || i+1 >= len(args)
		case isShellValueOption(a):
			i++
		case isShortCluster(a, 'c'):
			return false
		case isShortCluster(a, 's') || a == "-":
			sFlag = true
		case isShellStdinPath(a):
			return true
		case isShellOption(a) || a == dynamicArg:
			// another option, or a word that may stand for options
		default:
			return sFlag // a script file; stdin is then data
		}
	}
	return true
}

// isShellStdinPath reports whether a file operand is the shell's own stdin.
func isShellStdinPath(a string) bool {
	return a == "/dev/stdin" || a == "/dev/fd/0" || a == "/proc/self/fd/0"
}

// isShortCluster reports whether a is a short-option cluster (-lc, -ic, -c)
// that contains flag.
func isShortCluster(a string, flag byte) bool {
	if len(a) < 2 || a[0] != '-' || a[1] == '-' {
		return false
	}
	return strings.IndexByte(a[1:], flag) >= 0 && !strings.ContainsAny(a[1:], "=/")
}

// launcherValueFlags are the options of command launchers that take a value, so
// the value is not mistaken for the command. A short option takes the rest of its
// word as the value ("-uagent"), or the next word when it ends the word.
var launcherValueFlags = map[string]map[string]bool{
	"env":  {"-u": true, "--unset": true, "-C": true, "--chdir": true, "-S": true, "--split-string": true, "-P": true, "-a": true, "--argv0": true},
	"sudo": {"-u": true, "--user": true, "-g": true, "--group": true, "-h": true, "--host": true, "-p": true, "--prompt": true, "-C": true, "--close-from": true, "-D": true, "--chdir": true, "-R": true, "--chroot": true, "-T": true, "--command-timeout": true, "-U": true, "--other-user": true, "-r": true, "--role": true, "-t": true, "--type": true},
	"doas": {"-u": true, "-C": true},
	"nice": {"-n": true, "--adjustment": true},

	"ionice":     {"-c": true, "-n": true, "-p": true, "-P": true, "-u": true},
	"timeout":    {"-s": true, "--signal": true, "-k": true, "--kill-after": true},
	"xargs":      {"-n": true, "-I": true, "-P": true, "-L": true, "-s": true, "-d": true, "-a": true, "-E": true, "-J": true, "--max-args": true, "--max-procs": true},
	"stdbuf":     {"-i": true, "-o": true, "-e": true},
	"setsid":     {},
	"nohup":      {},
	"exec":       {"-a": true},
	"command":    {},
	"builtin":    {},
	"time":       {"-f": true, "-o": true, "--format": true, "--output": true},
	"flock":      {"-w": true, "--timeout": true, "-E": true, "--conflict-exit-code": true, "-c": true, "--command": true},
	"su":         {"-s": true, "--shell": true, "-g": true, "--group": true, "-G": true, "--supp-group": true, "-w": true, "-c": true, "--command": true},
	"runuser":    {"-u": true, "--user": true, "-g": true, "-G": true, "-s": true, "--shell": true, "-w": true, "-c": true, "--command": true},
	"caffeinate": {"-t": true, "-w": true},
}

// optionValue reads one option word of a launcher. flag is the option itself
// ("-u", "--user"); attached is a value written into the same word ("-uagent",
// "--user=agent"); takesNext is true when the value is the next word.
func optionValue(valueFlags map[string]bool, a string) (flag, attached string, hasAttached, takesNext bool) {
	if strings.HasPrefix(a, "--") {
		if name, value, found := strings.Cut(a, "="); found {
			return name, value, true, false
		}
		return a, "", false, valueFlags[a]
	}
	for j := 1; j < len(a); j++ {
		f := "-" + a[j:j+1]
		if !valueFlags[f] {
			continue
		}
		if j == len(a)-1 {
			return f, "", false, true
		}
		return f, a[j+1:], true, false
	}
	return a, "", false, false
}

// unwrapLauncher peels one launcher (nohup, env, timeout, xargs, sudo, su, ...)
// off a command. next is the command it runs; script is a command line the
// launcher runs through a shell (su -c, flock -c, env -S, sudo -s); ok is false
// when name is not a launcher.
func unwrapLauncher(name string, args []string) (next []string, script string, ok bool) {
	valueFlags, isLauncher := launcherValueFlags[name]
	if !isLauncher {
		return nil, "", false
	}
	if name == "su" || name == "runuser" || name == "flock" {
		// Their -c may follow the operands (su agent -c '...'), so read it first.
		script = dashCScript(args, valueFlags)
	}
	shell, optionsEnded := false, false
	for i := 0; i < len(args); {
		a := args[i]
		switch {
		case a == "--" && !optionsEnded:
			// Assignments may still follow it (env -- FOO=1 cmd).
			optionsEnded = true
			i++
		case isFlag(a) && !optionsEnded:
			flag, value, hasValue, takesNext := optionValue(valueFlags, a)
			i++
			if takesNext && i < len(args) {
				value, hasValue = args[i], true
				i++
			}
			if name == "env" && hasValue && (flag == "-S" || flag == "--split-string") {
				script += "\n" + value
			}
			if name == "sudo" && (a == "--shell" || a == "--login" || isShortCluster(a, 's') || isShortCluster(a, 'i')) {
				shell = true
			}
		case isAssignment(a):
			i++
		default:
			return finishLauncher(name, args[i:], script, shell)
		}
	}
	return finishLauncher(name, nil, script, shell)
}

// dashCScript returns the command line given to su, runuser or flock with -c or
// --command, wherever the option sits before a "--".
func dashCScript(args []string, valueFlags map[string]bool) string {
	for i := 0; i < len(args); {
		a := args[i]
		if a == "--" {
			return ""
		}
		i++
		if !isFlag(a) {
			continue
		}
		flag, value, hasValue, takesNext := optionValue(valueFlags, a)
		if takesNext && i < len(args) {
			value, hasValue = args[i], true
			i++
		}
		if hasValue && (flag == "-c" || flag == "--command") {
			return value
		}
	}
	return ""
}

// finishLauncher consumes the operands a launcher takes before the command it
// runs: timeout's duration and flock's lock file. xargs adds the run-time words
// it appends. su and runuser take a user,
// not a command, unless "--" introduced one. sudo -s and -i hand the rest to a
// shell as one command line.
func finishLauncher(name string, rest []string, script string, shell bool) ([]string, string, bool) {
	switch name {
	case "timeout":
		if len(rest) > 0 {
			rest = rest[1:] // the duration
		}
	case "flock":
		if script != "" {
			rest = nil
		} else if len(rest) > 0 {
			rest = rest[1:] // the lock file
		}
	case "xargs":
		if len(rest) > 0 {
			// xargs appends the words it reads from stdin to the command
			rest = append(slices.Clone(rest), dynamicArg)
		}
	case "su":
		rest = nil
	case "sudo":
		if shell && len(rest) > 0 {
			script += "\n" + strings.Join(rest, " ")
		}
	}
	return rest, script, true
}

func isAssignment(w string) bool {
	eq := strings.IndexByte(w, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := w[i]
		if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

// staticWord returns the text of a word after quote removal. Each part the shell
// builds at run time (a variable, a substitution, an unquoted glob or brace
// expansion) is a dynamicArg in its place, so the rest of the word stays
// readable: --data-dir=$D is still a flag.
func staticWord(w *syntax.Word) string {
	var b strings.Builder
	appendStaticParts(&b, w.Parts, false)
	return b.String()
}

func appendStaticParts(b *strings.Builder, parts []syntax.WordPart, quoted bool) {
	for _, part := range parts {
		switch p := part.(type) {
		case *syntax.Lit:
			appendLit(b, p.Value, quoted)
		case *syntax.SglQuoted:
			if p.Dollar {
				b.WriteString(decodeANSIC(p.Value))
			} else {
				b.WriteString(p.Value)
			}
		case *syntax.DblQuoted:
			appendStaticParts(b, p.Parts, true)
		case *syntax.CmdSubst:
			if isLookupSubst(p) {
				b.WriteByte('_') // a path the lookup prints: not bd, not dolt
			} else {
				writeDynamic(b)
			}
		default:
			writeDynamic(b)
		}
	}
}

// isLookupSubst reports whether sub is a plain command lookup such as
// $(which gt) or $(command -v gt) that names neither bd nor dolt. Its output is
// a path to something else, so a command word built from it is not taken for bd
// or dolt.
func isLookupSubst(sub *syntax.CmdSubst) bool {
	if len(sub.Stmts) != 1 || len(sub.Stmts[0].Redirs) != 0 {
		return false
	}
	call, ok := sub.Stmts[0].Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) < 2 {
		return false
	}
	words := staticWords(call.Args)
	switch words[0] {
	case "which", "type":
	case "command":
		// without -v or -V, command runs its arguments
		if words[1] != "-v" && words[1] != "-V" {
			return false
		}
	default:
		return false
	}
	for _, w := range words {
		if hasDynamic(w) {
			return false
		}
		if base := baseCommandName(w); base == "bd" || base == "dolt" {
			return false
		}
	}
	return true
}

func writeDynamic(b *strings.Builder) {
	if s := b.String(); len(s) > 0 && s[len(s)-1] == 0 {
		return
	}
	b.WriteByte(0)
}

// appendLit writes the text of a literal. Unquoted, a backslash quotes the next
// character, and an unquoted glob character or brace list makes the word's value
// unknown until run time.
func appendLit(b *strings.Builder, lit string, quoted bool) {
	if quoted {
		b.WriteString(unescapeLit(lit))
		return
	}
	for i := 0; i < len(lit); i++ {
		switch c := lit[i]; {
		case c == '\\' && i+1 < len(lit):
			i++
			b.WriteByte(lit[i])
		case c == '*' || c == '?':
			writeDynamic(b)
		case c == '[' && strings.IndexByte(lit[i+1:], ']') > 0:
			writeDynamic(b)
		case c == '{' && isBraceList(lit[i+1:]):
			writeDynamic(b)
		default:
			b.WriteByte(c)
		}
	}
}

// isBraceList reports whether s, the text after a "{", closes a brace expansion
// ({a,b} or {1..3}) rather than a lone {} as in find's {}.
func isBraceList(s string) bool {
	end := strings.IndexByte(s, '}')
	if end < 0 {
		return false
	}
	return strings.ContainsAny(s[:end], ",") || strings.Contains(s[:end], "..")
}

// unescapeLit removes the backslashes of an unquoted word: b\d is bd.
func unescapeLit(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// decodeANSIC decodes the common escapes of a $'...' string.
func decodeANSIC(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case 'a':
			b.WriteByte('\a')
		case 'b':
			b.WriteByte('\b')
		case 'e', 'E':
			b.WriteByte(0x1b)
		case 'x':
			j := i + 1
			v := 0
			for ; j < len(s) && j < i+3 && isHexDigit(s[j]); j++ {
				v = v*16 + hexVal(s[j])
			}
			if j == i+1 {
				b.WriteString(`\x`)
			} else {
				b.WriteByte(byte(v))
				i = j - 1
			}
		case '0', '1', '2', '3', '4', '5', '6', '7':
			v, j := 0, i
			for ; j < len(s) && j < i+3 && s[j] >= '0' && s[j] <= '7'; j++ {
				v = v*8 + int(s[j]-'0')
			}
			b.WriteByte(byte(v))
			i = j - 1
		default:
			b.WriteByte(s[i]) // \\ \' \" and unknown escapes
		}
	}
	return b.String()
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func hexVal(c byte) int {
	switch {
	case c >= 'a':
		return int(c-'a') + 10
	case c >= 'A':
		return int(c-'A') + 10
	}
	return int(c - '0')
}
