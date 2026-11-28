package doltserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/doltport"
)

// townWithPort returns a town whose files all name port.
func townWithPort(t *testing.T, port string) string {
	t.Helper()
	town := t.TempDir()
	for name, data := range map[string]string{
		".dolt-data/config.yaml": "listener:\n  port: " + port + "\n",
		"mayor/daemon.json":      `{"env":{"GT_DOLT_PORT":"` + port + `"}}`,
		".beads/metadata.json":   `{"dolt_server_port":` + port + `,"dolt_server_host":"127.0.0.1"}`,
	} {
		path := filepath.Join(town, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return town
}

func TestForcedDoltPortOutranksTownConfig(t *testing.T) {
	town := townWithPort(t, "4000")
	t.Setenv("GT_DOLT_PORT", "5000")
	for _, tc := range []struct {
		forced       string
		ignoreConfig string
		want         int
	}{
		{forced: "", want: 4000},
		{forced: "abc", want: 4000},
		{forced: "0", want: 4000},
		{forced: "1", want: 1},
		{forced: "1", ignoreConfig: "1", want: 1},
	} {
		t.Setenv(doltport.ForceEnv, tc.forced)
		t.Setenv("GT_DOLT_IGNORE_CONFIG", tc.ignoreConfig)
		if got := DefaultConfig(town).Port; got != tc.want {
			t.Errorf("forced %q, ignore config %q: Port = %d, want %d", tc.forced, tc.ignoreConfig, got, tc.want)
		}
	}
}

func TestForcedDoltPortIsNotRecordedInMetadata(t *testing.T) {
	// 1 throughout: nothing here may name a port a server could be on.
	town := townWithPort(t, "2")
	t.Setenv(doltport.ForceEnv, "1")
	if err := EnsureMetadata(town, "hq"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(town, ".beads", "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Port int `json:"dolt_server_port"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Port != 2 {
		t.Errorf("dolt_server_port = %d, want the recorded 2", got.Port)
	}
}

func TestNoDoltServerIsStartedUnderAForcedPort(t *testing.T) {
	town := townWithPort(t, "1")
	t.Setenv("PATH", "") // a regression must not find a dolt to start
	t.Setenv(doltport.ForceEnv, "1")
	if err := Start(town); err == nil || !strings.Contains(err.Error(), doltport.ForceEnv) {
		t.Errorf("Start = %v, want a refusal naming %s", err, doltport.ForceEnv)
	}
}
