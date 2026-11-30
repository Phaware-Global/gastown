package cmd

import "testing"

// A glob at or above a memory directory covers it, and an interpreter's
// directory counts toward the memory path its code names.
func TestMemoryWriteGuardGlobsAndRelativeInterpreterPaths(t *testing.T) {
	const (
		claude  = "/home/u/.claude"
		project = claude + "/projects/-work-rig"
		fp      = "/Users/x/projects/memory-svc"
	)
	for _, c := range []struct {
		name, command, cwd string
		allow              bool
	}{
		{name: "rm a project's contents", command: "rm -rf " + project + "/*"},
		{name: "rm everything after cd into a project", command: "cd " + project + " && rm -rf *"},
		{name: "rm a glob of .claude", command: "rm -rf ~/.claude*"},
		{name: "mv a project's contents", command: "mv " + project + "/* /tmp"},
		{name: "rm a glob naming memory", command: "rm -rf " + project + "/mem*"},
		{name: "rm inside a glob naming memory", command: "rm " + project + "/mem?ry/MEMORY.md"},
		{name: "rm through a glob of projects", command: "rm -rf ~/.claude/proj*/-work-rig/memory"},
		{name: "rm through a character class", command: "rm -rf ~/.[c]laude/projects"},
		{name: "rm hidden entries of the home directory", command: "rm -rf ~/.*"},
		{name: "rm everything in .claude after cd", command: "cd ~/.claude && rm -rf *"},
		{name: "rm everything at the root", command: "rm -rf /*"},

		{name: "rm a scratch directory in a project", command: "rm -rf " + project + "/scratch/*", allow: true},
		{name: "rm transcripts by suffix", command: "rm " + project + "/*.jsonl", allow: true},
		{name: "rm everything in the home directory but hidden", command: "rm -rf ~/*", allow: true},
		{name: "rm a repo's .claude contents", command: "rm -rf /work/repo/.claude/*", allow: true},
		{name: "rm a temp glob", command: "rm -rf /tmp/*", allow: true},

		{name: "relative path from .claude", command: `cd ~/.claude && python3 -c 'open("projects/-w/memory/MEMORY.md","a")'`},
		{name: "parts joined after a call", command: `python3 -c 'from pathlib import Path;(Path("~/.claude").expanduser()/"projects"/"-w"/"memory"/"MEMORY.md").open("a")'`},
		{name: "relative path from projects", command: `python3 -c 'open("-w/memory/MEMORY.md","a")'`, cwd: claude + "/projects"},
		{name: "relative path from a project", command: `node -e 'fs.writeFileSync("memory/MEMORY.md","")'`, cwd: project},
		{name: "memory named before the path", command: `python3 -c 'd="memory"; import os; os.path.join(os.path.expanduser("~/.claude"),"projects","p",d)'`},

		{name: "settings read in a projects/memory checkout", command: `python3 -c "print(open('.claude/settings.json').read())"`, cwd: fp, allow: true},
		{name: "path argument naming both words", command: "python3 gen.py .claude/settings.json " + fp + "/out", cwd: fp, allow: true},
		{name: "prose naming the words apart", command: "python3 <<'EOF'\n# .claude config for the projects index, kept in memory\nprint(1)\nEOF", allow: true},
		{name: "unrelated file in a project", command: `python3 -c 'open("log.txt")'`, cwd: project, allow: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, blocked := bashMemoryWrite(c.command, memoryCommand{cwd: c.cwd}.dir())
			if blocked == c.allow {
				t.Errorf("command %q: blocked = %v (%q), want %v", c.command, blocked, p, !c.allow)
			}
		})
	}
}
