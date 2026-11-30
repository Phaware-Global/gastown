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
Reviewer, which does not run PR code.

It reads the command line, so it catches the usual test and build runners,
scripts started as ./name, scripts handed to a shell or sourced, and the common
interpreters, not every way of running code. "gt reviewer exec" is blocked too.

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
		fmt.Fprintf(os.Stderr, "❌ BLOCKED (%s). Do not run PR code: "+
			"it would run next to your GitHub token.\n"+
			"Read the code instead.\n", what)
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
	// The wrapper does not keep the Reviewer's credentials out of reach of
	// code that looks for them, so it does not lift the ban.
	if _, ok := reviewerExecArgs(name, args); ok {
		return "gt reviewer exec", true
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
