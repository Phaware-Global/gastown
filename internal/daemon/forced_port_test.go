package daemon

import (
	"os"
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/doltport"
)

func TestForcedDoltPortRefusesDaemonDoltLifecycle(t *testing.T) {
	t.Setenv(doltport.ForceEnv, "4001")
	recorded := &DoltServerConfig{Enabled: true, Port: 3307, Host: "192.0.2.1"}
	m := NewDoltServerManager(t.TempDir(), recorded, func(string, ...interface{}) {})
	var calls []string
	m.startFn = func() error { calls = append(calls, "start"); return nil }
	m.stopFn = func() { calls = append(calls, "stop") }
	m.runningFn = func() (int, bool) { return 0, false }
	m.killImpostersFn = func() error { calls = append(calls, "kill"); return nil }
	m.healthCheckFn = func() error { return nil }
	m.writeProbeCheckFn = func() error { return nil }
	m.identityCheckFn = func() error { return nil }

	if m.config.Port != 4001 || m.config.Host != doltport.Host {
		t.Errorf("manager target = %s:%d, want %s:4001", m.config.Host, m.config.Port, doltport.Host)
	}
	if recorded.Port != 3307 {
		t.Error("the recorded config was rewritten")
	}
	for name, err := range map[string]error{
		"Start":      m.Start(),
		"Stop":       m.Stop(),
		"StopDaemon": StopDaemon(t.TempDir()),
	} {
		if err == nil || !strings.Contains(err.Error(), doltport.ForceEnv) {
			t.Errorf("%s = %v, want a refusal naming %s", name, err, doltport.ForceEnv)
		}
	}
	_ = m.EnsureRunning()
	if len(calls) != 0 {
		t.Errorf("lifecycle actions ran: %v", calls)
	}
	if got := (&Daemon{}).doltServerPort(); got != 4001 {
		t.Errorf("doltServerPort without a manager = %d, want 4001", got)
	}
}

// A town has one daemon, which spawns its agents and exports its backups, so a
// forced tree may not be the one to start it.
func TestForcedDoltPortRefusesNewDaemon(t *testing.T) {
	t.Setenv(doltport.ForceEnv, "4001")
	town := t.TempDir()

	_, err := New(DefaultConfig(town))

	if err == nil || !strings.Contains(err.Error(), doltport.ForceEnv) {
		t.Errorf("New = %v, want a refusal naming %s", err, doltport.ForceEnv)
	}
	if entries, _ := os.ReadDir(town); len(entries) != 0 {
		t.Errorf("New wrote to the town: %v", entries)
	}
}
