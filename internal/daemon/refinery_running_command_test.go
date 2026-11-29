//go:build !windows

package daemon

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/tmux"
)

// startPaneWithRunningCommand starts a process tree shaped like an agent running
// a shell command and returns the pid of its root, the pane process.
func startPaneWithRunningCommand(t *testing.T) int {
	t.Helper()
	pane := exec.Command("sh", "-c", `sh -c 'sleep 60; :' /home/u/.claude/shell-snapshots/snapshot-zsh-1.sh; :`)
	// Its own process group, so that reaping it cannot reach the test run.
	pane.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := pane.Start(); err != nil {
		t.Fatalf("start pane process: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-pane.Process.Pid, syscall.SIGKILL)
		_ = pane.Wait()
	})
	time.Sleep(300 * time.Millisecond) // let the children start
	return pane.Process.Pid
}

func writeRefineryCommandLimit(t *testing.T, townRoot, limit string) {
	t.Helper()
	dir := filepath.Join(townRoot, "settings")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create settings dir: %v", err)
	}
	settings := fmt.Sprintf(`{"type":"town-settings","version":1,"operational":{"daemon":{"refinery_command_hung_threshold":%q}}}`, limit)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(settings), 0o644); err != nil {
		t.Fatalf("write settings: %v", err)
	}
}

// A refinery waiting on a long command prints nothing, so a pending event must
// not get it reaped. The hold-off is bounded, in case the command hangs.
func TestEnsureRefineryRunning_RunningCommand(t *testing.T) {
	tests := []struct {
		name      string
		silentFor time.Duration
		limit     string // refinery_command_hung_threshold, empty for the default
		wantReap  bool
	}{
		{"still producing output", 0, "", false},
		{"silent past the hung threshold", 45 * time.Minute, "", false},
		{"silent past the command limit", 90 * time.Minute, "", true},
		{"silent past a configured limit", 45 * time.Minute, "40m", true},
		{"silent within a configured limit", 90 * time.Minute, "2h", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			townRoot := setupRefineryZombieTest(t) // leaves a pending event
			if tt.limit != "" {
				writeRefineryCommandLimit(t, townRoot, tt.limit)
			}
			fakeBinDir := t.TempDir()
			tmuxLog := filepath.Join(t.TempDir(), "tmux.log")
			writeFakeSilentRefineryTmux(t, fakeBinDir, tmuxLog, tt.silentFor)
			// Report a real process as the pane, ahead of the other answers.
			path := filepath.Join(fakeBinDir, "tmux")
			script, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read fake tmux: %v", err)
			}
			withPane := strings.Replace(string(script), `case "$*" in`,
				fmt.Sprintf("case \"$*\" in\n  *pane_pid*) echo %d; exit 0;;", startPaneWithRunningCommand(t)), 1)
			if err := os.WriteFile(path, []byte(withPane), 0o755); err != nil {
				t.Fatalf("write fake tmux: %v", err)
			}
			writeFakeQueuedMRBD(t, fakeBinDir)
			t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			var logBuf strings.Builder
			d := &Daemon{
				config: &Config{TownRoot: townRoot},
				logger: log.New(&logBuf, "", 0),
				tmux:   tmux.NewTmux(),
			}
			d.ensureRefineryRunning("testrig")

			calls, err := os.ReadFile(tmuxLog)
			if err != nil {
				t.Fatalf("read tmux log: %v", err)
			}
			if got := strings.Contains(string(calls), "kill-session"); got != tt.wantReap {
				t.Errorf("reaped = %v, want %v; daemon log: %s", got, tt.wantReap, logBuf.String())
			}
		})
	}
}
