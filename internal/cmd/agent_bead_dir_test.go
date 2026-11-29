package cmd

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const splitAgentBead = "gt-demo-refinery"

// installSplitBD builds a town whose town and rig databases are separate, with
// a fake bd that answers from the labels file of the BEADS_DIR it is given, and
// leaves the working directory in the rig. A database has the agent bead when
// its labels file exists.
func installSplitBD(t *testing.T) (townBeads, rigBeads string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake bd is a shell script")
	}
	town, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	townBeads = filepath.Join(town, ".beads")
	rig := filepath.Join(town, "demo")
	rigBeads = filepath.Join(rig, ".beads")
	for _, dir := range []string{filepath.Join(town, "mayor"), townBeads, rigBeads} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(town, "mayor", "town.json"), []byte(`{"name":"test"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	bin := t.TempDir()
	script := `#!/bin/sh
store="$BEADS_DIR/labels"
if [ -f "$BEADS_DIR/broken" ]; then echo "connection refused" >&2; exit 1; fi
if [ ! -f "$store" ]; then
  echo "Error fetching $2: no issue found matching \"$2\"" >&2
  echo '{"error":"no issues found matching the provided IDs"}'
  exit 1
fi
case "$1" in
show) printf '[{"labels":['; sed 's/.*/"&"/' "$store" | paste -sd, -; printf ']}]' ;;
update)
  shift 2
  for arg in "$@"; do
    value=${arg#*=}
    case "$arg" in
    --add-label=*) echo "$value" >> "$store" ;;
    --remove-label=*) grep -vxF -- "$value" "$store" > "$store.tmp"; mv "$store.tmp" "$store" ;;
    esac
  done ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "bd"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BEADS_DIR", "")
	t.Chdir(rig)
	return townBeads, rigBeads
}

func putAgentBead(t *testing.T, beadsDir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(beadsDir, "labels"), []byte("gt:agent\nidle:2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// idleLabel returns the idle label a database holds, or "" without the bead.
func idleLabel(t *testing.T, beadsDir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(beadsDir, "labels"))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	labels := strings.Fields(string(data))
	i := slices.IndexFunc(labels, func(l string) bool { return strings.HasPrefix(l, "idle:") })
	if i < 0 {
		return ""
	}
	return labels[i]
}

func TestAgentBeadCommandsUseTheDatabaseHoldingTheBead(t *testing.T) {
	commands := []struct {
		name string
		// run performs one idle increment on splitAgentBead.
		run func(t *testing.T) error
	}{
		{"agents state", func(t *testing.T) error {
			agentStateIncr = "idle"
			t.Cleanup(func() { agentStateIncr = "" })
			return runAgentState(agentStateCmd, []string{splitAgentBead})
		}},
		{"await-event", func(t *testing.T) error {
			oldChannel, oldTimeout, oldBead, oldQuiet := awaitEventChannel, awaitEventTimeout, awaitEventAgentBead, awaitEventQuiet
			t.Cleanup(func() {
				awaitEventChannel, awaitEventTimeout, awaitEventAgentBead, awaitEventQuiet = oldChannel, oldTimeout, oldBead, oldQuiet
			})
			awaitEventChannel, awaitEventTimeout, awaitEventAgentBead, awaitEventQuiet = "demo-channel", "10ms", splitAgentBead, true
			return runMoleculeAwaitEvent(moleculeAwaitEventCmd, nil)
		}},
		{"await-signal", func(t *testing.T) error {
			oldTimeout, oldBead, oldQuiet := awaitSignalTimeout, awaitSignalAgentBead, awaitSignalQuiet
			t.Cleanup(func() {
				awaitSignalTimeout, awaitSignalAgentBead, awaitSignalQuiet = oldTimeout, oldBead, oldQuiet
			})
			awaitSignalTimeout, awaitSignalAgentBead, awaitSignalQuiet = "10ms", splitAgentBead, true
			return runMoleculeAwaitSignal(moleculeAwaitSignalCmd, nil)
		}},
	}
	databases := []struct {
		name              string
		inTown, inRig     bool
		wantTown, wantRig string
	}{
		{name: "town only", inTown: true, wantTown: "idle:3"},
		{name: "rig only", inRig: true, wantRig: "idle:3"},
		{name: "both", inTown: true, inRig: true, wantTown: "idle:3", wantRig: "idle:2"},
	}

	for _, command := range commands {
		for _, db := range databases {
			t.Run(command.name+"/"+db.name, func(t *testing.T) {
				townBeads, rigBeads := installSplitBD(t)
				if db.inTown {
					putAgentBead(t, townBeads)
				}
				if db.inRig {
					putAgentBead(t, rigBeads)
				}
				if err := command.run(t); err != nil {
					t.Fatal(err)
				}
				if got := idleLabel(t, townBeads); got != db.wantTown {
					t.Errorf("town idle label = %q, want %q", got, db.wantTown)
				}
				if got := idleLabel(t, rigBeads); got != db.wantRig {
					t.Errorf("rig idle label = %q, want %q", got, db.wantRig)
				}
			})
		}
	}
}

// A town database that cannot be read is not proof the bead is absent from it,
// so a rig copy must not be written in its place.
func TestAgentStateLeavesRigAloneWhenTownIsUnreadable(t *testing.T) {
	townBeads, rigBeads := installSplitBD(t)
	putAgentBead(t, rigBeads)
	if err := os.WriteFile(filepath.Join(townBeads, "broken"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	agentStateIncr = "idle"
	t.Cleanup(func() { agentStateIncr = "" })

	err := runAgentState(agentStateCmd, []string{splitAgentBead})
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("error = %v, want the town read failure", err)
	}
	if got := idleLabel(t, rigBeads); got != "idle:2" {
		t.Errorf("rig idle label = %q, want it untouched", got)
	}
}
