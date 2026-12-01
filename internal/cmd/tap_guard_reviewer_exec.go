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
directly: go test, build or vet; cargo test or build; pytest; and the test and
build scripts of npm, pnpm, yarn and bun. Installs, make, shells and scripts
stay blocked, wrapped or not.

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

// toolValueFlags are flags that may precede the subcommand and take a value.
var toolValueFlags = map[string]bool{"-C": true, "--prefix": true, "--cwd": true, "--dir": true}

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
	var positional []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case toolValueFlags[a]:
			i++
		case !strings.HasPrefix(a, "-"):
			positional = append(positional, a)
		}
	}
	if len(positional) == 0 {
		return false
	}
	if slices.Contains(wrappedSubcommands[name], positional[0]) {
		return true
	}
	runsScripts := name == "npm" || name == "pnpm" || name == "yarn" || name == "bun"
	return runsScripts && positional[0] == "run" && len(positional) > 1 &&
		testOrBuildScript.MatchString(positional[1])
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
			if what, found := prCodeInCommand(words, stdin, fed, depth); found {
				return what, true
			}
			// A pipe carries over the line breaks that may follow it.
			if tok.text == "|" || len(words) > 0 || tok.text != ";" {
				fed = tok.text == "|"
			}
			words, stdin, op = nil, nil, ""
		case tok.text == "":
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
			words = append(words, tok.text)
		}
	}
	return "", false
}

// prCodeInCommand checks one simple command, fed stdin if non-nil or else a
// pipe or file if fed.
func prCodeInCommand(words []string, stdin *string, fed bool, depth int) (string, bool) {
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
		// Only the gt on PATH is the wrapper: ./gt may be a file from the PR.
		if words[len(words)-len(args)-1] == name && mayWrap(wrapped) {
			return "", false
		}
		return "gt reviewer exec with something other than a test or build", true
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
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case toolValueFlags[a]:
			i++
		case strings.HasPrefix(a, "-"):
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
