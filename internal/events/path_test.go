package events

import (
	"os"
	"path/filepath"
	"testing"
)

// newTown returns a temporary town root.
func newTown(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "mayor"), 0o755); err != nil {
		t.Fatalf("creating town marker: %v", err)
	}
	return root
}

// A test run from a checkout inside a town starts with that town around its
// working directory, and must not resolve an events file there.
func TestPathNeverResolvesToLiveTown(t *testing.T) {
	if got := eventsPath(); got != "" {
		t.Fatalf("eventsPath() = %q from the package directory, want none", got)
	}

	town := newTown(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(town, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	saved := liveTowns
	t.Cleanup(func() { liveTowns = saved })
	liveTowns = []string{link}

	nested := filepath.Join(town, "rig", "polecats")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(nested)

	if err := LogFeed(TypeSessionDeath, "myr/mycat", nil); err != nil {
		t.Fatalf("LogFeed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(town, EventsFile)); !os.IsNotExist(err) {
		t.Fatalf("event written into a live town (stat err = %v)", err)
	}
}

func TestLogWritesToTemporaryTown(t *testing.T) {
	town := newTown(t)
	t.Chdir(town)

	if err := LogFeed(TypeSessionDeath, "myr/mycat", nil); err != nil {
		t.Fatalf("LogFeed: %v", err)
	}
	info, err := os.Stat(filepath.Join(town, EventsFile))
	if err != nil || info.Size() == 0 {
		t.Fatalf("event not written to the temporary town: %v", err)
	}
}
