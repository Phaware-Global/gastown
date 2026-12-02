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

// maxDoltStartDepth bounds nested -c/eval scripts. Each level is strictly
// shorter than its parent, so this only bounds the work of pathological input.
const maxDoltStartDepth = 16

const (
	doltStartReasonBd   = "bd dolt start ignores dolt.auto-start and binds the shared port to this directory's store"
	doltStartReasonDolt = "dolt sql-server binds the shared port to this directory's store"
)

// matchDoltServerStart returns why command starts a Dolt server, or "". It
// returns early with "" when ctx ends.
func matchDoltServerStart(ctx context.Context, command string) string {
	return matchDoltStartScript(ctx, command, 0)
}

func matchDoltStartScript(ctx context.Context, script string, depth int) string {
	if depth > maxDoltStartDepth || strings.TrimSpace(script) == "" {
		return ""
	}
	var reason string
	// Stmts hands over each statement as soon as it parses, so statements before
	// a syntax error are still judged: the shell runs them before it fails.
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	_ = parser.Stmts(strings.NewReader(script), func(stmt *syntax.Stmt) bool {
		syntax.Walk(stmt, func(node syntax.Node) bool {
			if reason != "" || ctx.Err() != nil {
				return false
			}
			if call, ok := node.(*syntax.CallExpr); ok {
				reason = matchDoltStartCall(ctx, call, depth)
			}
			return reason == ""
		})
		return reason == "" && ctx.Err() == nil
	})
	return reason
}

// dynamicArg stands in for a word whose value is only known at run time.
// It cannot equal a subcommand and is never a flag.
const dynamicArg = "\x00"

func matchDoltStartCall(ctx context.Context, call *syntax.CallExpr, depth int) string {
	args := make([]string, len(call.Args))
	for i, w := range call.Args {
		args[i] = staticWord(w)
	}
	return matchDoltStartArgs(ctx, args, depth)
}

func matchDoltStartArgs(ctx context.Context, args []string, depth int) string {
	// Each pass peels one launcher off the front, so args shrinks every time.
	for len(args) > 0 {
		if args[0] == dynamicArg || ctx.Err() != nil {
			return ""
		}
		name := baseCommandName(args[0])
		rest := args[1:]
		switch {
		case name == "bd":
			if doltSubcommand(rest, "dolt", "start", "restart") {
				return doltStartReasonBd
			}
			return ""
		case name == "dolt":
			if doltSubcommand(rest, "sql-server") {
				return doltStartReasonDolt
			}
			return ""
		case name == "eval":
			return matchDoltStartScript(ctx, strings.Join(dropDynamic(rest), " "), depth+1)
		case isShellRunner(name):
			if script, ok := cScript(rest); ok {
				return matchDoltStartScript(ctx, script, depth+1)
			}
			return ""
		}
		next, script, ok := unwrapLauncher(name, rest)
		if !ok {
			return ""
		}
		if script != "" {
			if reason := matchDoltStartScript(ctx, script, depth+1); reason != "" {
				return reason
			}
		}
		args = next
	}
	return ""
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
// subcommand first followed by one of subs (any, when subs is empty). A flag may
// carry a value in the next word ("bd --db /x dolt start"); the first word that
// is not a flag or a flag value must be first, so 'bd create "fix dolt start"'
// never matches.
func doltSubcommand(args []string, first string, subs ...string) bool {
	rest := skipFlags(args, first)
	if len(rest) == 0 || rest[0] != first {
		return false
	}
	if len(subs) == 0 {
		return true
	}
	rest = skipFlags(rest[1:], subs...)
	return len(rest) > 0 && slices.Contains(subs, rest[0])
}

// skipFlags drops leading flags and their values. A word in stops ends the
// flags even where it could be a flag's value.
func skipFlags(args []string, stops ...string) []string {
	for len(args) > 0 && isFlag(args[0]) {
		hasValue := !strings.Contains(args[0], "=")
		args = args[1:]
		if hasValue && len(args) > 0 && !isFlag(args[0]) && !slices.Contains(stops, args[0]) {
			args = args[1:]
		}
	}
	return args
}

func isFlag(w string) bool {
	return len(w) > 1 && w[0] == '-' && w != dynamicArg
}

func dropDynamic(args []string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if a != dynamicArg {
			out = append(out, a)
		}
	}
	return out
}

// isShellRunner reports whether name is a shell that runs a script given with -c.
func isShellRunner(name string) bool {
	switch name {
	case "sh", "bash", "zsh", "dash", "ksh", "mksh", "ash", "fish", "csh", "tcsh":
		return true
	}
	return false
}

// cScript returns the script a shell runs through -c, e.g. the word after -c in
// "bash -lc 'script'". Only options may come before it: after the first plain
// word the rest are the script's own arguments.
func cScript(args []string) (string, bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == dynamicArg || a == "--":
			return "", false
		case a == "-o" || a == "+o" || a == "-O" || a == "+O":
			i++ // the option's name
		case isShortCluster(a, 'c'):
			if i+1 < len(args) && args[i+1] != dynamicArg {
				return args[i+1], true
			}
			return "", false
		case strings.HasPrefix(a, "-") || strings.HasPrefix(a, "+"):
			// another option
		default:
			return "", false
		}
	}
	return "", false
}

// isShortCluster reports whether a is a short-option cluster (-lc, -ic, -c)
// that contains flag.
func isShortCluster(a string, flag byte) bool {
	if len(a) < 2 || a[0] != '-' || a[1] == '-' {
		return false
	}
	return strings.IndexByte(a[1:], flag) >= 0 && !strings.ContainsAny(a[1:], "=/")
}

// launcherValueFlags are the options of command launchers that take a value in
// the next word, so the value is not mistaken for the command.
var launcherValueFlags = map[string]map[string]bool{
	"env":        {"-u": true, "--unset": true, "-C": true, "--chdir": true, "-S": true, "--split-string": true},
	"sudo":       {"-u": true, "-g": true, "-h": true, "-p": true, "-C": true, "-D": true, "-R": true, "-T": true, "-U": true},
	"doas":       {"-u": true, "-C": true},
	"nice":       {"-n": true, "--adjustment": true},
	"ionice":     {"-c": true, "-n": true, "-p": true, "-P": true, "-u": true},
	"timeout":    {"-s": true, "--signal": true, "-k": true, "--kill-after": true},
	"xargs":      {"-n": true, "-I": true, "-P": true, "-L": true, "-s": true, "-d": true, "-a": true, "-E": true, "-J": true, "--max-args": true, "--max-procs": true, "--replace": true},
	"stdbuf":     {"-i": true, "-o": true, "-e": true},
	"setsid":     {},
	"nohup":      {},
	"exec":       {"-a": true},
	"command":    {},
	"builtin":    {},
	"time":       {"-f": true, "-o": true, "--format": true, "--output": true},
	"flock":      {"-w": true, "--timeout": true, "-E": true, "--conflict-exit-code": true},
	"su":         {"-s": true, "--shell": true, "-g": true, "-G": true, "-w": true},
	"runuser":    {"-u": true, "-g": true, "-G": true, "-s": true, "--shell": true, "-w": true},
	"caffeinate": {"-t": true, "-w": true},
}

// unwrapLauncher peels one launcher (nohup, env, timeout, xargs, sudo, su, ...)
// off a command. next is the command it runs; script is a command line the
// launcher runs through a shell (su -c, flock -c, sudo -s); ok is false when
// name is not a launcher.
func unwrapLauncher(name string, args []string) (next []string, script string, ok bool) {
	valueFlags, isLauncher := launcherValueFlags[name]
	if !isLauncher {
		return nil, "", false
	}
	if name == "su" || name == "runuser" || name == "flock" {
		script = dashCScript(args)
	}
	for i := 0; i < len(args); {
		a := args[i]
		switch {
		case a == dynamicArg:
			return nil, script, true
		case a == "--":
			return finishLauncher(name, args[i+1:], script)
		case name == "env" && (a == "-S" || a == "--split-string") && i+1 < len(args):
			script = args[i+1]
			i += 2
		case strings.HasPrefix(a, "-") && len(a) > 1:
			if valueFlags[a] && i+1 < len(args) {
				i += 2
			} else {
				i++
			}
		case name == "env" && isAssignment(a):
			i++
		default:
			return finishLauncher(name, args[i:], script)
		}
	}
	return finishLauncher(name, nil, script)
}

// dashCScript returns the command line given to su, runuser or flock with -c
// (or --command=), wherever the option sits before a "--".
func dashCScript(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return ""
		case strings.HasPrefix(a, "--command="):
			return strings.TrimPrefix(a, "--command=")
		case isShortCluster(a, 'c') && i+1 < len(args) && args[i+1] != dynamicArg:
			return args[i+1]
		}
	}
	return ""
}

// finishLauncher consumes the operands a launcher takes before the command it
// runs: timeout's duration and flock's lock file. su and runuser take a user,
// not a command, unless "--" introduced one.
func finishLauncher(name string, rest []string, script string) ([]string, string, bool) {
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
	case "su":
		rest = nil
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

// staticWord returns the text of a word after quote removal, or dynamicArg when
// the shell builds the word at run time (a variable, substitution or glob that
// could stand for anything).
func staticWord(w *syntax.Word) string {
	var b strings.Builder
	if !appendStaticParts(&b, w.Parts) {
		return dynamicArg
	}
	return b.String()
}

func appendStaticParts(b *strings.Builder, parts []syntax.WordPart) bool {
	for _, part := range parts {
		switch p := part.(type) {
		case *syntax.Lit:
			b.WriteString(unescapeLit(p.Value))
		case *syntax.SglQuoted:
			if p.Dollar {
				b.WriteString(decodeANSIC(p.Value))
			} else {
				b.WriteString(p.Value)
			}
		case *syntax.DblQuoted:
			if !appendStaticParts(b, p.Parts) {
				return false
			}
		default:
			return false
		}
	}
	return true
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
