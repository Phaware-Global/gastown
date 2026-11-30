package cmd

import "testing"

const (
	runtimeProjects = "/home/u/.claude/projects"
	runtimeProject  = runtimeProjects + "/-work-rig"
	runtimeDir      = runtimeProject + "/memory"
	runtimeFile     = runtimeDir + "/MEMORY.md"
)

// Writes and removals whose path the shell words do not spell out, and
// removals of a directory that holds memory.
func TestMemoryWriteGuardBlocksRuntimeAndAncestorShapes(t *testing.T) {
	for _, c := range []struct{ name, command, cwd string }{
		{name: "interpreter argument from a substitution", command: `python3 -c 'import sys;open(sys.argv[1],"a")' "$(ls ` + runtimeFile + `)"`},
		{name: "interpreter argument from a loop variable", command: "for f in " + runtimeDir + `/*.md; do python3 fix.py "$f"; done`},
		{name: "interpreter after an unknown cd", command: `cd "$(dirname ` + runtimeFile + `)" && python3 -c 'open("MEMORY.md","a")'`},
		{name: "interpreter after cd -", command: "cd " + runtimeDir + ` && cd /tmp && cd - && python3 -c 'open("MEMORY.md","a")'`},

		{name: "paths piped to an interpreter", command: "ls " + runtimeDir + `/*.md | python3 -c 'import sys;[open(l.strip(),"a") for l in sys.stdin]'`},
		{name: "paths xargs-fed to an interpreter", command: "ls " + runtimeDir + "/*.md | xargs python3 fix.py"},
		{name: "xargs reading a list for an interpreter", command: "ls " + runtimeDir + " > /tmp/l; xargs -a /tmp/l node fix.js"},

		{name: "mv the memory directory away", command: "mv " + runtimeDir + " /tmp/gone"},
		{name: "mv a loop variable out", command: "for f in " + runtimeDir + `/*.md; do mv "$f" /tmp/; done`},
		{name: "mv -t with a run-time source", command: `mv -t /tmp "$(ls ` + runtimeFile + `)"`},

		{name: "substitution after $HOME/", command: `echo x >> "$HOME/$(printf .claude/projects/-work-rig/memory)/MEMORY.md"`},
		{name: "substitution after ${HOME}/", command: `echo x >> "${HOME}/$(printf .claude/projects/-work-rig/memory)/MEMORY.md"`},
		{name: "substitution after ~/", command: `echo x >> ~/"$(printf .claude/projects/-work-rig/memory)/MEMORY.md"`},
		{name: "variable after /", command: "d=$(ls -d " + runtimeProjects + `/*/memory); echo x >> "/$d/M.md"`},
		{name: "sed on a variable after .claude", command: `n=$(ls ` + runtimeDir + `); sed -i 1d ~/.claude/"$n"`},
		{name: "rm of a variable under the home directory", command: "d=$(ls " + runtimeDir + `); rm "/home/u/$d"`},

		{name: "xargs cp onto the appended path", command: "echo " + runtimeFile + " | xargs cp /tmp/note.md"},
		{name: "xargs ln onto the appended path", command: "echo " + runtimeFile + " | xargs ln -sf /tmp/evil"},
		{name: "xargs -I placeholder as destination", command: "echo " + runtimeFile + " | xargs -I{} cp /tmp/n.md {}"},
		{name: "xargs -I placeholder inside the destination", command: "ls " + runtimeDir + " | xargs -I{} cp /tmp/n.md /tmp/{}"},
		{name: "xargs -J placeholder as destination", command: "echo " + runtimeFile + " | xargs -J % cp /tmp/n.md %"},

		{name: "rm the projects directory", command: "rm -rf ~/.claude/projects/"},
		{name: "rm one project", command: "rm -rf " + runtimeProject},
		{name: "rm every project", command: "rm -rf " + runtimeProjects + "/*"},
		{name: "rm the .claude directory", command: `rm -rf "$HOME/.claude"`},
		{name: "rm everything in .claude", command: "rm -rf ~/.claude/*"},
		{name: "rm the home directory", command: "rm -rf /home/u"},
		{name: "rm .claude after cd home", command: "cd ~ && rm -rf .claude"},
		{name: "rm a project after cd", command: "cd " + runtimeProjects + " && rm -rf -- -work-rig"},
		{name: "mv one project", command: "mv " + runtimeProject + " /tmp/old"},
		{name: "mv the projects directory", command: "mv ~/.claude/projects ~/.claude/projects.bak"},
		{name: "mv -t of a project", command: "mv -t /tmp " + runtimeProject},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, ok := bashMemoryWrite(c.command, memoryCommand{cwd: c.cwd}.dir()); !ok {
				t.Errorf("command %q was allowed", c.command)
			}
		})
	}
}

// The same shapes without a memory path, and ordinary work near one, stay
// allowed.
func TestMemoryWriteGuardAllowsUnrelatedRuntimeShapes(t *testing.T) {
	const unrelated = "/Users/x/projects/memory-svc"
	for _, c := range []struct{ name, command, cwd string }{
		// A directory whose name holds both words is not a memory directory.
		{name: "settings read in a projects/memory checkout", command: `python3 -c "print(open('.claude/settings.json').read())"`, cwd: unrelated},
		{name: "path argument naming both words", command: "python3 gen.py .claude/settings.json " + unrelated + "/out", cwd: unrelated},
		{name: "heredoc naming the words apart", command: "python3 <<'EOF'\n# .claude config for the projects index, kept in memory\nprint(1)\nEOF"},

		{name: "interpreter with a substitution", command: `python3 gen.py "$(date)"`},
		{name: "interpreter over a loop", command: `for f in *.json; do python3 fix.py "$f"; done`},
		{name: "interpreter after an unknown cd", command: `cd "$(git rev-parse --show-toplevel)" && python3 x.py`},
		{name: "pipe into an interpreter", command: `git log | python3 -c 'import sys'`},
		{name: "xargs into an interpreter", command: "ls *.py | xargs python3 -m py_compile"},
		{name: "mv a loop variable", command: `for f in *.log; do mv "$f" /tmp/; done`},
		{name: "write under $HOME with a substitution", command: `echo x >> "$HOME/log-$(date +%F)"`},
		{name: "temp file beside a memory read", command: "cat " + runtimeFile + ` > "/tmp/m-$(date +%s)"`},
		{name: "file in a repo dir beside a memory read", command: "cat " + runtimeFile + ` > "out/m-$(date +%s)"`},
		{name: "xargs cp with -t", command: "ls /tmp/n | xargs cp -t /tmp/backup"},
		{name: "xargs copying memory out with -I", command: "ls " + runtimeDir + "/*.md | xargs -I{} cp {} /tmp/backup/"},
		{name: "xargs cp without a memory path", command: "echo b | xargs cp a"},

		{name: "rm a repo .claude directory", command: "rm -rf /work/repo/.claude"},
		{name: "rm a transcript", command: "rm " + runtimeProject + "/session.jsonl"},
		{name: "rm claude settings", command: "rm ~/.claude/settings.local.json"},
		{name: "rm under the home directory", command: "rm -rf ~/scratch"},
		{name: "mv into the home directory", command: "mv /tmp/a ~/"},
		{name: "list the projects directory", command: "ls " + runtimeProjects},
		{name: "copy a project out", command: "cp -r " + runtimeProject + " /tmp/backup"},
		{name: "rename memory to a sibling", command: "mv " + runtimeDir + " " + runtimeDir + ".bak"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if p, ok := bashMemoryWrite(c.command, memoryCommand{cwd: c.cwd}.dir()); ok {
				t.Errorf("command %q was blocked for %q", c.command, p)
			}
		})
	}
}
