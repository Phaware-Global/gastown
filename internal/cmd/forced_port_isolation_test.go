//go:build !windows

package cmd

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/doltport"
)

// townDoltEnv sets what a process that can find a remote-host town inherits.
func townDoltEnv(t *testing.T) {
	t.Helper()
	for key, value := range map[string]string{
		"GT_DOLT_PORT": "3307", "BEADS_DOLT_PORT": "3307", "BEADS_DOLT_SERVER_PORT": "3307",
		"GT_DOLT_HOST": "192.0.2.1", "BEADS_DOLT_SERVER_HOST": "192.0.2.1",
		"BEADS_DOLT_SERVER_SOCKET": "", "BEADS_DOLT_AUTO_START": "",
	} {
		t.Setenv(key, value)
	}
}

// A store opened inside gt goes to the forced port on loopback.
func TestForcedDoltPortReachesInProcessStores(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	dialed := make(chan struct{}, 16)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
			dialed <- struct{}{}
		}
	}()

	beadsDir := filepath.Join(t.TempDir(), ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	metadata := `{"backend":"dolt","dolt_mode":"server","dolt_database":"hq","dolt_server_host":"192.0.2.1","dolt_server_port":3307}`
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(metadata), 0o600); err != nil {
		t.Fatal(err)
	}
	townDoltEnv(t)
	forcePort(t, strconv.Itoa(listener.Addr().(*net.TCPAddr).Port))

	if err := checkForcedDoltPort(statusCmd); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, cleanup, err := beads.NewWithBeadsDir(filepath.Dir(beadsDir), beadsDir).OpenStore(ctx); err == nil {
		cleanup()
	}
	select {
	case <-dialed:
	case <-time.After(time.Second):
		t.Error("the store never dialed the forced port")
	}
}

func TestForcedDoltPortRefusesTownCommands(t *testing.T) {
	forcePort(t, "1")
	townDoltEnv(t)
	oldFix, oldDryRun := doctorFix, upgradeDryRun
	t.Cleanup(func() { doctorFix, upgradeDryRun = oldFix, oldDryRun })

	for _, tc := range []struct {
		command *cobra.Command
		fix     bool
		dryRun  bool
		refused bool
	}{
		{command: downCmd, refused: true},
		{command: shutdownCmd, refused: true},
		{command: daemonStopCmd, refused: true},
		{command: daemonStartCmd, refused: true},
		{command: daemonRunCmd, refused: true},
		{command: daemonEnableSupervisorCmd, refused: true},
		{command: maintainCmd, refused: true},
		{command: rigAddCmd, refused: true},
		{command: rigRemoveCmd, refused: true},
		{command: installCmd, refused: true},
		{command: repairCmd, refused: true},
		{command: upgradeCmd, refused: true},
		{command: upgradeCmd, dryRun: true},
		{command: doctorCmd, fix: true, refused: true},
		{command: doctorCmd},
		{command: statusCmd},
		{command: daemonStatusCmd},
	} {
		doctorFix, upgradeDryRun = tc.fix, tc.dryRun
		err := checkForcedDoltPort(tc.command)
		if (err != nil) != tc.refused {
			t.Errorf("%s (fix=%v dry-run=%v): %v, want refused: %v",
				tc.command.CommandPath(), tc.fix, tc.dryRun, err, tc.refused)
		}
	}
}

// gt reaper takes --host and --port, which agent templates pass explicitly.
func TestForcedDoltPortOutranksReaperFlags(t *testing.T) {
	townDoltEnv(t)
	forcePort(t, "4001")
	reaperHost, reaperPort = "192.0.2.1", 3307

	if err := checkForcedDoltPort(reaperScanCmd); err != nil {
		t.Fatal(err)
	}
	if reaperHost != "127.0.0.1" || reaperPort != 4001 {
		t.Errorf("reaper target = %s:%d, want 127.0.0.1:4001", reaperHost, reaperPort)
	}
}

func TestForcedDoltPortInDashboardAndDSN(t *testing.T) {
	townDoltEnv(t)
	forcePort(t, "4001")
	town := t.TempDir()
	if err := os.MkdirAll(filepath.Join(town, "daemon"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(town, "daemon", "dolt-state.json"), []byte(`{"running":true,"port":3307}`), 0o600); err != nil {
		t.Fatal(err)
	}

	ensureDoltPortEnv(town)
	for key, want := range doltport.Env() {
		if got := os.Getenv(key); got != want {
			t.Errorf("dashboard %s = %q, want %q", key, got, want)
		}
	}
	// The default socket belongs to whichever server made it.
	if sock := localDoltSocketPath(3306); sock != "" {
		t.Errorf("localDoltSocketPath = %q under a forced port", sock)
	}
}
