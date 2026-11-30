package cmd

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/text/cases"
)

// This file covers the writes whose target the shell words do not show: code
// handed to another language, targets known only at run time, and removals of
// a directory that holds memory.

// memoryWriteInterpreterName matches programs that run code the guard cannot read.
var memoryWriteInterpreterName = regexp.MustCompile(`^(python[0-9.]*|pypy3?|node|nodejs|deno|bun|ruby|perl|php|osascript)$`)

// interpreterMemoryCode stands for the path when a command is blocked because
// it gives an interpreter a memory path.
const interpreterMemoryCode = "(interpreter code naming a memory path)"

// memoryParts match, in folded text, the parts of a .claude/projects/…/memory
// path. Code joins them in any order, so each is looked for on its own, but
// "projects" and "memory" only as a whole path part or quoted string, which
// leaves prose and names like memory-svc alone.
var memoryParts = []*regexp.Regexp{
	regexp.MustCompile(`(?m)(^|[^\w-])\.claude([^\w.-]|$)`),
	regexp.MustCompile("(?m)(^|[\"'`/])projects([\"'`/]|$)"),
	regexp.MustCompile("(?m)(^|[\"'`/])memory([\"'`/]|$)"),
}

// namesMemoryParts reports whether the folded text holds every part.
func namesMemoryParts(text string) bool {
	return !slices.ContainsFunc(memoryParts, func(part *regexp.Regexp) bool { return !part.MatchString(text) })
}

// interpreterWrite blocks an interpreter that is given a memory path, since
// whether its code writes there cannot be determined. The path may be in the
// directory, the words, the code on standard input or a variable. Where what it
// is given is known only at run time, the command is left unclear.
func (s *shellScope) interpreterWrite(words []string, stdin *string, piped bool) (string, bool) {
	// Relative paths start in the directory, which counts from .claude down.
	var under string
	if i := claudeDir.FindStringIndex(s.cwd); i != nil {
		under = s.cwd[i[0]:]
	}
	given := append([]string{under}, words...)
	if stdin != nil {
		given = append(given, *stdin)
	}
	runtime := slices.ContainsFunc(given[1:], func(w string) bool {
		return strings.Contains(homeAsTilde(s.expand(w)), "$")
	})
	for _, v := range s.vars {
		given = append(given, v)
	}
	if namesMemoryParts(cases.Fold().String(s.expand(strings.Join(given, "\n")))) {
		return interpreterMemoryCode, true
	}
	// An unknown directory, or paths and code arriving on a pipe or through
	// xargs.
	_, fromXargs := xargsInput(words)
	if runtime || piped || fromXargs || s.cwd == "" || strings.HasPrefix(homeAsTilde(s.cwd), "$") {
		s.scan.unclear = true
	}
	for _, w := range words {
		if s.scan.written[s.resolve(w)] {
			s.scan.unclear = true
		}
	}
	return "", false
}

// homeAsTilde writes a leading $HOME as ~, which is as well known.
func homeAsTilde(p string) string {
	for _, home := range []string{"$HOME", "${HOME}"} {
		if rest, ok := strings.CutPrefix(p, home); ok && (rest == "" || rest[0] == '/') {
			return "~" + rest
		}
	}
	return p
}

var (
	// homeOrAbove matches a folded path to a home directory or above one.
	homeOrAbove = regexp.MustCompile(`^(/|~[^/]*|/root|/var/root|/users(/[^/]+)?|/home(/[^/]+)?)$`)
	// claudeDir matches a .claude directory in a path.
	claudeDir = regexp.MustCompile(`(^|/)\.claude(/|$)`)
)

// segmentMatches reports whether the path segment seg names name, literally or
// as a glob. As in the shell, a glob matches a leading dot only if it has one.
func segmentMatches(seg, name string) bool {
	if seg == name {
		return true
	}
	if !strings.ContainsAny(seg, "*?[") || strings.HasPrefix(name, ".") && !strings.HasPrefix(seg, ".") {
		return false
	}
	ok, _ := path.Match(strings.ReplaceAll(seg, "[!", "[^"), name)
	return ok
}

// holdsMemory reports whether p, which may hold globs, is or can expand to a
// directory above a memory directory, so that removing or moving it removes
// memory. A glob that can expand to a memory directory counts too.
func holdsMemory(p string) bool {
	p = cases.Fold().String(homeAsTilde(p))
	segs := strings.Split(p, "/")
	if len(segs) > 1 && segs[0] == "" { // a glob for the directory of homes
		for _, homes := range []string{"users", "home"} {
			if segmentMatches(segs[1], homes) {
				segs[1] = homes
				p = strings.Join(segs, "/")
				break
			}
		}
	}
	if homeOrAbove.MatchString(p) {
		return true
	}
	for i, seg := range segs {
		if !segmentMatches(seg, ".claude") {
			continue
		}
		home := homeOrAbove.MatchString(strings.Join(segs[:i], "/"))
		switch rest := segs[i+1:]; {
		case len(rest) == 0:
			if home {
				return true
			}
		// A glob under a repository's .claude is not Claude's projects.
		case !segmentMatches(rest[0], "projects") || rest[0] != "projects" && !home:
		case len(rest) <= 2: // the projects directory, or one project
			return true
		case segmentMatches(rest[2], "memory"):
			// A memory path spelled out is judged by the memory-path rules,
			// which let a directory be renamed to a sibling.
			if !isMemoryTarget(p) {
				return true
			}
		}
	}
	return false
}

// noteTarget leaves the command unclear when where p points is not known until
// it runs and could be memory, so it is blocked if it also names a memory path.
// A run-time part under a directory such as /tmp cannot reach one.
func (s shellScope) noteTarget(p string) {
	p = cases.Fold().String(homeAsTilde(p))
	i := strings.IndexByte(p, '$')
	if i < 0 {
		return
	}
	known := p[:strings.LastIndexByte(p[:i], '/')+1]
	if known == "" || homeOrAbove.MatchString(path.Clean(known)) || claudeDir.MatchString(known) {
		s.scan.unclear = true
	}
}

// moveSource reports whether moving the sources in args removes memory.
func (s shellScope) moveSource(args []string) (string, bool) {
	dest, sources, intoDir := targetDirectory(args)
	if !intoDir {
		if sources = operands(args); len(sources) > 1 {
			dest, sources = sources[len(sources)-1], sources[:len(sources)-1]
		}
	}
	for _, src := range sources {
		p := s.resolve(src)
		s.noteTarget(p)
		// Renaming a memory directory to a sibling keeps what it holds.
		renamed := !intoDir && len(sources) == 1 && dest != "" && !strings.HasSuffix(dest, "/") &&
			path.Dir(s.resolve(dest)) == path.Dir(p)
		if isClaudeCodeMemoryPath(p) || holdsMemory(p) || isMemoryTarget(p) && !renamed {
			return p, true
		}
	}
	return "", false
}

// targetDirectory returns the directory -t or --target-directory names in args
// and the operands that go into it.
func targetDirectory(args []string) (dir string, sources []string, ok bool) {
	for i, a := range args {
		if a == "--" { // what follows are operands, whatever they look like
			break
		}
		if d, ok := strings.CutPrefix(a, "--target-directory="); ok {
			return d, operands(args), true
		}
		short := len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.HasSuffix(a, "t")
		if (short || a == "--target-directory") && i+1 < len(args) {
			return args[i+1], operands(append(slices.Clone(args[:i]), args[i+2:]...)), true
		}
	}
	return "", nil, false
}

// xargsInput reports whether words run a command through xargs, and the
// placeholder xargs replaces with its input, if it has one.
func xargsInput(words []string) (placeholder string, ok bool) {
	i := slices.IndexFunc(words, func(w string) bool { return path.Base(w) == "xargs" })
	if i < 0 {
		return "", false
	}
	for i++; i < len(words) && strings.HasPrefix(words[i], "-"); i++ {
		switch f := words[i]; {
		case (f == "-I" || f == "-J") && i+1 < len(words):
			i++
			placeholder = words[i]
		case strings.HasPrefix(f, "-I") || strings.HasPrefix(f, "-J"):
			placeholder = f[2:]
		case f == "-i" || f == "--replace":
			placeholder = "{}"
		case strings.HasPrefix(f, "--replace="):
			placeholder = strings.TrimPrefix(f, "--replace=")
		case wrapperValueFlags["xargs"][f]:
			i++
		}
	}
	return placeholder, true
}

// takesTargetsFromXargs reports whether words run, through xargs, a command
// whose targets include what xargs gives it.
func takesTargetsFromXargs(words []string, name string, args []string) bool {
	placeholder, ok := xargsInput(words)
	if !ok {
		return false
	}
	switch name {
	case "cp", "ln", "install", "rsync":
		// Appended input becomes the destination unless one is fixed.
		if dir, _, ok := targetDirectory(args); ok && name != "rsync" {
			return placeholder != "" && strings.Contains(dir, placeholder)
		}
		ops := operands(args)
		return placeholder == "" || len(ops) < 2 || strings.Contains(ops[len(ops)-1], placeholder)
	}
	probe := append(slices.Clone(args), "appended")
	return len(writtenFiles(name, probe, func(string) bool { return false })) > 0
}
