package cmd

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/text/cases"
)

// This file covers the writes whose target the shell words do not show: code
// handed to another language, and targets known only at run time.

// interpreterName matches programs that run code the guard cannot read.
var interpreterName = regexp.MustCompile(`^(python[0-9.]*|pypy3?|node|nodejs|deno|bun|ruby|perl|php|osascript)$`)

// interpreterMemoryCode stands for the path when a command is blocked because
// it gives an interpreter a memory path.
const interpreterMemoryCode = "(interpreter code naming a memory path)"

// interpreterWrite blocks an interpreter that is given a memory path, since
// whether its code writes there cannot be determined. The path may be in the
// words, the code on standard input, a variable or the directory. Code from a
// pipe, or from a file this command wrote, leaves the command unclear.
func (s *shellScope) interpreterWrite(words, args []string, stdin *string, piped bool) (string, bool) {
	given := append([]string{s.cwd}, words...)
	if stdin != nil {
		given = append(given, *stdin)
	}
	for _, v := range s.vars {
		given = append(given, v)
	}
	// Looser than namesMemoryPath: code often joins the path from its parts.
	text := cases.Fold().String(s.expand(strings.Join(given, "\n")))
	if strings.Contains(text, ".claude") && strings.Contains(text, "projects") && strings.Contains(text, "memory") {
		return interpreterMemoryCode, true
	}
	codeFromStdin := slices.Contains(args, "-") || len(operands(args)) == 0
	if codeFromStdin && stdin == nil && piped {
		s.scan.unclear = true
	}
	for _, a := range args {
		if s.scan.written[s.resolve(a)] {
			s.scan.unclear = true
		}
	}
	return "", false
}

// noteTarget leaves the command unclear when where p points is not known until
// it runs, so it is blocked if it also names a memory path.
func (s shellScope) noteTarget(p string) {
	if strings.HasPrefix(p, "$") && p != "$HOME" && !strings.HasPrefix(p, "$HOME/") {
		s.scan.unclear = true
	}
}

// takesTargetsFromXargs reports whether words run, through xargs, a command
// that changes the files xargs appends to it.
func takesTargetsFromXargs(words []string, name string, args []string) bool {
	if !slices.ContainsFunc(words, func(w string) bool { return path.Base(w) == "xargs" }) {
		return false
	}
	switch name {
	case "cp", "ln", "install", "rsync": // the destination is usually spelled out
		return false
	}
	probe := append(slices.Clone(args), "appended")
	return len(writtenFiles(name, probe, func(string) bool { return false })) > 0
}
