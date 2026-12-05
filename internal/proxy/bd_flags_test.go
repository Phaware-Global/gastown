package proxy

import (
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckBDArgvRefusesHostAccess(t *testing.T) {
	for _, argv := range [][]string{
		// Writes a host file.
		{"export", "-o", "/tmp/x"},
		{"export", "-o/tmp/x"},
		{"export", "-o=/tmp/x"},
		{"export", "-qo", "/tmp/x"},
		{"export", "--output", "/tmp/x"},
		{"export", "--output=/tmp/x"},
		{"export", "--all", "-o", "/tmp/x"},
		{"doctor", "-o", "/tmp/x"},
		{"doctor", "--perf"},
		{"--profile", "list"},
		{"list", "--profile"},
		{"create", "--repo", "/tmp/other", "--title", "x"},
		{"create", "--repo=../other", "--title", "x"},
		// Changes the host checkout, or names another one.
		{"doctor", "--fix"},
		{"doctor", "--clean", "--check=pollution"},
		{"doctor", "/tmp/other"},
		{"doctor", "--", "/tmp/other"},
		// Reads a host file into a bead the caller can read back.
		{"create", "--body-file", "/etc/hosts"},
		{"create", "--body-file=/etc/hosts"},
		{"create", "--description-file", "/etc/hosts"},
		{"create", "--design-file", "/etc/hosts"},
		{"create", "-f", "/tmp/issues.md"},
		{"create", "-f/tmp/issues.md"},
		{"create", "--file", "/tmp/issues.md"},
		{"create", "--graph", "/tmp/plan.json"},
		{"create", "--metadata", "@/etc/hosts"},
		{"update", "gt-1", "--metadata=@/etc/hosts"},
		{"update", "gt-1", "--body-file", "/etc/hosts"},
		{"close", "gt-1", "--reason-file", "/etc/hosts"},
		{"dep", "add", "--file", "/etc/hosts"},
		// Unknown flags, and a flag where a value is expected.
		{"export", "--no-such-flag"},
		{"list", "-Z"},
		{"list", "--title", "-o"},
		{"history", "gt-1"},
	} {
		full := append([]string{"bd"}, argv...)
		_, err := checkBDArgv(full)
		assert.Error(t, err, "%q", full)
	}
}

func TestCheckBDArgvAllowsOrdinaryUse(t *testing.T) {
	for _, argv := range [][]string{
		{"export"},
		{"export", "--all", "--scrub"},
		{"--allow-stale", "show", "gt-1", "--json"},
		{"create", "--title", "x", "-t", "bug", "-p1", "-l", "a,b", "-d", "- one\n- two"},
		{"create", "--title=-o is accepted", "--silent", "--ephemeral"},
		{"create", "x", "--body-file", "-"},
		{"create", "x", "--stdin", "--metadata", `{"k":"v"}`},
		{"create", "--", "-o", "/tmp/x"},
		{"update", "gt-1", "--status=in_progress", "--notes", "see -o above", "--add-label", "a"},
		{"close", "gt-1", "gt-2", "-r", "done", "--force"},
		{"close", "gt-1", "-m", "done"},
		{"list", "--status", "open", "-n", "0", "--flat", "--json"},
		{"ready", "--mol", "gt-1", "--limit=5"},
		{"dep", "add", "gt-1", "gt-2", "--type", "blocks"},
		{"dep", "gt-1", "--blocks", "gt-2"},
		{"dep", "tree", "gt-1", "-d", "3"},
		{"dep", "add", "--file", "-"},
		{"prime", "--hook-json"},
		{"stats", "--no-activity"},
		{"blocked", "--parent", "gt-1"},
		{"doctor", "--check", "pollution", "-v"},
		{"export", "--help"},
	} {
		full := append([]string{"bd"}, argv...)
		_, err := checkBDArgv(full)
		assert.NoError(t, err, "%q", full)
	}
}

func TestCheckBDArgvReportsStdinReads(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		want bool
	}{
		{[]string{"update", "gt-1", "--design-file", "-"}, true},
		{[]string{"update", "gt-1", "--body-file=-"}, true},
		{[]string{"close", "gt-1", "--reason-file", "-"}, true},
		{[]string{"dep", "add", "--file", "-"}, true},
		{[]string{"create", "x", "--stdin"}, true},
		{[]string{"create", "x", "--stdin=true"}, true},
		{[]string{"update", "gt-1", "-d", "-"}, true},
		{[]string{"update", "gt-1", "-d-"}, true},
		{[]string{"create", "x", "--message=-"}, true},
		{[]string{"update", "gt-1", "--body", "-"}, true},
		{[]string{"create", "x", "--stdin=false"}, false},
		{[]string{"update", "gt-1", "--design", "-"}, false},
		{[]string{"update", "gt-1", "--notes", "-"}, false},
		{[]string{"close", "gt-1", "-m", "-"}, false},
		{[]string{"show", "gt-1"}, false},
	} {
		full := append([]string{"bd"}, tc.argv...)
		got, err := checkBDArgv(full)
		require.NoError(t, err, "%q", full)
		assert.Equal(t, tc.want, got, "%q", full)
	}
}

// A flag listed as taking a value when bd treats it as a switch would let the
// next argument through unchecked, so the table is compared with bd's own help.
func TestBDFlagTableMatchesHelp(t *testing.T) {
	bd, err := exec.LookPath("bd")
	if err != nil {
		t.Skip("bd not on PATH")
	}
	line := regexp.MustCompile(`^\s+(?:-(\w), )?\s*--([\w-]+)(?: (string|strings|stringArray|int))?(?:\s{2,}|$)`)
	for sub, flags := range bdAllowedFlags {
		helps := [][]string{{sub, "--help"}}
		if sub == "dep" {
			for _, s := range []string{"add", "list", "remove", "tree", "cycles", "relate", "unrelate"} {
				helps = append(helps, []string{"dep", s, "--help"})
			}
		}
		for _, args := range helps {
			out, err := exec.Command(bd, args...).Output()
			require.NoError(t, err, "bd %s", strings.Join(args, " "))
			for _, l := range strings.Split(string(out), "\n") {
				m := line.FindStringSubmatch(l)
				if m == nil {
					continue
				}
				short, long, takesValue := m[1], m[2], m[3] != ""
				for _, name := range []string{"--" + long, "-" + short} {
					if name == "-" {
						continue
					}
					kind, ok := flags[name]
					if !ok {
						kind, ok = bdGlobalFlags[name]
					}
					if ok {
						assert.Equal(t, takesValue, kind != bdSwitch, "bd %s %s", sub, name)
					}
				}
			}
		}
	}
}
