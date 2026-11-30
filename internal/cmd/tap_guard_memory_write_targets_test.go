package cmd

import "testing"

// Writes the guard must block beyond plain redirects: interpreter code,
// removals, and targets that cannot be determined.
func TestMemoryWriteGuardBlocksInterpretersRemovalsAndUnknownTargets(t *testing.T) {
	const (
		dir  = "/home/u/.claude/projects/-work-rig/memory"
		file = dir + "/MEMORY.md"
	)
	for _, c := range []struct{ name, command, cwd string }{
		// The two commands that changed memory files.
		{name: "echo append", command: "echo '- a note' >> " + file},
		{name: "sed in place", command: "sed -i 's/old/new/' " + file},

		{name: "tee", command: "echo x | tee -a " + file},
		{name: "cp into the directory", command: "cp /tmp/n.md " + dir + "/"},
		{name: "mv into the directory", command: "mv /tmp/n.md " + dir},
		{name: "install into the directory", command: "install /tmp/n.md " + dir},
		{name: "redirect from any command", command: "gt prime > " + file},

		{name: "python heredoc", command: "python3 - <<'EOF'\np = '" + file + "'\nopen(p, 'w').write('x')\nEOF"},
		{name: "python -c", command: `python3 -c 'open("` + file + `", "w").write("x")'`},
		{name: "python path built from parts", command: "python3 <<'EOF'\nimport os\np = os.path.join(os.path.expanduser('~/.claude'), 'projects', 'p', 'memory', 'a.md')\nopen(p, 'a')\nEOF"},
		{name: "versioned python by path", command: `/opt/homebrew/bin/python3.12 -c 'open("` + file + `","a")'`},
		{name: "node -e", command: `node -e 'require("fs").appendFileSync("` + file + `", "x")'`},
		{name: "perl -e", command: `perl -e 'open(F, ">>", "` + file + `"); print F "x"'`},
		{name: "ruby heredoc", command: "ruby <<EOF\nFile.write('" + file + "', 'x')\nEOF"},
		{name: "here-string", command: `python3 <<< 'open("` + file + `","w")'`},
		{name: "piped code", command: "cat <<'EOF' | python3\nopen('" + file + "','w')\nEOF"},
		{name: "path as argument", command: "python3 -c 'import sys; open(sys.argv[1], \"w\")' " + file},
		{name: "path in the environment", command: "F=" + file + " python3 -c 'import os; open(os.environ[\"F\"], \"w\")'"},
		{name: "path exported earlier", command: "export F=" + file + "; python3 -c 'import os; open(os.environ[\"F\"], \"w\")'"},
		{name: "interpreter inside the directory", command: `python3 -c 'open("MEMORY.md","a")'`, cwd: dir},
		{name: "interpreter after cd", command: "cd " + dir + ` && node -e 'fs.writeFileSync("MEMORY.md","")'`},
		{name: "generated script", command: "cat > /tmp/s.py <<'EOF'\nopen('" + file + "','w')\nEOF\npython3 /tmp/s.py"},
		{name: "generated script on stdin", command: "cat > /tmp/s.py <<'EOF'\nopen('" + file + "','w')\nEOF\npython3 < /tmp/s.py"},
		{name: "interpreter under timeout", command: `timeout 5 python3 -c 'open("` + file + `","w")'`},

		{name: "rm", command: "rm " + file},
		{name: "rm the directory", command: "rm -rf " + dir},
		{name: "rm by glob", command: "rm -f " + dir + "/*.md"},
		{name: "unlink", command: "unlink " + file},
		{name: "shred", command: "shred -u " + file},
		{name: "mv a memory file away", command: "mv " + file + " /tmp/old.md"},

		{name: "redirect to a loop variable", command: "for f in " + dir + "/*.md; do echo x >> \"$f\"; done"},
		{name: "redirect to a substitution", command: `echo x >> "$(ls ` + file + `)"`},
		{name: "sed on an unknown file", command: "f=$(ls " + file + "); sed -i 's/a/b/' \"$f\""},
		{name: "cp to an unknown destination", command: "d=$(dirname " + file + "); cp /tmp/n.md \"$d\""},
		{name: "relative write after an unknown cd", command: `cd "$(dirname ` + file + `)" && echo x >> MEMORY.md`},
		{name: "targets from xargs", command: "ls " + dir + "/*.md | xargs rm"},
		{name: "in-place edit from xargs", command: "echo " + file + " | xargs sed -i 's/a/b/'"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, ok := bashMemoryWrite(c.command, memoryCommand{cwd: c.cwd}.dir()); !ok {
				t.Errorf("command %q was allowed", c.command)
			}
		})
	}
}

// Reads and unrelated work stay allowed.
func TestMemoryWriteGuardAllowsReadsAndUnrelatedWork(t *testing.T) {
	const file = "/home/u/.claude/projects/-work-rig/memory/MEMORY.md"
	for _, command := range []string{
		"cat " + file,
		"grep -c x " + file + " > /tmp/count",
		"grep x " + file + " > $HOME/out.txt",
		"echo x > /tmp/$(basename " + file + ")",
		`python3 -c 'print("hello")'`,
		"python3 - <<'EOF'\nopen('/tmp/memory.txt', 'w')\nEOF",
		"cat " + file + " && python3 scripts/gen.py --out /tmp/x",
		"rm /tmp/scratch",
		`rm "$tmp"`,
		`echo x > "$out"`,
		"ls /tmp | xargs rm",
		"cp " + file + " /tmp/backup.md",
	} {
		if p, ok := bashMemoryWrite(command, "/work/repo"); ok {
			t.Errorf("command %q was blocked for %q", command, p)
		}
	}
}
