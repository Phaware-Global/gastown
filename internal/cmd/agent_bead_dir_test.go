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
// its labels file exists; a "closed" file closes it and a "broken" file makes
// every read fail the way bd reports it, and "flaky" fails only the next one.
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
[ "$1" = --readonly ] && shift
store="$BEADS_DIR/labels"
generic='{"error":"no issues found matching the provided IDs"}'
if [ -f "$BEADS_DIR/broken" ] || rm "$BEADS_DIR/flaky" 2>/dev/null; then
  if [ "$1" = show ]; then
    echo "Error fetching $2: driver: bad connection" >&2
    echo "$generic"
  else
    echo "Error: driver: bad connection" >&2
  fi
  exit 1
fi
if [ "$1" = list ]; then
  if [ -f "$store" ] && [ ! -f "$BEADS_DIR/closed" ]; then echo '[{}]'; else echo '[]'; fi
  exit 0
fi
if [ ! -f "$store" ]; then
  echo "Error fetching $2: no issue found matching \"$2\"" >&2
  echo "$generic"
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

var idleIncrementCommands = []struct {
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

func TestAgentBeadCommandsUseTheDatabaseHoldingTheBead(t *testing.T) {
	databases := []struct {
		name              string
		inTown, inRig     bool
		townClosed        bool
		wantTown, wantRig string
	}{
		{name: "town only", inTown: true, wantTown: "idle:3"},
		{name: "rig only", inRig: true, wantRig: "idle:3"},
		{name: "both", inTown: true, inRig: true, wantTown: "idle:3", wantRig: "idle:2"},
		{name: "closed town copy", inTown: true, townClosed: true, inRig: true, wantTown: "idle:2", wantRig: "idle:3"},
	}

	for _, command := range idleIncrementCommands {
		for _, db := range databases {
			t.Run(command.name+"/"+db.name, func(t *testing.T) {
				townBeads, rigBeads := installSplitBD(t)
				if db.inTown {
					putAgentBead(t, townBeads)
				}
				if db.townClosed {
					markDatabase(t, townBeads, "closed")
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

// markDatabase sets a fake database's "closed", "broken" or "flaky" state.
func markDatabase(t *testing.T, beadsDir, state string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(beadsDir, state), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A town database that cannot be read is not proof the bead is absent from it,
// so a rig copy must not be written in its place.
func TestAgentBeadCommandsLeaveRigAloneWhenTownIsUnreadable(t *testing.T) {
	for _, command := range idleIncrementCommands {
		t.Run(command.name, func(t *testing.T) {
			townBeads, rigBeads := installSplitBD(t)
			putAgentBead(t, rigBeads)
			markDatabase(t, townBeads, "broken")

			err := command.run(t)
			// The await commands keep waiting without bead state; only
			// agents state has nothing else to do.
			if command.name == "agents state" {
				if err == nil || !strings.Contains(err.Error(), "bad connection") {
					t.Errorf("error = %v, want the town read failure", err)
				}
			} else if err != nil {
				t.Errorf("error = %v, want the wait to go on", err)
			}
			if got := idleLabel(t, rigBeads); got != "idle:2" {
				t.Errorf("rig idle label = %q, want it untouched", got)
			}
		})
	}
}

// A read failure that clears during the wait must not leave the agent looking
// dead. The idle count was never read, so it is not written.
func TestAwaitCommandsRecordHeartbeatAfterTransientTownFailure(t *testing.T) {
	for _, command := range idleIncrementCommands {
		if command.name == "agents state" {
			continue
		}
		t.Run(command.name, func(t *testing.T) {
			townBeads, _ := installSplitBD(t)
			putAgentBead(t, townBeads)
			markDatabase(t, townBeads, "flaky")

			if err := command.run(t); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(townBeads, "labels"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "heartbeat:") {
				t.Errorf("town labels = %q, want a heartbeat", data)
			}
			if got := idleLabel(t, townBeads); got != "idle:2" {
				t.Errorf("town idle label = %q, want it untouched", got)
			}
		})
	}
}
