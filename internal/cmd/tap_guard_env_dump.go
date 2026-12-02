package cmd

import (
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

// Contract of the env-dump guard.
//
// Threat model: a cooperative agent that prints secret values by accident, for
// example while debugging. The guard is not a sandbox. An agent that sets out to
// get around it can, and so can a command that falls under a known limit below;
// either way the value reaches the transcript and has to be rotated.
//
// Rule: a command is allowed only if the guard can show from its text that no
// secret value reaches output. When a variable name or the text of a script is
// built at run time the guard cannot know it, so it blocks:
//
//   - a command that prints variables by name (printenv, declare, typeset,
//     local, export and readonly with -p or a list of names, env with a name)
//     is given a name that is not a plain literal: an expansion, a command
//     substitution, a glob or a brace list
//   - an indirect expansion or nameref is printed: ${!name}, zsh ${(P)name} and
//     ${(e)name}, bash ${name@P}, and variables declared with -n
//   - eval, sh -c or env -S is given text that contains an expansion
//   - a shell reads its script from stdin, unless that is a here-string or
//     heredoc of literal text, which is then judged like a -c script
//
// Expanding a literal name that is not secret stays allowed (echo $HOME).
//
// Process listings (ps, pgrep, pkill, launchctl procinfo) carry a narrower
// claim: the guard blocks the common accidental forms of listing other
// processes' environments. It judges the words as typed, so it is not a security
// boundary: shell expansion, eval and scripts can get past it. A real boundary
// has to be enforced somewhere other than a check on command text.
//
// Known limits, which are the residual risk:
//
//   - zsh flag delimiters that hide the name, e.g. ${(s:):)NAME}
//   - command names, and arguments other than names and scripts, that are built
//     at run time ($cmd, pkill $flags)
//   - values passed on through anything but a direct assignment: function
//     arguments, loop variables, read, printf -v, files
//   - launchctl print, which includes a service's configured environment
//   - script files, programs in other languages, remote environments (ssh,
//     docker exec), tmux show-environment and set -x tracing

var tapGuardEnvDumpCmd = &cobra.Command{
	Use:   "env-dump",
	Short: "Block commands that print environment values or secret variables",
	Long: `Block Bash commands that would print environment values into an agent
transcript.

A transcript is sent to the model provider and kept in session history, so a
secret printed once has to be rotated. Redacting the output with sed or grep is
not a safe substitute: a pattern that does not match prints everything.

Blocked:
  - env, printenv, set, export, export -p, declare, typeset and readonly when
    they list variables
  - ps in any form but these: the options -A -a -x -c -r -m -f -l -j, -p PIDS,
    -u and -U USERS, -o and -O FIELDS. So dashless BSD words (aux), long
    options, any dash word holding e or E (-ef; use -Af) and fields naming the
    environment are blocked
  - ps with any argument built at run time ($VAR, $$, $(...), backticks, globs,
    braces): look the PID up first and pass it as a literal
  - ps run by xargs, parallel or find -exec, which add words to it
  - printenv, declare -p, typeset or export -p of a secret variable
  - any of these prints, or echo and printf, of an indirect expansion or
    nameref (${!name}, ${name@P}, zsh ${(P)name} and ${(e)name}, declare -n),
    whose target cannot be known
  - printing by name (printenv, declare, typeset, local, export, readonly, env)
    when the name is built at run time: printenv "$n", declare -p $(...), globs
  - eval, sh -c and env -S given text that contains an expansion
  - a shell that reads its script from stdin or a process substitution, unless
    the script is a here-string or heredoc of literal text, which is judged like
    a -c script
  - zsh typeset -m and its relatives, which list variables by pattern
  - echo, printf or print of a secret variable, and heredocs or here-strings
    that print one, including through a variable assigned from it
  - reading /proc/<pid>/environ
  - pgrep -a or --list-full, pgrep or pkill with -f and -l, pkill with -f and
    -I, and launchctl procinfo. On macOS a process that rewrote its title
    (Node's process.title) makes these forms of pgrep and pkill print that
    process's environment
  - any pipeline that starts with one of these, whatever filters follow
  - echo or printf of a secret piped into a program, which cannot be told apart
    from a program that displays its input

A secret variable is an upper-case name containing TOKEN, SECRET, PASSWORD,
PASSWD or CREDENTIAL, or ending in KEY or PAT as its own word (API_KEY,
GITHUB_PAT).

Allowed: pgrep -l (process names), pgrep -f (IDs), pkill -f, the ps forms
not excluded above, listing names only (compgen -e, which is a bash builtin: from zsh run
bash -c 'compgen -e'), presence checks (test -n "$VAR" && echo set,
"${VAR:+set}", ${#VAR}), listing names or array keys by indirection
(${!prefix*}, ${!array[@]}) and passing a secret to a program that uses it. Cutting
env output down to names is blocked: the continuation lines of a multi-line value
get through cut and awk.

For process listings the guard blocks the common accidental forms of listing
other processes' environments. It is not a security boundary: it reads the
command as typed, so shell expansion, eval and scripts can bypass it.

The guard fails closed: an unreadable hook payload, an unterminated quote in a
command that mentions the environment, and nesting too deep to follow are all
blocked.

Exit codes:
  0 - Operation allowed
  2 - Operation BLOCKED`,
	RunE: runTapGuardEnvDump,
}

func init() {
	tapGuardCmd.AddCommand(tapGuardEnvDumpCmd)
}

func runTapGuardEnvDump(cmd *cobra.Command, args []string) error {
	// A terminal means a person ran the guard by hand; there is no payload.
	if isStdinTerminal() {
		return nil
	}
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		printEnvDumpBlock("the hook payload could not be read")
		return NewSilentExit(2)
	}
	command := extractCommand(input)
	if command == "" {
		printEnvDumpBlock("the hook payload carries no command to inspect")
		return NewSilentExit(2)
	}
	if reason := envDumpReason(command); reason != "" {
		printEnvDumpBlock(reason)
		return NewSilentExit(2)
	}
	return nil
}

// printEnvDumpBlock does not repeat the command, which may itself hold a value.
func printEnvDumpBlock(reason string) {
	fmt.Fprintf(os.Stderr, `
❌ ENVIRONMENT PRINT BLOCKED: %s

Command output goes into the session transcript, so a printed secret must be
rotated. Do not retry with a sed or grep redaction.

  Is a variable set?   test -n "$VAR" && echo set
  Which names exist?   bash -c 'compgen -e'
  Need the value?      pass "$VAR" straight to the program that uses it
  Feeding a tool?      let it read the environment (e.g. GH_TOKEN), or a file: cmd --password-stdin < file

`, reason)
}

// maxEnvScriptDepth bounds how far nested scripts (sh -c, eval, $(...)) are
// followed before the command is refused.
const maxEnvScriptDepth = 8

var (
	secretVarName = regexp.MustCompile(`TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIAL|APIKEY|(^|_)(KEY|PAT)$`)
	upperVarName  = regexp.MustCompile(`^[A-Z0-9_]+$`)
	plainVarName  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// assignmentWord matches NAME=value, also when part of NAME is expanded.
	assignmentWord = regexp.MustCompile(`^(?:[A-Za-z0-9_]|\$\{?[A-Za-z0-9_]+\}?)+(\[[^=]*\])?\+?=`)
	digitsOnly     = regexp.MustCompile(`^[0-9]+$`)
	// procEnviron matches a path argument, not prose that mentions one.
	procEnviron = regexp.MustCompile(`^/proc/(\$\([^)]*\)|\S)*environ$`)
	// suspiciousText decides whether a command that cannot be parsed is
	// refused.
	suspiciousText = regexp.MustCompile(`\b(env|printenv|set|export|declare|typeset|readonly|environ|pgrep|pkill|procinfo)\b|\$\{?[A-Z0-9_]*(TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIAL|KEY|PAT)`)
)

func isSecretVarName(name string) bool {
	return upperVarName.MatchString(name) && secretVarName.MatchString(name)
}

// envDumpReason says why command would print environment values, or "" when it
// would not.
func envDumpReason(command string) string {
	scan := &envScan{tainted: map[string]bool{}, namerefs: map[string]bool{}}
	return scan.script(command, 0)
}

type envScan struct {
	tainted  map[string]bool // variables assigned from a secret
	namerefs map[string]bool // variables declared with -n
	appended bool            // the command gets words from xargs or find
}

// secretRef returns the first secret variable w expands.
func (s *envScan) secretRef(w envWord) string {
	for _, ref := range w.refs {
		if s.namerefs[ref] {
			return indirectRef
		}
		if ref == indirectRef || isSecretVarName(ref) || s.tainted[ref] {
			return ref
		}
	}
	return ""
}

func (s *envScan) script(script string, depth int) string {
	if depth > maxEnvScriptDepth {
		return "the command nests too deeply to inspect"
	}
	pipelines, err := lexEnvScript(script)
	if err != nil {
		if suspiciousText.MatchString(script) {
			return "the command cannot be parsed (" + err.Error() + ")"
		}
		return ""
	}
	for _, p := range pipelines {
		for _, c := range p {
			if reason := s.command(c, depth); reason != "" {
				return reason
			}
		}
	}
	return ""
}

func (s *envScan) command(c envCommand, depth int) string {
	words := slices.Clone(c.words)
	for _, r := range c.redirects {
		words = append(words, r.target)
	}
	for _, h := range c.heredocs {
		words = append(words, h.body)
	}
	for _, w := range words {
		for _, sub := range w.subs {
			if reason := s.script(sub, depth+1); reason != "" {
				return reason
			}
		}
	}
	for _, r := range c.redirects {
		if r.op == "<" && procEnviron.MatchString(r.target.text) {
			return "reading a process environment file"
		}
	}
	return s.run(c.words, c, depth)
}

// envWrappers are the programs that run another command, beyond those the
// memory-write guard already knows.
var envWrappers = map[string]map[string]bool{
	"caffeinate": {"-t": true, "-w": true},
	"noglob":     {},
	"nocorrect":  {},
	"watch":      {"-n": true},
}

// run judges the simple command in words, which is c's words or what is left of
// them after a wrapper.
func (s *envScan) run(words []envWord, c envCommand, depth int) string {
	for len(words) > 0 {
		w := words[0].text
		if shellKeywords[w] {
			words = words[1:]
			continue
		}
		m := shellAssignment.FindStringSubmatch(w)
		if m == nil {
			break
		}
		s.assign(m[1], words[0])
		words = words[1:]
	}
	if len(words) == 0 {
		return ""
	}
	name, args := path.Base(words[0].text), words[1:]

	valueFlags, wrapper := wrapperValueFlags[name]
	if !wrapper {
		valueFlags, wrapper = envWrappers[name]
	}
	if wrapper && name != "env" {
		if name == "xargs" {
			defer func(was bool) { s.appended = was }(s.appended)
			s.appended = true
		}
		for len(args) > 0 && strings.HasPrefix(args[0].text, "-") {
			flag := args[0].text
			if name == "command" && (flag == "-v" || flag == "-V") {
				return ""
			}
			// xargs also takes a cluster that ends in a value letter (-0n 1).
			clustered := name == "xargs" && len(flag) > 2 && !strings.HasPrefix(flag, "--") &&
				strings.Trim(flag[1:len(flag)-1], "0oprtx") == "" && valueFlags["-"+flag[len(flag)-1:]]
			if (valueFlags[flag] || clustered) && len(args) > 1 {
				args = args[1:]
			}
			args = args[1:]
		}
		if name == "timeout" && len(args) > 0 { // the duration
			args = args[1:]
		}
		return s.run(args, c, depth)
	}

	for _, a := range args {
		if procEnviron.MatchString(a.text) && !slices.Contains([]string{"ls", "stat", "test", "[", "echo", "printf"}, name) {
			return "reading a process environment file"
		}
	}

	switch name {
	case "env":
		return s.env(args, c, depth)
	case "printenv":
		return s.printenv(args)
	case "set":
		if len(args) == 0 {
			return "bare set lists every variable"
		}
	case "export", "declare", "typeset", "readonly", "local":
		return s.declare(name, args)
	case "parallel":
		// parallel takes its command as words or as one string.
		if slices.ContainsFunc(args, func(a envWord) bool { return psInText.MatchString(a.text) }) {
			return psAppendedReason
		}
	case "find":
		return s.findExec(args, c, depth)
	case "ps":
		if s.appended {
			return psAppendedReason
		}
		if !psAllowed(args) {
			return "this ps form is not on the allowed list, since ps can print process environments. Allowed: " + psAllowedForms
		}
	case "pgrep", "pkill":
		if pgrepShowsArguments(name, args) {
			return "this " + name + " form can print other processes' arguments and environments (use pgrep -l name, or pgrep -f pattern for IDs)"
		}
	case "launchctl":
		if len(args) > 0 && args[0].text == "procinfo" {
			return "launchctl procinfo prints a process's environment"
		}
	case "echo", "printf", "print":
		// Blocked even when piped on: the next program may display its input.
		for _, a := range args {
			if ref := s.secretRef(a); ref != "" {
				return name + " prints " + printed(ref)
			}
		}
		return s.stdinPrint(c)
	case "cat", "tee", "head", "tail", "less", "more", "sed", "awk", "grep", "rev", "base64", "xxd", "od":
		return s.stdinPrint(c)
	case "bash", "sh", "zsh", "dash", "ksh":
		return s.shell(name, args, c, depth)
	case "source", ".":
		if len(args) > 0 && isProcessSubstitution(args[0]) {
			return name + " runs a script built at run time"
		}
		if len(args) > 0 && isStdinPath(args[0].text) {
			return s.stdinScript(name, c, depth)
		}
	case "eval":
		text := make([]string, len(args))
		for i, a := range args {
			if a.dynamic {
				return "eval runs text built at run time"
			}
			text[i] = a.text
		}
		return s.script(strings.Join(text, " "), depth+1)
	}
	return ""
}

const psAppendedReason = "xargs, parallel and find -exec add words to ps that the guard cannot see (run ps by itself with literal PIDs)"

// psInText matches ps standing as a word of a command string.
var psInText = regexp.MustCompile(`(^|[\s;&|(/])ps($|[\s;&|)])`)

// findExec judges the commands find runs, each of which gets file names added.
func (s *envScan) findExec(args []envWord, c envCommand, depth int) string {
	defer func(was bool) { s.appended = was }(s.appended)
	s.appended = true
	for i := 0; i < len(args); i++ {
		switch args[i].text {
		case "-exec", "-execdir", "-ok", "-okdir":
		default:
			continue
		}
		end := i + 1
		for end < len(args) && args[end].text != ";" && args[end].text != "+" {
			end++
		}
		if reason := s.run(args[i+1:end], c, depth); reason != "" {
			return reason
		}
		i = end
	}
	return ""
}

func isProcessSubstitution(w envWord) bool {
	return w.dynamic && strings.HasPrefix(w.text, "<(")
}

func isStdinPath(p string) bool {
	return p == "/dev/stdin" || p == "/dev/fd/0" || p == "/proc/self/fd/0"
}

// shell judges a shell by where its script comes from: a -c operand, a script
// file or stdin.
func (s *envScan) shell(name string, args []envWord, c envCommand, depth int) string {
	operand, command, stdin := shellOperand(name, args)
	switch {
	case operand == nil && !stdin && slices.ContainsFunc(args, func(a envWord) bool { return a.text == "--version" || a.text == "--help" }):
		return ""
	case command:
		if operand == nil {
			return ""
		}
		return s.literalScript(name+" -c", *operand, depth)
	case stdin || operand == nil || isStdinPath(operand.text):
		return s.stdinScript(name, c, depth)
	case isProcessSubstitution(*operand):
		return name + " runs a script built at run time"
	}
	// The script is a file, which may still run what a heredoc feeds it.
	for _, h := range c.heredocs {
		if reason := s.script(h.body.text, depth+1); reason != "" {
			return reason
		}
	}
	return ""
}

// literalScript judges the script in w, which has to be literal text.
func (s *envScan) literalScript(runner string, w envWord, depth int) string {
	if w.dynamic {
		return runner + " runs text built at run time"
	}
	return s.script(w.text, depth+1)
}

// stdinScript judges the script runner reads from stdin. Only a here-string or
// heredoc shows what that is.
func (s *envScan) stdinScript(runner string, c envCommand, depth int) string {
	var scripts []envWord
	for _, r := range c.redirects {
		switch r.op {
		case "<<<":
			scripts = append(scripts, r.target)
		case "<":
			return runner + " reads its script from a redirect"
		}
	}
	for _, h := range c.heredocs {
		scripts = append(scripts, h.body)
	}
	if len(scripts) == 0 {
		return runner + " reads its script from stdin"
	}
	for _, w := range scripts {
		if reason := s.literalScript(runner, w, depth); reason != "" {
			return reason
		}
	}
	return ""
}

// shellOperand returns a shell's first operand, which is the script with -c and
// the script file otherwise. Other options may stand on either side of -c or
// share its word. stdin reports -s, which makes every operand a parameter.
func shellOperand(shell string, args []envWord) (operand *envWord, command, stdin bool) {
	for i := 0; i < len(args); i++ {
		a := args[i].text
		switch {
		case a == "--" || a == "-":
			if i+1 < len(args) {
				operand = &args[i+1]
			}
			return operand, command, stdin
		case strings.HasPrefix(a, "--"):
			if a == "--rcfile" || a == "--init-file" || a == "--emulate" {
				i++
			}
		case len(a) > 1 && (a[0] == '-' || a[0] == '+'):
			values := 0
			for j := 1; j < len(a); j++ {
				switch a[j] {
				case 'c':
					command = command || a[0] == '-'
				case 's':
					stdin = stdin || a[0] == '-'
				case 'o', 'O':
					values++
					// zsh and ksh also take the option name in the same word.
					if (shell == "zsh" || shell == "ksh") && j+1 < len(a) {
						values--
						j = len(a)
					}
				}
			}
			i += values
		default:
			return &args[i], command, stdin
		}
	}
	return nil, command, stdin
}

func (s *envScan) assign(name string, w envWord) {
	if s.secretRef(w) != "" {
		s.tainted[name] = true
	}
}

// printed says what printing the ref found by secretRef would reveal.
func printed(ref string) string {
	if ref == indirectRef {
		return "an indirect expansion, whose target may be a secret"
	}
	return "the secret variable " + ref
}

// stdinPrint judges a heredoc or here-string fed to a program that prints its
// input.
func (s *envScan) stdinPrint(c envCommand) string {
	var inputs []envWord
	for _, r := range c.redirects {
		if r.op == "<<<" {
			inputs = append(inputs, r.target)
		}
	}
	for _, h := range c.heredocs {
		inputs = append(inputs, h.body)
	}
	for _, in := range inputs {
		if ref := s.secretRef(in); ref != "" {
			return "this prints " + printed(ref)
		}
	}
	return ""
}

// env judges env, which prints the environment unless it is given a command.
func (s *envScan) env(args []envWord, c envCommand, depth int) string {
	for len(args) > 0 {
		a := args[0].text
		switch {
		case a == "--help" || a == "--version":
			return ""
		case a == "-u" || a == "-C" || a == "-P":
			if len(args) > 1 {
				args = args[1:]
			}
		case a == "-S" || a == "--split-string":
			if len(args) > 1 {
				return s.literalScript("env -S", args[1], depth)
			}
		case strings.HasPrefix(a, "-"):
		case shellAssignment.MatchString(a):
			s.assign(shellAssignment.FindStringSubmatch(a)[1], args[0])
		case args[0].dynamic:
			return "env is given a name built at run time"
		default:
			return s.run(args, c, depth)
		}
		args = args[1:]
	}
	return "env with no command prints the whole environment"
}

func (s *envScan) printenv(args []envWord) string {
	var names []string
	for _, a := range args {
		switch {
		case a.dynamic:
			return "printenv is given a name built at run time"
		case a.text == "--help" || a.text == "--version":
			return ""
		case !strings.HasPrefix(a.text, "-"):
			names = append(names, a.text)
		}
	}
	for _, n := range names {
		if isSecretVarName(n) || s.tainted[n] {
			return "printenv prints the secret variable " + n
		}
	}
	if len(names) > 0 {
		return ""
	}
	return "bare printenv prints the whole environment"
}

// declare judges export and its relatives, which list variables when given no
// name and print the named ones with -p.
func (s *envScan) declare(builtin string, args []envWord) string {
	var flags string
	var names []envWord
	for _, a := range args {
		if len(a.text) > 1 && (a.text[0] == '-' || a.text[0] == '+') {
			if a.dynamic {
				return builtin + " is given options built at run time"
			}
			flags += a.text[1:]
			continue
		}
		names = append(names, a)
	}
	if strings.ContainsAny(flags, "fF") { // functions, not variables
		return ""
	}
	// zsh -m takes the names as patterns and prints whatever matches.
	pattern := strings.Contains(flags, "m") &&
		slices.ContainsFunc(names, func(w envWord) bool { return !strings.Contains(w.text, "=") })
	if pattern {
		return builtin + " -m lists the variables matching a pattern and their values"
	}
	// A number after zsh's -p picks the print format; it is not a name.
	if strings.Contains(flags, "p") &&
		!slices.ContainsFunc(names, func(w envWord) bool { return strings.Trim(w.text, "0123456789") != "" }) {
		names = nil
	}
	if len(names) == 0 {
		if builtin == "local" && flags == "" {
			return ""
		}
		return builtin + " with no variable name lists variables and their values"
	}
	prints := strings.Contains(flags, "p") ||
		flags == "" && (builtin == "declare" || builtin == "typeset")
	// export -n removes the export attribute; elsewhere -n makes a nameref.
	nameref := builtin != "export" && strings.Contains(flags, "n")
	printing := strings.Contains(flags, "p")
	for _, w := range names {
		name, _, _ := strings.Cut(w.text, "=")
		assigned := assignmentWord.MatchString(w.text)
		literal := !w.dynamic && plainVarName.MatchString(name)
		if nameref {
			s.namerefs[strings.TrimSuffix(name, "+")] = true
		}
		switch {
		case assigned && !printing:
			s.assign(strings.TrimSuffix(name, "+"), w)
		case !literal && !digitsOnly.MatchString(w.text):
			return builtin + " is given a name built at run time"
		case prints && s.namerefs[name]:
			return builtin + " prints " + printed(indirectRef)
		case prints && (isSecretVarName(name) || s.tainted[name]):
			return builtin + " prints the secret variable " + name
		}
	}
	return ""
}

// ps is denied by default. These are the option letters that are accepted: the
// ones that stand alone and the ones that take a value.
const (
	psFlags      = "Aaxcrmflj"
	psValueFlags = "poOUu"
)

const psAllowedForms = "the options -A -a -x -c -r -m -f -l -j, -p PIDS, -u and -U USERS, " +
	"-o and -O FIELDS (no environment fields); no dashless BSD words such as aux, " +
	"no long options, no e or E anywhere in a dash word (use -A, not -e), and " +
	"no $, backticks or other expansions (look the PID up first and type it)"

var (
	psPIDList  = regexp.MustCompile(`^[0-9]+([, ]+[0-9]+)*$`)
	psUserList = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*([, ]+[A-Za-z0-9_][A-Za-z0-9_.-]*)*$`)
	// psFieldName is an output keyword, with the width procps accepts.
	psFieldName = regexp.MustCompile(`^[%A-Za-z0-9_]*(:[0-9]+)?$`)
	psEnvField  = regexp.MustCompile(`(?i)^env(iron(ment)?)?(:[0-9]+)?$`)
)

// psAllowed reports whether every word of a ps command, as typed, is literal and
// is an accepted dash option or the value of one. A word built at run time is
// refused wherever it stands, since an unquoted expansion can split into more
// options. Anything else is refused, because ps reads a
// dashless word as BSD options, where E prints process environments, even with
// a PID attached (E1, eww$$). A dash word holding e or E is refused whole: -E
// prints environments, and so does -e in legacy mode.
//
// This catches the common accidental forms of listing other processes'
// environments. It is not a security boundary: shell expansion, eval and scripts
// can bypass a check on typed words.
func psAllowed(args []envWord) bool {
	if slices.ContainsFunc(args, func(a envWord) bool { return a.dynamic || strings.ContainsAny(a.text, "$`") }) {
		return false
	}
	for i := 0; i < len(args); i++ {
		word := args[i].text
		if len(word) < 2 || word[0] != '-' || strings.ContainsAny(word, "eE") {
			return false
		}
		flags, value, letter := word[1:], args[i], byte(0)
		if v := strings.IndexAny(flags, psValueFlags); v >= 0 {
			flags, value.text, letter = flags[:v], flags[v+1:], flags[v]
		}
		if strings.Trim(flags, psFlags) != "" {
			return false
		}
		if letter == 0 {
			continue
		}
		if value.text == "" {
			if i+1 == len(args) {
				return false
			}
			i++
			value = args[i]
		}
		if !psValueAllowed(letter, value) {
			return false
		}
	}
	return true
}

// psValueAllowed judges the literal value of a ps option.
func psValueAllowed(letter byte, value envWord) bool {
	switch {
	case letter == 'o' || letter == 'O':
		for _, field := range strings.FieldsFunc(value.text, func(r rune) bool { return strings.ContainsRune(", \t\n", r) }) {
			name, _, _ := strings.Cut(field, "=")
			if !psFieldName.MatchString(name) || psEnvField.MatchString(name) {
				return false
			}
		}
		return true
	case letter == 'p':
		return psPIDList.MatchString(value.text)
	}
	return psUserList.MatchString(value.text)
}

// signalOption matches a signal given as pkill's first argument, whose letters
// are not options.
var signalOption = regexp.MustCompile(`(?i)^-(SIG)?(HUP|INT|QUIT|ILL|TRAP|ABRT|EMT|FPE|KILL|BUS|SEGV|SYS|PIPE|ALRM|TERM|URG|STOP|TSTP|CONT|CHLD|TTIN|TTOU|IO|XCPU|XFSZ|VTALRM|PROF|WINCH|INFO|USR1|USR2)$`)

// pgrepShowsArguments reports the pgrep and pkill forms that print full argument
// lists: -l with -f, pkill -I with -f (the confirmation prompt), and pgrep -a or
// --list-full (procps). On macOS -a means something else to pkill.
func pgrepShowsArguments(name string, args []envWord) bool {
	pkill := name == "pkill"
	if pkill && len(args) > 0 && signalOption.MatchString(args[0].text) {
		args = args[1:]
	}
	var full, long bool
	for i := 0; i < len(args); i++ {
		a := args[i].text
		switch {
		case a == "--":
			return full && long
		case a == "--list-full":
			return true
		case a == "--full":
			full = true
		case a == "--list-name":
			long = true
		case strings.HasPrefix(a, "--") || !strings.HasPrefix(a, "-"):
		default:
		letters:
			for j := 1; j < len(a); j++ {
				switch a[j] {
				case 'a':
					if !pkill {
						return true
					}
				case 'I':
					long = long || pkill
				case 'f':
					full = true
				case 'l':
					long = true
				case 'd', 'F', 'g', 'G', 'P', 's', 't', 'u', 'U':
					// The rest of the word, or the next word, is the value.
					if j == len(a)-1 {
						i++
					}
					break letters
				}
			}
		}
	}
	return full && long
}
