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

var tapGuardReviewerExecCmd = &cobra.Command{
	Use:   "reviewer-exec",
	Short: "Block commands that run PR code",
	Long: `Block the common ways of running a pull request's code. Registered for the
Reviewer, which runs PR tests and builds only through "gt reviewer exec".

It reads the command line, so it catches the usual test and build runners,
scripts started as ./name, scripts handed to a shell or sourced, and the common
interpreters, not every way of running code.

"gt reviewer exec" is allowed when what it wraps is a test or build named
directly: go test, build or vet; cargo test or build; pytest; the test and
build scripts of npm, pnpm, yarn and bun; or a command the session's rig lists
in review.test_commands. "--sandbox --selftest", which takes no command, is
allowed too. Installs, make, shells and scripts stay blocked, wrapped or not.
The wrapper must be the first word of the command line: an assignment, wrapper
or earlier statement before it, or a word that the shell may drop or expand
before the subcommand, is refused.

Reads the tool input from stdin in the Claude Code hook protocol.

Exit codes:
  0 - Operation allowed
  2 - Operation BLOCKED`,
	RunE: func(_ *cobra.Command, _ []string) error {
		input, err := io.ReadAll(os.Stdin)
		if err != nil {
			return nil // fail open
		}
		command := extractCommand(input)
		what, found := runsPRCode(command)
		if !found {
			return nil
		}
		fmt.Fprintf(os.Stderr, "❌ BLOCKED (%s). Do not run PR code next to your "+
			"GitHub token.\n"+
			"Tests and builds run only through the wrapper, e.g.\n"+
			"  gt reviewer exec -- go -C \"$PWD\" test ./...\n"+
			"Installs, lifecycle scripts, make, shells and scripts stay forbidden.\n", what)
		if commands := rigTestCommands(); len(commands) > 0 {
			fmt.Fprintf(os.Stderr, "This rig also allows, after \"gt reviewer exec --\":\n  %s\n",
				strings.Join(commands, "\n  "))
		}
		return NewSilentExit(2)
	},
}

func init() {
	tapGuardCmd.AddCommand(tapGuardReviewerExecCmd)
}

// prCodeSubcommands are the subcommands of each tool that run the project's
// code. An empty list means any use of the tool does.
var prCodeSubcommands = map[string][]string{
	"go":     {"test", "run", "generate"},
	"make":   nil,
	"npm":    {"test", "t", "run", "run-script", "exec", "start", "install", "i", "add", "ci"},
	"pnpm":   {"test", "t", "run", "exec", "start", "install", "i", "add", "ci"},
	"yarn":   {"test", "run", "exec", "start", "install", "add"},
	"bun":    {"test", "run", "x", "install", "i", "add"},
	"npx":    nil,
	"pytest": nil,
	"cargo":  {"test", "run", "build", "bench"},
}

// interpreterName matches programs that run whatever code they are handed, as a
// file, an option or standard input.
var interpreterName = regexp.MustCompile(`^(python[0-9.]*|node|nodejs|ruby|perl|php)$`)

// toolValueFlags lists, per tool, the flags that may precede the subcommand and
// take a value. Inside "gt reviewer exec" any other flag there is refused.
var toolValueFlags = map[string]map[string]bool{
	"go":    {"-C": true},
	"cargo": {"-C": true},
	"npm":   {"-C": true, "--prefix": true, "-w": true, "--workspace": true},
	"pnpm":  {"-C": true, "--dir": true, "-F": true, "--filter": true},
	"yarn":  {"--cwd": true},
	"bun":   {"--cwd": true},
	"npx":   {"--prefix": true},
}

// globalFlag classifies a flag word before the subcommand of tool: whether the
// tool's table lists it, and whether its value is the next word. A long flag
// may carry its value as --flag=value.
func globalFlag(tool, flag string) (known, valueFollows bool) {
	flags := toolValueFlags[tool]
	if name, _, attached := strings.Cut(flag, "="); attached && strings.HasPrefix(flag, "--") {
		return flags[name], false
	}
	return flags[flag], flags[flag]
}

// unreadableWord reports whether the shell may drop, split or expand w, so that
// the words after it are not where the guard reads them. It is true of an empty
// word, a substitution, a parameter, and glob or brace characters. $PWD is
// always set, so it is the one word of this kind that is read as it stands.
func unreadableWord(w string) bool {
	if w == "$PWD" || w == "${PWD}" {
		return false
	}
	return w == "" || strings.ContainsAny(w, "$`*?[{}")
}

// wrappedSubcommands are the subcommands of each tool that "gt reviewer exec"
// may run: those that test or build.
var wrappedSubcommands = map[string][]string{
	"go":    {"test", "build", "vet"},
	"cargo": {"test", "build"},
	"npm":   {"test", "t"},
	"pnpm":  {"test", "t"},
	"yarn":  {"test", "build"},
	"bun":   {"test"},
}

// testOrBuildScript matches the package.json scripts that may be run by name,
// which leaves out the install lifecycle ones.
var testOrBuildScript = regexp.MustCompile(`^(test|build)(:[\w.:-]+)?$`)

// mayWrap reports whether "gt reviewer exec" may run argv. It is an allow list,
// and the program must be a bare name: a path may be a file from the PR.
func mayWrap(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	name, args := argv[0], argv[1:]
	switch name {
	case "--help", "-h":
		return len(args) == 0
	case "pytest":
		return true
	case "python", "python3":
		return len(args) > 1 && args[0] == "-m" && args[1] == "pytest"
	}
	// Fail closed: a flag the tool's table does not list could take a value that
	// is then read as the subcommand, so it is refused.
	runsScripts := name == "npm" || name == "pnpm" || name == "yarn" || name == "bun"
	var positional []string
	want := 1 // the subcommand, and the script name after "run"
	for i := 0; i < len(args) && len(positional) < want; i++ {
		a := args[i]
		if unreadableWord(a) {
			return false
		}
		if !strings.HasPrefix(a, "-") {
			positional = append(positional, a)
			if runsScripts && len(positional) == 1 && a == "run" {
				want = 2
			}
			continue
		}
		known, valueFollows := globalFlag(name, a)
		if !known {
			return false
		}
		if valueFollows {
			i++
			if i < len(args) && unreadableWord(args[i]) {
				return false
			}
		}
	}
	if len(positional) < want {
		return false
	}
	if want == 2 {
		return testOrBuildScript.MatchString(positional[1])
	}
	return slices.Contains(wrappedSubcommands[name], positional[0])
}

// rigTestCommands returns the session rig's review.test_commands. The town and
// rig come from the environment the session was started with, never from the
// working directory, which may be a PR's. Settings that do not load add nothing.
func rigTestCommands() []string {
	rig, townRoot := os.Getenv("GT_RIG"), sessionTownRoot()
	if rig == "" || townRoot == "" {
		return nil
	}
	_, settings, err := loadRigReview(townRoot, rig)
	if err != nil || settings == nil {
		return nil
	}
	return settings.TestCommands
}

// isRigTestCommand reports whether argv starts with the words of one of
// commands, once the flags that say where the project is are set aside.
func isRigTestCommand(argv, commands []string) bool {
	if len(argv) == 0 {
		return false
	}
	words := []string{argv[0]}
	args := argv[1:]
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			words = append(words, args[i:]...)
			break
		}
		known, valueFollows := globalFlag(argv[0], a)
		switch {
		case !known:
			words = append(words, a)
		case unreadableWord(a):
			return false
		case valueFollows:
			if i++; i < len(args) && unreadableWord(args[i]) {
				return false
			}
		}
	}
	return slices.ContainsFunc(commands, func(command string) bool {
		want := strings.Fields(command)
		return len(want) > 0 && len(words) >= len(want) && slices.Equal(words[:len(want)], want)
	})
}

// isSandboxSelftest reports whether the wrapper's arguments ask for the sandbox
// self-test, which runs no command of the caller's.
func isSandboxSelftest(args, wrapped []string) bool {
	return len(wrapped) == 0 && slices.Contains(args, "--selftest")
}

// envString returns the command line that "env -S" packs into one argument,
// followed by the words after it.
func envString(words []string) (string, bool) {
	env := slices.IndexFunc(words, func(w string) bool { return path.Base(w) == "env" })
	if env < 0 {
		return "", false
	}
	for i := env + 1; i < len(words) && strings.HasPrefix(words[i], "-"); i++ {
		flag, rest := words[i], words[i+1:]
		packed, found := strings.CutPrefix(flag, "--split-string")
		if !found && !strings.HasPrefix(flag, "--") {
			_, packed, found = strings.Cut(flag, "S")
		}
		if found {
			if packed = strings.TrimPrefix(packed, "="); packed == "" && len(rest) > 0 {
				packed, rest = rest[0], rest[1:]
			}
			return strings.Join(append([]string{packed}, rest...), " "), true
		}
		if wrapperValueFlags["env"][flag] {
			i++
		}
	}
	return "", false
}

// runsPRCode returns why command is blocked: the first part of it that runs PR
// code, or that it cannot be read well enough to tell.
func runsPRCode(command string) (string, bool) {
	return prCodeInText(command, 0)
}

func prCodeInText(text string, depth int) (string, bool) {
	unclear := false
	tokens := lexer{unclear: &unclear}.split(text)
	if what, found := prCodeInTokens(tokens, depth); found {
		return what, true
	}
	if unclear {
		return "shell syntax that cannot be read for certain", true
	}
	return "", false
}

func prCodeInTokens(tokens []shellToken, depth int) (string, bool) {
	if depth > maxShellDepth && len(tokens) > 0 {
		return "commands nested too deep to read", true
	}
	var (
		words []string
		start int     // index of the current command's first word
		stdin *string // text the current command is fed
		fed   bool    // the current command reads a pipe or a file
		op    string  // redirect operator awaiting its target
	)
	for i := 0; i <= len(tokens); i++ {
		var tok shellToken
		end := i == len(tokens)
		if !end {
			tok = tokens[i]
			if what, found := prCodeInTokens(tok.sub, depth+1); found {
				return what, true
			}
		}
		switch {
		case tok.stdin != nil:
			stdin = tok.stdin
		case tok.op && (tok.text == opWrite || tok.text == opRedirect || tok.text == opHereString):
			op = tok.text
		case end || tok.op:
			// Anything before the command line's first word may change what that
			// word runs, so only a command that starts the line is the first.
			if what, found := prCodeInCommand(words, stdin, fed, depth, depth == 0 && start == 0); found {
				return what, true
			}
			// A pipe carries over the line breaks that may follow it.
			if tok.text == "|" || len(words) > 0 || tok.text != ";" {
				fed = tok.text == "|"
			}
			words, stdin, op = nil, nil, ""
		case tok.text == "" && tok.sub != nil: // carries the commands of a substitution
		case op != "":
			switch op {
			case opHereString:
				text := tok.text
				stdin = &text
			case opRedirect:
				fed = true
			}
			op = ""
		default:
			if len(words) == 0 {
				start = i
			}
			words = append(words, tok.text)
		}
	}
	return "", false
}

// prCodeInCommand checks one simple command, fed stdin if non-nil or else a
// pipe or file if fed. first is whether it is the first word of the whole
// command line.
func prCodeInCommand(words []string, stdin *string, fed bool, depth int, first bool) (string, bool) {
	nested := func(text string) (string, bool) { return prCodeInText(text, depth+1) }
	if line, ok := envString(words); ok {
		return nested(line)
	}
	scope := shellScope{keepReviewerExec: true}
	name, args := scope.commandName(words)
	if name == "" {
		return "", false
	}
	if wrapped, ok := reviewerExecArgs(name, args); ok {
		// The wrapper is only the gt that the shell finds on PATH, and the
		// assignments, wrappers and earlier statements that can change PATH or
		// what the shell loads make that gt a file from the PR. So gt must be the
		// first word of the line, and no other prefix is allowed. ./gt is not it.
		program := len(words) - len(args) - 1
		if first && program == 0 && words[0] == name &&
			(mayWrap(wrapped) || isSandboxSelftest(args, wrapped) || isRigTestCommand(wrapped, rigTestCommands())) {
			return "", false
		}
		return "gt reviewer exec that is not the first word of the command, or that wraps something other than a test or build", true
	}
	if name == "eval" {
		return nested(strings.Join(args, " "))
	}
	if interpreterName.MatchString(name) {
		asks := len(args) == 1 && (args[0] == "--version" || args[0] == "--help")
		return name, !asks
	}
	if program := words[len(words)-len(args)-1]; strings.HasPrefix(program, "./") {
		return program, true
	}
	if isSource(name) && len(args) > 0 {
		return name + " " + args[0], true
	}
	if isShell(name) {
		// These run no script.
		if len(args) == 1 && (args[0] == "--version" || args[0] == "--help") {
			return "", false
		}
		in := scope.shellInput(args)
		switch {
		case in.hasC && in.unknown:
			return name + " -c with an unrecognized option", true
		case in.hasC:
			return nested(in.command)
		case !in.fromStdin:
			return name + " " + in.script, true
		case stdin != nil:
			return nested(*stdin)
		case fed:
			return name + " reading a script from a pipe or file", true
		}
		return "", false
	}
	subcommands, known := prCodeSubcommands[name]
	if !known {
		return "", false
	}
	if subcommands == nil {
		return name, true
	}
	// A word the shell may drop or split could shift the subcommand, so the
	// words up to it must be readable.
	unclear := name + " with a word the shell may drop or expand"
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case unreadableWord(a):
			return unclear, true
		case strings.HasPrefix(a, "-"):
			if _, valueFollows := globalFlag(name, a); valueFollows {
				i++
				if i < len(args) && unreadableWord(args[i]) {
					return unclear, true
				}
			}
		case slices.Contains(subcommands, a):
			return name + " " + a, true
		default:
			return "", false
		}
	}
	// A bare "yarn" installs.
	asksAbout := func(a string) bool { return a == "-v" || a == "--version" || a == "-h" || a == "--help" }
	if name == "yarn" && !slices.ContainsFunc(args, asksAbout) {
		return name, true
	}
	return "", false
}
