//go:build !windows

package doltserver

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/doltport"
)

// listen returns the port of a local listener and the count of connections it
// has accepted.
func listen(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = conn.Close()
		}
	}()
	return strconv.Itoa(l.Addr().(*net.TCPAddr).Port), &accepted
}

// townWithServer returns a town that a stand-in process appears to be serving:
// it runs in the data directory and the town's pid and state files name it.
// Nothing here is a Dolt server.
func townWithServer(t *testing.T) (town string, alive func() bool, files func() string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, ".dolt-data")
	daemonDir := filepath.Join(root, "daemon")
	for _, dir := range []string{dataDir, daemonDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	server := exec.Command("sleep", "60")
	server.Dir = dataDir
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = server.Wait(); close(exited) }()
	t.Cleanup(func() { _ = server.Process.Kill(); <-exited })

	pid := strconv.Itoa(server.Process.Pid)
	pidFile := filepath.Join(daemonDir, "dolt.pid")
	stateFile := StateFile(root)
	for path, data := range map[string]string{
		pidFile:   pid + "\n",
		stateFile: `{"running":true,"pid":` + pid + `,"port":2,"data_dir":"` + dataDir + `"}`,
	} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	alive = func() bool {
		select {
		case <-exited:
			return false
		case <-time.After(200 * time.Millisecond):
			return true
		}
	}
	files = func() string {
		var all strings.Builder
		for _, path := range []string{pidFile, stateFile} {
			data, err := os.ReadFile(path)
			if err != nil {
				all.WriteString("missing " + filepath.Base(path))
			}
			all.Write(data)
		}
		return all.String()
	}
	return root, alive, files
}

func TestForcedPortNeverStopsTheTownServer(t *testing.T) {
	town, alive, files := townWithServer(t)
	port, _ := listen(t) // an isolated server answering on the forced port
	t.Setenv(doltport.ForceEnv, port)
	before := files()

	for name, stop := range map[string]func(string) error{"Stop": Stop, "KillImposters": KillImposters} {
		if err := stop(town); err == nil || !strings.Contains(err.Error(), doltport.ForceEnv) {
			t.Errorf("%s = %v, want a refusal naming %s", name, err, doltport.ForceEnv)
		}
	}
	if !alive() {
		t.Error("the town's server process was terminated")
	}
	if got := files(); got != before {
		t.Errorf("town pid and state files changed:\n%s\nwas:\n%s", got, before)
	}
}

func TestIsRunningUnderAForcedPortAsksOnlyThePort(t *testing.T) {
	town, _, files := townWithServer(t)
	port, _ := listen(t)
	before := files()

	for _, tc := range []struct {
		forced  string
		running bool
	}{
		{forced: port, running: true},
		{forced: "1", running: false},
	} {
		t.Setenv(doltport.ForceEnv, tc.forced)
		running, pid, err := IsRunning(town)
		if err != nil || running != tc.running || pid != 0 {
			t.Errorf("forced %s: IsRunning = %v, %d, %v; want %v, 0, nil", tc.forced, running, pid, err, tc.running)
		}
		if got := files(); got != before {
			t.Errorf("forced %s: town pid and state files changed:\n%s\nwas:\n%s", tc.forced, got, before)
		}
	}
}

func TestStopRefusesWithoutAProcessToSignal(t *testing.T) {
	port, _ := listen(t) // answers, but no local process is known for it
	town := townWithPort(t, port)
	t.Setenv(doltport.ForceEnv, "")
	if err := Stop(town); err == nil || !strings.Contains(err.Error(), "no process") {
		t.Errorf("Stop = %v, want a refusal for want of a process", err)
	}
}

// A mistyped override must not fall back to the town's server.
func TestMalformedForcedPortReachesNoTownPort(t *testing.T) {
	port, accepted := listen(t) // the town's configured server
	town := townWithPort(t, port)
	t.Setenv(doltport.ForceEnv, "not-a-port")
	t.Setenv("PATH", "")

	if got := strconv.Itoa(DefaultConfig(town).Port); got == port {
		t.Errorf("Port = %s, the town's", got)
	}
	if running, _, _ := IsRunning(town); running {
		t.Error("IsRunning = true")
	}
	_ = CheckServerReachable(town)
	for name, act := range map[string]func(string) error{"Start": Start, "Stop": Stop, "KillImposters": KillImposters} {
		if err := act(town); err == nil || !strings.Contains(err.Error(), doltport.ForceEnv) {
			t.Errorf("%s = %v, want a refusal naming %s", name, err, doltport.ForceEnv)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if n := accepted.Load(); n != 0 {
		t.Errorf("the town's port accepted %d connections", n)
	}
}
