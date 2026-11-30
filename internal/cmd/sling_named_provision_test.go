package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/git"
	"github.com/steveyegge/gastown/internal/polecat"
	"github.com/steveyegge/gastown/internal/rig"
	"github.com/steveyegge/gastown/internal/tmux"
)

// namedTargetTown builds a town whose rig "testrig" runs on the given backend,
// with a live polecat "toast" that sling can resolve by name.
func namedTargetTown(t *testing.T, execution string) string {
	t.Helper()
	town := t.TempDir()
	settings := `{"type":"rig-settings","version":1}`
	if execution != "" {
		settings = `{"type":"rig-settings","version":1,"execution":` + execution + `}`
	}
	for rel, body := range map[string]string{
		"mayor/town.json":              `{"type":"town","version":2,"name":"test"}`,
		"mayor/rigs.json":              `{"version":1,"rigs":{"testrig":{"git_url":"file:///nowhere"}}}`,
		"testrig/config.json":          `{"type":"rig","version":1,"name":"testrig"}`,
		"testrig/settings/config.json": settings,
		"testrig/polecats/toast/.keep": "",
	} {
		path := filepath.Join(town, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return town
}

func TestResolveTargetProvisionsNamedRemotePolecat(t *testing.T) {
	const socket = `{"backend":"socket"}`
	cases := []struct {
		name      string
		execution string
		opts      ResolveTargetOptions
		want      bool
	}{
		{"socket rig", socket, ResolveTargetOptions{HookBead: "gt-abc"}, true},
		{"local rig keeps its session", "", ResolveTargetOptions{HookBead: "gt-abc"}, false},
		{"polecat already holds the bead", socket, ResolveTargetOptions{HookBead: "gt-abc", TargetHoldsBead: true}, false},
		{"no bead to name a branch for", socket, ResolveTargetOptions{}, false},
		{"dry run", socket, ResolveTargetOptions{HookBead: "gt-abc", DryRun: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			town := namedTargetTown(t, tc.execution)
			t.Setenv("TMUX_PANE", "")
			prevSpawn, prevResolve, prevGate := spawnPolecatForSling, resolveTargetAgentFn, namedPolecatRestartCheck
			t.Cleanup(func() {
				spawnPolecatForSling, resolveTargetAgentFn, namedPolecatRestartCheck = prevSpawn, prevResolve, prevGate
			})
			resolveTargetAgentFn = func(string) (string, string, string, error) {
				return "testrig/polecats/toast", "%1", town, nil
			}
			namedPolecatRestartCheck = func(string, string, string) error { return nil }
			var got *SlingSpawnOptions
			spawnPolecatForSling = func(rigName string, opts SlingSpawnOptions) (*SpawnedPolecatInfo, error) {
				got = &opts
				return &SpawnedPolecatInfo{RigName: rigName, PolecatName: "toast", ClonePath: town}, nil
			}

			opts := tc.opts
			opts.TownRoot, opts.NoBoot = town, true
			resolved, err := resolveTarget("testrig/toast", opts)
			if err != nil {
				t.Fatalf("resolveTarget: %v", err)
			}
			if !tc.want {
				if got != nil || resolved.NewPolecatInfo != nil || resolved.Pane != "%1" {
					t.Fatalf("live session should be kept: spawn opts %+v, resolved %+v", got, resolved)
				}
				return
			}
			if got == nil {
				t.Fatalf("no work branch provisioned; sling only hooks the bead (resolved %+v)", resolved)
			}
			if got.Polecat != "toast" || got.HookBead != "gt-abc" {
				t.Fatalf("spawn opts = %+v, want polecat toast for gt-abc", got)
			}
			// A new session is what moves the worker onto the branch, so the old
			// pane must not be nudged.
			if resolved.NewPolecatInfo == nil || resolved.Pane != "" || !resolved.HookSetAtomically {
				t.Fatalf("resolved = %+v, want a deferred session start", resolved)
			}
		})
	}
}

// A named polecat is provisioned or the sling fails: it is never swapped for a
// scanned or freshly allocated one.
func TestSpawnPolecatForSlingNamedPolecat(t *testing.T) {
	for _, tc := range []struct {
		name         string
		reuseErr     error
		noWorktree   bool // the step after the reuse fails
		wantReleased string
	}{
		{name: "reused"},
		{name: "not free", reuseErr: polecat.ErrPolecatNeedsRecovery},
		{name: "fails after the reuse", noWorktree: true, wantReleased: "toast"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			town := namedTargetTown(t, `{"backend":"socket"}`)
			t.Chdir(town)
			gitDir := t.TempDir()
			// A worktree has a .git file, not a .git directory.
			cmd := exec.Command("git", "init", "-q", "--separate-git-dir", filepath.Join(t.TempDir(), "repo"), gitDir)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git init: %v: %s", err, out)
			}
			if tc.noWorktree {
				gitDir = filepath.Join(gitDir, "missing")
			}
			fake := &namedSpawnManager{
				fakeSpawnManager: fakeSpawnManager{clonePath: gitDir},
				reuseErr:         tc.reuseErr,
			}
			oldNew := newSlingPolecatManager
			t.Cleanup(func() { newSlingPolecatManager = oldNew })
			newSlingPolecatManager = func(*rig.Rig, *git.Git, *tmux.Tmux) slingPolecatManager { return fake }

			info, err := SpawnPolecatForSling("testrig", SlingSpawnOptions{
				TownRoot: town, Polecat: "toast", HookBead: "gt-abc", SkipAdmission: true,
			})
			if fake.reused != "toast" || fake.opts.HookBead != "gt-abc" {
				t.Fatalf("reused %q for %q, want toast for gt-abc", fake.reused, fake.opts.HookBead)
			}
			if fake.scanned || fake.allocated {
				t.Fatalf("scanned=%v allocated=%v, want neither", fake.scanned, fake.allocated)
			}
			if fake.released != tc.wantReleased {
				t.Fatalf("released %q, want %q", fake.released, tc.wantReleased)
			}
			if tc.noWorktree {
				if err == nil || !strings.Contains(err.Error(), "worktree verification failed") {
					t.Fatalf("err = %v, want the worktree check to fail", err)
				}
				return
			}
			if tc.reuseErr != nil {
				if !errors.Is(err, tc.reuseErr) {
					t.Fatalf("err = %v, want %v", err, tc.reuseErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("SpawnPolecatForSling: %v", err)
			}
			if !info.Existing || info.PolecatName != "toast" {
				t.Fatalf("info = %+v, want the existing polecat toast", info)
			}
		})
	}
}

// healthyDoltManager is a real polecat.Manager in a town with no Dolt server.
type healthyDoltManager struct{ *polecat.Manager }

func (healthyDoltManager) CheckDoltHealth() error         { return nil }
func (healthyDoltManager) CheckDoltServerCapacity() error { return nil }

// A polecat with a live session and no clean record needs review. Naming it in
// a sling is refused, and the session is still running afterwards.
func TestSpawnPolecatForSlingRefusedNamedPolecatKeepsSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bd stub is a shell script")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	town := namedTargetTown(t, `{"backend":"socket"}`)
	binDir := t.TempDir()
	// No hooked or assigned work, and no agent bead.
	_ = writeBDStub(t, binDir, `#!/bin/sh
for arg in "$@"; do
  case "$arg" in
    show) echo 'no issue found' >&2; exit 1 ;;
  esac
done
echo '[]'
`, "")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir(town)

	r := &rig.Rig{Name: "testrig", Path: filepath.Join(town, "testrig")}
	socket := fmt.Sprintf("gt-named-%d", os.Getpid())
	tm := tmux.NewTmuxWithSocket(socket)
	sessionName := polecat.NewSessionManager(tm, r).SessionName("toast")
	if out, err := exec.Command("tmux", "-L", socket, "new-session", "-d", "-s", sessionName, "sleep 300").CombinedOutput(); err != nil {
		t.Fatalf("tmux new-session: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "-L", socket, "kill-server").Run() })

	mgr := healthyDoltManager{polecat.NewManager(r, git.NewGit(r.Path), tm)}
	if p, err := mgr.Get("toast"); err != nil || p.State != polecat.StateReviewNeeded {
		t.Fatalf("Get(toast) = %+v, %v; want review-needed", p, err)
	}
	oldNew := newSlingPolecatManager
	t.Cleanup(func() { newSlingPolecatManager = oldNew })
	newSlingPolecatManager = func(*rig.Rig, *git.Git, *tmux.Tmux) slingPolecatManager { return mgr }

	_, err := SpawnPolecatForSling("testrig", SlingSpawnOptions{
		TownRoot: town, Polecat: "toast", HookBead: "gt-abc", SkipAdmission: true,
	})
	if !errors.Is(err, polecat.ErrPolecatNeedsRecovery) {
		t.Fatalf("err = %v, want %v", err, polecat.ErrPolecatNeedsRecovery)
	}
	if running, err := tm.HasSession(sessionName); err != nil || !running {
		t.Fatalf("session %s running = %v, %v; a refused sling must leave it", sessionName, running, err)
	}
}

// A sling that fails before the new session starts returns the named polecat to
// the idle pool; otherwise it could not be slung to again.
func TestSlingReleasesNamedPolecatWhenSessionFailsToStart(t *testing.T) {
	town := namedTargetTown(t, `{"backend":"socket"}`)
	binDir := t.TempDir()
	script := `#!/bin/sh
for arg in "$@"; do
  case "$arg" in
    show) echo '[{"title":"Test issue","status":"open","assignee":"","description":""}]'; exit 0 ;;
  esac
done
exit 0
`
	_ = writeBDStub(t, binDir, script, "@echo off\r\nexit /b 0\r\n")
	if runtime.GOOS == "windows" {
		t.Skip("bd stub is a shell script")
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(EnvGTRole, "mayor")
	t.Setenv("GT_POLECAT", "")
	t.Setenv("GT_CREW", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("GT_TEST_NO_NUDGE", "1")
	t.Chdir(town)

	prevNoConvoy, prevNoBoot, prevRaw := slingNoConvoy, slingNoBoot, slingHookRawBead
	prevSpawn, prevResolve, prevGate := spawnPolecatForSling, resolveTargetAgentFn, namedPolecatRestartCheck
	prevHook, prevStart := hookBeadWithRetryFn, startPolecatSessionFn
	prevRollback, prevRelease := rollbackSlingArtifactsFn, releaseNamedPolecatFn
	t.Cleanup(func() {
		slingNoConvoy, slingNoBoot, slingHookRawBead = prevNoConvoy, prevNoBoot, prevRaw
		spawnPolecatForSling, resolveTargetAgentFn, namedPolecatRestartCheck = prevSpawn, prevResolve, prevGate
		hookBeadWithRetryFn, startPolecatSessionFn = prevHook, prevStart
		rollbackSlingArtifactsFn, releaseNamedPolecatFn = prevRollback, prevRelease
	})
	slingNoConvoy, slingNoBoot, slingHookRawBead = true, true, true
	prevForce := slingForce
	t.Cleanup(func() { slingForce = prevForce })
	slingForce = true // the town has no bead routes
	resolveTargetAgentFn = func(string) (string, string, string, error) {
		return "testrig/polecats/toast", "%1", town, nil
	}
	namedPolecatRestartCheck = func(string, string, string) error { return nil }
	spawnPolecatForSling = func(rigName string, _ SlingSpawnOptions) (*SpawnedPolecatInfo, error) {
		return &SpawnedPolecatInfo{RigName: rigName, PolecatName: "toast", ClonePath: town, Existing: true}, nil
	}
	hookBeadWithRetryFn = func(string, string, string) error { return nil }
	startPolecatSessionFn = func(*SpawnedPolecatInfo) (string, error) {
		return "", errors.New("session died")
	}
	rollbackSlingArtifactsFn = func(*SpawnedPolecatInfo, string, string, string) {}
	released := ""
	releaseNamedPolecatFn = func(_ string, info *SpawnedPolecatInfo) { released = info.PolecatName }

	err := runSling(nil, []string{"gt-abc123", "testrig/toast"})
	if err == nil || !strings.Contains(err.Error(), "session died") {
		t.Fatalf("err = %v, want the session start failure", err)
	}
	if released != "toast" {
		t.Fatalf("released %q, want toast", released)
	}
}

type namedSpawnManager struct {
	fakeSpawnManager
	reuseErr           error
	reused             string
	opts               polecat.AddOptions
	scanned, allocated bool
	released           string
}

func (m *namedSpawnManager) Get(name string) (*polecat.Polecat, error) {
	return &polecat.Polecat{Name: name, State: polecat.StateIdle, ClonePath: m.clonePath}, nil
}

func (m *namedSpawnManager) ReleaseUnstartedReuse(name string) error {
	m.released = name
	return nil
}

func (m *namedSpawnManager) ReuseIdlePolecat(name string, opts polecat.AddOptions) (*polecat.Polecat, error) {
	m.reused, m.opts = name, opts
	return &polecat.Polecat{Name: name}, m.reuseErr
}

func (m *namedSpawnManager) FindIdlePolecatContext(context.Context, func(int, int)) (*polecat.Polecat, error) {
	m.scanned = true
	return nil, nil
}

func (m *namedSpawnManager) AllocateAndAdd(polecat.AddOptions) (string, *polecat.Polecat, error) {
	m.allocated = true
	return "", nil, errors.New("must not allocate")
}
