//go:build !windows

package cmd

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/steveyegge/gastown/internal/doltport"
	"github.com/steveyegge/gastown/internal/doltserver"
)

// townStatePort is the port the fake town's state file records for its server.
const townStatePort = 4999

// fakeDoltTown makes a town holding the kinds of data gt dolt acts on, and makes
// it the working directory. dolt and bd are replaced by stubs that log their
// arguments to the returned file.
func fakeDoltTown(t *testing.T) (town, toolLog string) {
	t.Helper()
	town, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	backup := "migration-backup-20260101-000000"
	for path, content := range map[string]string{
		"mayor/town.json":                             `{}`,
		"mayor/rigs.json":                             `{"rigs":{"gastown":{}}}`,
		".beads/metadata.json":                        `{"backend":"dolt","dolt_database":"hq","note":"live"}`,
		"gastown/mayor/rig/.beads/metadata.json":      `{"backend":"dolt","note":"live"}`,
		"gastown/.beads/dolt/beads/.dolt/data":        "unmigrated",
		".dolt-data/hq/.dolt/data":                    "live",
		".dolt-data/orphan/.dolt/data":                "live",
		"daemon/dolt.log":                             "log line\n",
		"daemon/dolt-state.json":                      fmt.Sprintf(`{"running":true,"pid":12345,"port":%d}`, townStatePort),
		backup + "/town-beads/metadata.json":          `{"note":"stale"}`,
		backup + "/rigs/gastown/.beads/metadata.json": `{"note":"stale"}`,
	} {
		full := filepath.Join(town, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	bin := t.TempDir()
	toolLog = filepath.Join(bin, "calls.log")
	for _, name := range []string{"dolt", "bd"} {
		script := fmt.Sprintf("#!/bin/sh\necho %s \"$@\" >>%q\nexit 1\n", name, toolLog)
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GT_TOWN_ROOT", town)
	t.Setenv("GT_ROOT", town)
	t.Setenv("GT_DOLT_HOST", "")
	t.Chdir(town)
	return town, toolLog
}

// treeDigest maps every file and directory under root to a content digest.
func treeDigest(t *testing.T, root string) map[string]string {
	t.Helper()
	digest := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			digest[path] = "dir"
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		digest[path] = fmt.Sprintf("%x", sha256.Sum256(data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

// deadPort returns a loopback port that nothing is listening on.
func deadPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// listeningPort returns a loopback port that accepts and drops connections.
func listeningPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func captureOutput(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = stdout }()
	read := make(chan string)
	go func() {
		out, _ := io.ReadAll(r)
		read <- string(out)
	}()
	runErr := fn()
	_ = w.Close()
	return <-read, runErr
}

// Under a forced port, a server that port does not reach says nothing about
// whether the town's data is in use, so no gt dolt command but status may act.
func TestForcedPortRefusesDoltSubcommands(t *testing.T) {
	var commands []*cobra.Command
	var collect func(*cobra.Command)
	collect = func(parent *cobra.Command) {
		for _, c := range parent.Commands() {
			if c != doltStatusCmd {
				commands = append(commands, c)
			}
			collect(c)
		}
	}
	collect(doltCmd)
	if len(commands) == 0 {
		t.Fatal("no gt dolt subcommands found")
	}

	for _, command := range commands {
		t.Run(command.Name(), func(t *testing.T) {
			town, toolLog := fakeDoltTown(t)
			forcePort(t, strconv.Itoa(deadPort(t)))
			before := treeDigest(t, town)

			args := strings.Fields(strings.TrimPrefix(command.CommandPath(), "gt "))
			if strings.Contains(command.Use, "<") {
				args = append(args, "gastown")
			}
			rootCmd.SetArgs(args)
			t.Cleanup(func() { rootCmd.SetArgs(nil) })
			_, err := captureOutput(t, rootCmd.Execute)

			if err == nil || !strings.Contains(err.Error(), "refused while "+doltport.ForceEnv) {
				t.Errorf("gt %s = %v, want a refusal naming %s", strings.Join(args, " "), err, doltport.ForceEnv)
			}
			after := treeDigest(t, town)
			for path, sum := range before {
				if after[path] != sum {
					t.Errorf("%s changed or was removed", path)
				}
			}
			for path := range after {
				if _, ok := before[path]; !ok {
					t.Errorf("%s was created", path)
				}
			}
			if calls, err := os.ReadFile(toolLog); err == nil {
				t.Errorf("tools were run:\n%s", calls)
			}
		})
	}
}

// Status is the one gt dolt command that runs under a forced port. It describes
// that port and nothing about the town's server.
func TestForcedPortStatusReportsForcedPort(t *testing.T) {
	for name, tc := range map[string]struct {
		port func(*testing.T) int
		want string
	}{
		"served": {port: listeningPort, want: "is reachable"},
		"dead":   {port: deadPort, want: "is not reachable"},
	} {
		t.Run(name, func(t *testing.T) {
			town, _ := fakeDoltTown(t)
			port := tc.port(t)
			forcePort(t, strconv.Itoa(port))

			if err := checkForcedDoltPort(doltStatusCmd); err != nil {
				t.Fatalf("status refused: %v", err)
			}
			out, err := captureOutput(t, func() error { return runDoltStatus(doltStatusCmd, nil) })
			if err != nil {
				t.Fatalf("status: %v", err)
			}
			for _, want := range []string{tc.want, strconv.Itoa(port), "town's server is out of scope"} {
				if !strings.Contains(out, want) {
					t.Errorf("output lacks %q:\n%s", want, out)
				}
			}
			for _, unwanted := range []string{"PID", strconv.Itoa(townStatePort), filepath.Join(town, ".dolt-data")} {
				if strings.Contains(out, unwanted) {
					t.Errorf("output mentions the town's %q:\n%s", unwanted, out)
				}
			}
		})
	}
}

func TestForcedPortHealthReportsForcedPort(t *testing.T) {
	town, _ := fakeDoltTown(t)
	port := listeningPort(t)
	forcePort(t, strconv.Itoa(port))
	// The state file a health check would otherwise take its port from.
	if state, err := doltserver.LoadState(town); err != nil || state.Port != townStatePort {
		t.Fatalf("fake state = %+v, %v", state, err)
	}

	server := checkServerHealth(town)
	if !server.Running || !server.ForcedPort || server.Port != port || server.PID != 0 {
		t.Errorf("server = %+v, want running on forced port %d with no PID", server, port)
	}
	if server.DiskUsageBytes != 0 || server.DiskUsageHuman != "" {
		t.Errorf("server reports the town's disk usage: %+v", server)
	}

	out, err := captureOutput(t, func() error { return runHealth(healthCmd, nil) })
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	for _, want := range []string{fmt.Sprintf("forced port %d", port), "town's server is out of scope", "Not checked"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"PID", strconv.Itoa(townStatePort), "zombie"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("output mentions %q:\n%s", unwanted, out)
		}
	}

	healthJSON = true
	t.Cleanup(func() { healthJSON = false })
	out, err = captureOutput(t, func() error { return runHealth(healthCmd, nil) })
	if err != nil {
		t.Fatalf("health --json: %v", err)
	}
	var report map[string]any
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("health --json: %v\n%s", err, out)
	}
	if _, ok := report["processes"].(map[string]any); ok {
		t.Errorf("processes were checked: %s", out)
	}
	if report["server"].(map[string]any)["forced_port"] != true {
		t.Errorf("forced_port is not set: %s", out)
	}
}

// gt maintain backs up the town's data directory and then flattens whatever
// server the forced port names, so it may not run.
func TestForcedPortRefusesMaintain(t *testing.T) {
	town, toolLog := fakeDoltTown(t)
	forcePort(t, strconv.Itoa(deadPort(t)))
	force := maintainForce
	t.Cleanup(func() { maintainForce = force; rootCmd.SetArgs(nil) })
	before := treeDigest(t, town)

	rootCmd.SetArgs([]string{"maintain", "--force"})
	_, err := captureOutput(t, rootCmd.Execute)

	if err == nil || !strings.Contains(err.Error(), "refused while "+doltport.ForceEnv) {
		t.Errorf("gt maintain --force = %v, want a refusal naming %s", err, doltport.ForceEnv)
	}
	if after := treeDigest(t, town); !maps.Equal(before, after) {
		t.Errorf("the town changed: %v", after)
	}
	if calls, err := os.ReadFile(toolLog); err == nil {
		t.Errorf("tools were run:\n%s", calls)
	}
}

// gt up and gt mayor start the daemon through ensureDaemon.
func TestForcedPortRefusesEnsureDaemon(t *testing.T) {
	town, _ := fakeDoltTown(t)
	forcePort(t, strconv.Itoa(deadPort(t)))
	started := filepath.Join(t.TempDir(), "started")
	stub := filepath.Join(t.TempDir(), "gt")
	if err := os.WriteFile(stub, []byte(fmt.Sprintf("#!/bin/sh\n: >%q\n", started)), 0o700); err != nil {
		t.Fatal(err)
	}
	executable := daemonExecutable
	t.Cleanup(func() { daemonExecutable = executable })
	daemonExecutable = func() (string, error) { return stub, nil }

	err := ensureDaemon(town)

	if err == nil || !strings.Contains(err.Error(), "refused while "+doltport.ForceEnv) {
		t.Errorf("ensureDaemon = %v, want a refusal naming %s", err, doltport.ForceEnv)
	}
	if _, err := os.Stat(started); err == nil {
		t.Error("a daemon process was started")
	}
}
