package polecat

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/checkpoint"
	"github.com/steveyegge/gastown/internal/git"
	"github.com/steveyegge/gastown/internal/rig"
	"github.com/steveyegge/gastown/internal/session"
	"github.com/steveyegge/gastown/internal/testutil"
	"github.com/steveyegge/gastown/internal/tmux"
)

// installMockBd places a fake bd binary in PATH that handles the commands
// needed by AddWithOptions (init, create, show, config, update, slot, etc.).
// This allows polecat tests to run without a real bd installation.
//
// On Windows, uses a .cmd→PowerShell wrapper (batch echo mangles JSON quotes).
// Pattern borrowed from internal/cmd/rig_integration_test.go:mockBdCommand.
func installMockBd(t *testing.T) {
	t.Helper()
	binDir := t.TempDir()

	if runtime.GOOS == "windows" {
		psPath := filepath.Join(binDir, "bd.ps1")
		psScript := `# Mock bd for polecat tests (PowerShell)
$cmd = ''
foreach ($arg in $args) {
  if ($arg -like '--*') { continue }
  $cmd = $arg
  break
}
switch ($cmd) {
  'init'   { exit 0 }
  'config' { exit 0 }
  'create' {
    $beadId = 'mock-1'
    foreach ($arg in $args) {
      if ($arg -like '--id=*') { $beadId = $arg.Substring(5) }
    }
    Write-Output ("{""id"":""" + $beadId + """,""status"":""open"",""created_at"":""2025-01-01T00:00:00Z""}")
    exit 0
  }
  'show' {
    Write-Error '{"error":"not found"}'
    exit 1
  }
  default { exit 0 }
}
`
		cmdScript := "@echo off\r\npwsh -NoProfile -NoLogo -File \"" + psPath + "\" %*\r\n"
		if err := os.WriteFile(psPath, []byte(psScript), 0644); err != nil {
			t.Fatalf("write mock bd.ps1: %v", err)
		}
		if err := os.WriteFile(filepath.Join(binDir, "bd.cmd"), []byte(cmdScript), 0644); err != nil {
			t.Fatalf("write mock bd.cmd: %v", err)
		}
	} else {
		script := `#!/bin/sh
# Mock bd for polecat tests.
# Find the actual command (skip global flags like --allow-stale).
cmd=""
for arg in "$@"; do
  case "$arg" in
    --*) ;; # skip flags
    *) cmd="$arg"; break ;;
  esac
done
case "$cmd" in
  init|config|update|slot|reopen|migrate)
    exit 0
    ;;
  create)
    bead_id="mock-1"
    for arg in "$@"; do
      case "$arg" in
        --id=*) bead_id="${arg#--id=}" ;;
      esac
    done
    echo "{\"id\":\"$bead_id\",\"status\":\"open\",\"created_at\":\"2025-01-01T00:00:00Z\"}"
    exit 0
    ;;
  show)
    id=""
    seen_show=0
    for arg in "$@"; do
      if [ "$seen_show" = 0 ]; then
        [ "$arg" = "show" ] && seen_show=1
        continue
      fi
      case "$arg" in --*) continue ;; esac
      id="$arg"
      break
    done
    printf '[{"id":"%s","title":"agent","issue_type":"agent","description":"agent\\n\\nrole_type: polecat\\nagent_state: idle\\nhook_bead: null\\ncleanup_status: clean"}]\n' "$id"
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`
		if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(script), 0755); err != nil {
			t.Fatalf("write mock bd: %v", err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func setupCanonicalBranchManagerTest(t *testing.T) (*Manager, string) {
	t.Helper()
	installMockBd(t)

	root := t.TempDir()
	mayorRig := filepath.Join(root, "mayor", "rig")
	if err := os.MkdirAll(mayorRig, 0755); err != nil {
		t.Fatalf("mkdir mayor/rig: %v", err)
	}

	rigBeads := filepath.Join(root, ".beads")
	if err := os.MkdirAll(rigBeads, 0755); err != nil {
		t.Fatalf("mkdir rig .beads: %v", err)
	}
	mayorBeads := filepath.Join(mayorRig, ".beads")
	if err := os.MkdirAll(mayorBeads, 0755); err != nil {
		t.Fatalf("mkdir mayor/rig/.beads: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rigBeads, "redirect"), []byte("mayor/rig/.beads\n"), 0644); err != nil {
		t.Fatalf("write rig redirect: %v", err)
	}

	cmd := exec.Command("git", "init", "-b", "main")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	readmePath := filepath.Join(mayorRig, "README.md")
	if err := os.WriteFile(readmePath, []byte("# Test\n"), 0644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	mayorGit := git.NewGit(mayorRig)
	if err := mayorGit.Add("README.md"); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if err := mayorGit.Commit("Initial commit"); err != nil {
		t.Fatalf("git commit: %v", err)
	}

	cmd = exec.Command("git", "remote", "add", "origin", mayorRig)
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}
	cmd = exec.Command("git", "update-ref", "refs/remotes/origin/main", "HEAD")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git update-ref: %v\n%s", err, out)
	}

	r := &rig.Rig{Name: "rig", Path: root}
	return NewManager(r, git.NewGit(root), nil), mayorRig
}

func createStalePolecatCommit(t *testing.T, repoPath, startPoint, branchName string) string {
	t.Helper()

	repoGit := git.NewGit(repoPath)
	if err := repoGit.CheckoutNewBranch(branchName, startPoint); err != nil {
		t.Fatalf("checkout stale branch %s from %s: %v", branchName, startPoint, err)
	}

	fileName := strings.NewReplacer("/", "-", "@", "-").Replace(branchName) + ".txt"
	if err := os.WriteFile(filepath.Join(repoPath, fileName), []byte(branchName+"\n"), 0644); err != nil {
		t.Fatalf("write stale branch marker: %v", err)
	}
	if err := repoGit.Add(fileName); err != nil {
		t.Fatalf("git add stale branch marker: %v", err)
	}
	if err := repoGit.Commit("Create stale polecat branch"); err != nil {
		t.Fatalf("git commit stale branch marker: %v", err)
	}

	sha, err := repoGit.Rev("HEAD")
	if err != nil {
		t.Fatalf("resolve stale branch commit: %v", err)
	}
	return sha
}

func TestStateIsWorking(t *testing.T) {
	tests := []struct {
		state   State
		working bool
	}{
		{StateWorking, true},
		{StateDone, false},
		{StateStuck, false},
	}

	for _, tt := range tests {
		if got := tt.state.IsWorking(); got != tt.working {
			t.Errorf("%s.IsWorking() = %v, want %v", tt.state, got, tt.working)
		}
	}
}

func TestPolecatSummary(t *testing.T) {
	p := &Polecat{
		Name:  "Toast",
		State: StateWorking,
		Issue: "gt-abc",
	}

	summary := p.Summary()
	if summary.Name != "Toast" {
		t.Errorf("Name = %q, want Toast", summary.Name)
	}
	if summary.State != StateWorking {
		t.Errorf("State = %v, want StateWorking", summary.State)
	}
	if summary.Issue != "gt-abc" {
		t.Errorf("Issue = %q, want gt-abc", summary.Issue)
	}
}

func TestListEmpty(t *testing.T) {
	root := t.TempDir()
	r := &rig.Rig{
		Name: "test-rig",
		Path: root,
	}
	m := NewManager(r, git.NewGit(root), nil)

	polecats, err := m.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(polecats) != 0 {
		t.Errorf("polecats count = %d, want 0", len(polecats))
	}
}

func TestGetNotFound(t *testing.T) {
	root := t.TempDir()
	r := &rig.Rig{
		Name: "test-rig",
		Path: root,
	}
	m := NewManager(r, git.NewGit(root), nil)

	_, err := m.Get("nonexistent")
	if err != ErrPolecatNotFound {
		t.Errorf("Get = %v, want ErrPolecatNotFound", err)
	}
}

func TestRemoveNotFound(t *testing.T) {
	root := t.TempDir()
	r := &rig.Rig{
		Name: "test-rig",
		Path: root,
	}
	m := NewManager(r, git.NewGit(root), nil)

	err := m.Remove("nonexistent", false)
	if err != ErrPolecatNotFound {
		t.Errorf("Remove = %v, want ErrPolecatNotFound", err)
	}
}

func TestActiveWorkBeadsForCleanupFiltersAssignedIssues(t *testing.T) {
	issues := []*beads.Issue{
		{ID: "open-work", Status: "open", Type: "task"},
		{ID: "progress-work", Status: "in_progress", Type: "task"},
		{ID: "hooked-work", Status: beads.StatusHooked, Type: "task"},
		{ID: "closed-work", Status: "closed", Type: "task"},
		{ID: "agent", Status: "open", Type: "agent"},
		{ID: "protected", Status: "open", Type: "task", Labels: []string{"gt:keep"}},
		{ID: "deferred", Status: "deferred", Type: "task"},
		nil,
	}

	got := activeWorkBeadsForCleanup(issues)
	want := []string{"open-work", "progress-work", "hooked-work"}
	if len(got) != len(want) {
		t.Fatalf("got %d issue(s), want %d: %#v", len(got), len(want), got)
	}
	for i := range got {
		if got[i].ID != want[i] {
			t.Fatalf("got IDs %v, want %v", issueIDs(got), want)
		}
	}
}

func issueIDs(issues []*beads.Issue) []string {
	ids := make([]string, 0, len(issues))
	for _, issue := range issues {
		if issue != nil {
			ids = append(ids, issue.ID)
		}
	}
	return ids
}

func TestPolecatDir(t *testing.T) {
	r := &rig.Rig{
		Name: "test-rig",
		Path: "/home/user/ai/test-rig",
	}
	m := NewManager(r, git.NewGit(r.Path), nil)

	dir := m.polecatDir("Toast")
	expected := "/home/user/ai/test-rig/polecats/Toast"
	if filepath.ToSlash(dir) != expected {
		t.Errorf("polecatDir = %q, want %q", dir, expected)
	}
}

func TestAssigneeID(t *testing.T) {
	r := &rig.Rig{
		Name: "test-rig",
		Path: "/home/user/ai/test-rig",
	}
	m := NewManager(r, git.NewGit(r.Path), nil)

	id := m.assigneeID("Toast")
	expected := "test-rig/polecats/Toast"
	if id != expected {
		t.Errorf("assigneeID = %q, want %q", id, expected)
	}
}

// TestAgentBeadID_Deterministic verifies that agentBeadID returns the same string
// on repeated calls regardless of process working directory. Regression test for
// gt-lph: the old implementation called workspace.Find on each invocation, which
// could resolve differently depending on cwd, causing non-deterministic IDs across
// Manager instances for the same rig path.
func TestAgentBeadID_Deterministic(t *testing.T) {
	townRoot := t.TempDir()
	rigPath := filepath.Join(townRoot, "myrig")
	if err := os.MkdirAll(rigPath, 0755); err != nil {
		t.Fatalf("mkdir rig: %v", err)
	}

	r := &rig.Rig{
		Name: "myrig",
		Path: rigPath,
	}

	// Construct two Managers from the same rig path — they must produce
	// identical agentBeadIDs regardless of construction context.
	m1 := NewManager(r, git.NewGit(rigPath), nil)
	m2 := NewManager(r, git.NewGit(rigPath), nil)

	id1a := m1.agentBeadID("Toast")
	id1b := m1.agentBeadID("Toast")
	id2 := m2.agentBeadID("Toast")

	// Same Manager, repeated calls — must be identical.
	if id1a != id1b {
		t.Errorf("agentBeadID not stable across calls: %q vs %q", id1a, id1b)
	}

	// Different Manager, same rig — must be identical.
	if id1a != id2 {
		t.Errorf("agentBeadID differs across Managers for same rig: %q vs %q", id1a, id2)
	}

	// Verify the ID is non-empty and contains expected components.
	if id1a == "" {
		t.Fatal("agentBeadID returned empty string")
	}

	// Change process working directory and construct a third Manager —
	// the ID must still match (the old bug: workspace.Find resolved
	// differently from different cwds).
	origDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(townRoot); err != nil {
		t.Fatalf("Chdir to townRoot: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	m3 := NewManager(r, git.NewGit(rigPath), nil)
	id3 := m3.agentBeadID("Toast")
	if id1a != id3 {
		t.Errorf("agentBeadID differs after cwd change: %q (original) vs %q (after chdir)", id1a, id3)
	}
}

func TestNewManager_NamepoolFromRigConfig(t *testing.T) {
	townRoot := t.TempDir()
	rigPath := filepath.Join(townRoot, "myrig")
	if err := os.MkdirAll(rigPath, 0755); err != nil {
		t.Fatal(err)
	}

	// Write rig config.json with polecat_names (no settings/config.json)
	rigConfig := `{"polecat_names": ["alpha", "beta", "gamma"]}`
	if err := os.WriteFile(filepath.Join(rigPath, "config.json"), []byte(rigConfig), 0644); err != nil {
		t.Fatal(err)
	}

	r := &rig.Rig{Name: "myrig", Path: rigPath}
	m := NewManager(r, git.NewGit(rigPath), nil)
	pool := m.GetNamePool()

	name, err := pool.Allocate()
	if err != nil {
		t.Fatalf("Allocate error: %v", err)
	}
	if name != "alpha" {
		t.Errorf("expected first name from rig config (alpha), got %q", name)
	}
}

// Note: State persistence tests removed - state is now derived from beads assignee field.
// Integration tests should verify beads-based state management.

func TestGetReturnsWorkingWithoutBeads(t *testing.T) {
	// When beads is not available, Get should return StateWorking
	// (assume the polecat is doing something if it exists)
	//
	// Skip if bd is installed - the test assumes bd is unavailable, but when bd
	// is present it queries beads and returns actual state instead of defaulting.
	if _, err := exec.LookPath("bd"); err == nil {
		t.Skip("skipping: bd is installed, test requires bd to be unavailable")
	}

	root := t.TempDir()
	polecatDir := filepath.Join(root, "polecats", "Test")
	if err := os.MkdirAll(polecatDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	// Create mayor/rig directory for beads (but no actual beads)
	mayorRigDir := filepath.Join(root, "mayor", "rig")
	if err := os.MkdirAll(mayorRigDir, 0755); err != nil {
		t.Fatalf("mkdir mayor/rig: %v", err)
	}

	r := &rig.Rig{
		Name: "test-rig",
		Path: root,
	}
	m := NewManager(r, git.NewGit(root), nil)

	// Get should return polecat with StateWorking (assume active if beads unavailable)
	polecat, err := m.Get("Test")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	if polecat.Name != "Test" {
		t.Errorf("Name = %q, want Test", polecat.Name)
	}
	if polecat.State != StateWorking {
		t.Errorf("State = %v, want StateWorking (beads not available)", polecat.State)
	}
}

func TestListWithPolecats(t *testing.T) {
	root := t.TempDir()

	// Create some polecat directories (state is now derived from beads, not state files)
	for _, name := range []string{"Toast", "Cheedo"} {
		polecatDir := filepath.Join(root, "polecats", name)
		if err := os.MkdirAll(polecatDir, 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "polecats", ".claude"), 0755); err != nil {
		t.Fatalf("mkdir .claude: %v", err)
	}
	// Create mayor/rig for beads path
	mayorRig := filepath.Join(root, "mayor", "rig")
	if err := os.MkdirAll(mayorRig, 0755); err != nil {
		t.Fatalf("mkdir mayor/rig: %v", err)
	}

	r := &rig.Rig{
		Name: "test-rig",
		Path: root,
	}
	m := NewManager(r, git.NewGit(root), nil)

	polecats, err := m.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(polecats) != 2 {
		t.Errorf("polecats count = %d, want 2", len(polecats))
	}
}

// Note: TestSetState, TestAssignIssue, and TestClearIssue were removed.
// These operations now require a running beads instance and are tested
// via integration tests. The unit tests here focus on testing the basic
// polecat lifecycle operations that don't require beads.

func TestSetStateWithoutBeads(t *testing.T) {
	// SetState should not error when beads is not available
	root := t.TempDir()
	polecatDir := filepath.Join(root, "polecats", "Test")
	if err := os.MkdirAll(polecatDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// Create mayor/rig for beads path
	mayorRig := filepath.Join(root, "mayor", "rig")
	if err := os.MkdirAll(mayorRig, 0755); err != nil {
		t.Fatalf("mkdir mayor/rig: %v", err)
	}

	r := &rig.Rig{
		Name: "test-rig",
		Path: root,
	}
	m := NewManager(r, git.NewGit(root), nil)

	// SetState should succeed (no-op when no issue assigned)
	err := m.SetState("Test", StateWorking)
	if err != nil {
		t.Errorf("SetState: %v (expected no error when no beads/issue)", err)
	}
}

func TestClearIssueWithoutAssignment(t *testing.T) {
	// ClearIssue should not error when no issue is assigned
	root := t.TempDir()
	polecatDir := filepath.Join(root, "polecats", "Test")
	if err := os.MkdirAll(polecatDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// Create mayor/rig for beads path
	mayorRig := filepath.Join(root, "mayor", "rig")
	if err := os.MkdirAll(mayorRig, 0755); err != nil {
		t.Fatalf("mkdir mayor/rig: %v", err)
	}

	r := &rig.Rig{
		Name: "test-rig",
		Path: root,
	}
	m := NewManager(r, git.NewGit(root), nil)

	// ClearIssue should succeed even when no issue assigned
	err := m.ClearIssue("Test")
	if err != nil {
		t.Errorf("ClearIssue: %v (expected no error when no assignment)", err)
	}
}

// NOTE: TestInstallCLAUDETemplate tests were removed.
// We no longer write CLAUDE.md to worktrees - Gas Town context is injected
// ephemerally via SessionStart hook (gt prime) to prevent leaking internal
// architecture into project repos.

func TestAddWithOptions_HasAgentsMD(t *testing.T) {
	// This test verifies that AGENTS.md exists in polecat worktrees after creation.
	// AGENTS.md is critical for polecats to "land the plane" properly.
	installMockBd(t)

	root := t.TempDir()

	// Create mayor/rig directory structure (this acts as repo base when no .repo.git)
	mayorRig := filepath.Join(root, "mayor", "rig")
	if err := os.MkdirAll(mayorRig, 0755); err != nil {
		t.Fatalf("mkdir mayor/rig: %v", err)
	}

	// Initialize git repo in mayor/rig
	cmd := exec.Command("git", "init")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	// Create AGENTS.md with test content
	agentsMDContent := []byte("# AGENTS.md\n\nTest content for polecats.\n")
	agentsMDPath := filepath.Join(mayorRig, "AGENTS.md")
	if err := os.WriteFile(agentsMDPath, agentsMDContent, 0644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}

	// Commit AGENTS.md so it's part of the repo
	mayorGit := git.NewGit(mayorRig)
	if err := mayorGit.Add("AGENTS.md"); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if err := mayorGit.Commit("Add AGENTS.md"); err != nil {
		t.Fatalf("git commit: %v", err)
	}

	// AddWithOptions needs origin/main to exist. Add self as origin and create tracking ref.
	cmd = exec.Command("git", "remote", "add", "origin", mayorRig)
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}
	// When using a local directory as remote, fetch doesn't create tracking branches.
	// Create origin/main manually since AddWithOptions expects origin/main by default.
	cmd = exec.Command("git", "update-ref", "refs/remotes/origin/main", "HEAD")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git update-ref: %v\n%s", err, out)
	}

	// Create rig-level .beads directory with redirect to mayor/rig/.beads
	rigBeads := filepath.Join(root, ".beads")
	if err := os.MkdirAll(rigBeads, 0755); err != nil {
		t.Fatalf("mkdir rig .beads: %v", err)
	}
	mayorBeads := filepath.Join(mayorRig, ".beads")
	if err := os.MkdirAll(mayorBeads, 0755); err != nil {
		t.Fatalf("mkdir mayor/rig/.beads: %v", err)
	}
	rigRedirect := filepath.Join(rigBeads, "redirect")
	if err := os.WriteFile(rigRedirect, []byte("mayor/rig/.beads\n"), 0644); err != nil {
		t.Fatalf("write rig redirect: %v", err)
	}

	// Create rig pointing to root
	r := &rig.Rig{
		Name: "rig",
		Path: root,
	}
	m := NewManager(r, git.NewGit(root), nil)

	// Create polecat via AddWithOptions
	polecat, err := m.AddWithOptions("TestAgent", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}

	// Verify AGENTS.md exists in the worktree
	worktreeAgentsMD := filepath.Join(polecat.ClonePath, "AGENTS.md")
	if _, err := os.Stat(worktreeAgentsMD); os.IsNotExist(err) {
		t.Errorf("AGENTS.md does not exist in worktree at %s", worktreeAgentsMD)
	}

	// Verify content matches
	content, err := os.ReadFile(worktreeAgentsMD)
	if err != nil {
		t.Fatalf("read worktree AGENTS.md: %v", err)
	}
	gotContent := strings.ReplaceAll(string(content), "\r\n", "\n")
	wantContent := strings.ReplaceAll(string(agentsMDContent), "\r\n", "\n")
	if gotContent != wantContent {
		t.Errorf("AGENTS.md content = %q, want %q", gotContent, wantContent)
	}
}

// TestReconcilePoolWith tests all permutations of directory and session existence.
// This is the core allocation policy logic.
//
// Truth table:
//
//	HasDir | HasSession | Result
//	-------|------------|------------------
//	false  | false      | available (not in-use)
//	true   | false      | in-use (normal finished polecat)
//	false  | true       | orphan → kill session, available
//	true   | true       | in-use (normal working polecat)
func TestReconcilePoolWith(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		namesWithDirs     []string
		namesWithSessions []string
		wantInUse         []string // names that should be marked in-use
		wantOrphans       []string // sessions that should be killed
	}{
		{
			name:              "no dirs, no sessions - all available",
			namesWithDirs:     []string{},
			namesWithSessions: []string{},
			wantInUse:         []string{},
			wantOrphans:       []string{},
		},
		{
			name:              "has dir, no session - in use",
			namesWithDirs:     []string{"toast"},
			namesWithSessions: []string{},
			wantInUse:         []string{"toast"},
			wantOrphans:       []string{},
		},
		{
			name:              "no dir, has session - orphan killed",
			namesWithDirs:     []string{},
			namesWithSessions: []string{"nux"},
			wantInUse:         []string{},
			wantOrphans:       []string{"nux"},
		},
		{
			name:              "has dir, has session - in use",
			namesWithDirs:     []string{"capable"},
			namesWithSessions: []string{"capable"},
			wantInUse:         []string{"capable"},
			wantOrphans:       []string{},
		},
		{
			name:              "mixed: one with dir, one orphan session",
			namesWithDirs:     []string{"toast"},
			namesWithSessions: []string{"toast", "nux"},
			wantInUse:         []string{"toast"},
			wantOrphans:       []string{"nux"},
		},
		{
			name:              "multiple dirs, no sessions",
			namesWithDirs:     []string{"toast", "nux", "capable"},
			namesWithSessions: []string{},
			wantInUse:         []string{"capable", "nux", "toast"},
			wantOrphans:       []string{},
		},
		{
			name:              "multiple orphan sessions",
			namesWithDirs:     []string{},
			namesWithSessions: []string{"slit", "rictus"},
			wantInUse:         []string{},
			wantOrphans:       []string{"rictus", "slit"},
		},
		{
			name:              "complex: dirs, valid sessions, orphan sessions",
			namesWithDirs:     []string{"toast", "capable"},
			namesWithSessions: []string{"toast", "nux", "slit"},
			wantInUse:         []string{"capable", "toast"},
			wantOrphans:       []string{"nux", "slit"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create temporary directory for pool state
			tmpDir, err := os.MkdirTemp("", "reconcile-test-*")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = os.RemoveAll(tmpDir) }()

			// Create rig and manager (nil tmux for unit test)
			// Use "myrig" which hashes to mad-max theme
			r := &rig.Rig{
				Name: "myrig",
				Path: tmpDir,
			}
			m := NewManager(r, nil, nil)

			// Call ReconcilePoolWith
			m.ReconcilePoolWith(tt.namesWithDirs, tt.namesWithSessions)

			// Verify in-use names
			gotInUse := m.namePool.ActiveNames()
			sort.Strings(gotInUse)
			sort.Strings(tt.wantInUse)

			if len(gotInUse) != len(tt.wantInUse) {
				t.Errorf("in-use count: got %d, want %d", len(gotInUse), len(tt.wantInUse))
			}
			for i := range tt.wantInUse {
				if i >= len(gotInUse) || gotInUse[i] != tt.wantInUse[i] {
					t.Errorf("in-use names: got %v, want %v", gotInUse, tt.wantInUse)
					break
				}
			}

			// Verify orphans would be identified correctly
			// (actual killing requires tmux, tested separately)
			dirSet := make(map[string]bool)
			for _, name := range tt.namesWithDirs {
				dirSet[name] = true
			}
			var gotOrphans []string
			for _, name := range tt.namesWithSessions {
				if !dirSet[name] {
					gotOrphans = append(gotOrphans, name)
				}
			}
			sort.Strings(gotOrphans)
			sort.Strings(tt.wantOrphans)

			if len(gotOrphans) != len(tt.wantOrphans) {
				t.Errorf("orphan count: got %d, want %d", len(gotOrphans), len(tt.wantOrphans))
			}
			for i := range tt.wantOrphans {
				if i >= len(gotOrphans) || gotOrphans[i] != tt.wantOrphans[i] {
					t.Errorf("orphans: got %v, want %v", gotOrphans, tt.wantOrphans)
					break
				}
			}
		})
	}
}

// TestReconcilePoolWith_Allocation verifies that allocation respects reconciled state.
func TestReconcilePoolWith_Allocation(t *testing.T) {
	t.Parallel()

	tmpDir, err := os.MkdirTemp("", "reconcile-alloc-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	// Use "myrig" which hashes to mad-max theme
	r := &rig.Rig{
		Name: "myrig",
		Path: tmpDir,
	}
	m := NewManager(r, nil, nil)

	// Mark first few pool names as in-use via directories
	// (furiosa, nux, slit are first 3 in mad-max theme)
	m.ReconcilePoolWith([]string{"furiosa", "nux", "slit"}, []string{})

	// First allocation should skip in-use names
	name, err := m.namePool.Allocate()
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}

	// Should get "rictus" (4th in mad-max theme), not furiosa/nux/slit
	if name == "furiosa" || name == "nux" || name == "slit" {
		t.Errorf("allocated in-use name %q, should have skipped", name)
	}
	if name != "rictus" {
		t.Errorf("expected rictus (4th name), got %q", name)
	}
}

// TestReconcilePoolWith_OrphanDoesNotBlockAllocation verifies orphan sessions
// don't prevent name allocation (they're killed, freeing the name).
func TestReconcilePoolWith_OrphanDoesNotBlockAllocation(t *testing.T) {
	t.Parallel()

	tmpDir, err := os.MkdirTemp("", "reconcile-orphan-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	// Use "myrig" which hashes to mad-max theme
	r := &rig.Rig{
		Name: "myrig",
		Path: tmpDir,
	}
	m := NewManager(r, nil, nil)

	// furiosa has orphan session (no dir) - should NOT block allocation
	m.ReconcilePoolWith([]string{}, []string{"furiosa"})

	// furiosa should be available (orphan session killed, name freed)
	name, err := m.namePool.Allocate()
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}

	if name != "furiosa" {
		t.Errorf("expected furiosa (orphan freed), got %q", name)
	}
}

func TestIsDoltConfigError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil error", nil, false},
		{"transient optimistic lock", fmt.Errorf("optimistic lock failed"), false},
		{"transient serialization", fmt.Errorf("serialization failure"), false},
		{"not initialized", fmt.Errorf("database not initialized"), true},
		{"no such table", fmt.Errorf("no such table: issues"), true},
		{"table not found", fmt.Errorf("table not found: issues"), true},
		{"issue_prefix missing", fmt.Errorf("issue_prefix not configured"), true},
		{"no database", fmt.Errorf("no database found at path"), true},
		{"database not found", fmt.Errorf("database not found"), true},
		{"connection refused", fmt.Errorf("dial tcp: connection refused"), true},
		{"circuit breaker", fmt.Errorf("Dolt circuit breaker is open: server appears down"), true},
		{"server appears down", fmt.Errorf("server appears down"), true},
		{"server down", fmt.Errorf("server down"), true},
		{"server not running", fmt.Errorf("Dolt server is not running"), true},
		{"server may not be running", fmt.Errorf("Dolt server unreachable at 127.0.0.1:3307: dial tcp: i/o timeout\n\nThe Dolt server may not be running."), true},
		{"configure custom types", fmt.Errorf("configure custom types in /path: exit 1"), true},
		{"identity mismatch", fmt.Errorf("identity mismatch: local project_id != database project_id"), true},
		{"Unknown database", fmt.Errorf("Unknown database 'gastown'"), true},
		{"generic error", fmt.Errorf("something else failed"), false},
		{"wrapped not initialized", fmt.Errorf("bd create failed: %w", fmt.Errorf("database not initialized")), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isDoltConfigError(tt.err); got != tt.want {
				t.Errorf("isDoltConfigError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestIsDoltOptimisticLockError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil error", nil, false},
		{"optimistic lock", fmt.Errorf("optimistic lock failed"), true},
		{"serialization failure", fmt.Errorf("serialization failure"), true},
		{"lock wait timeout", fmt.Errorf("lock wait timeout exceeded"), true},
		{"try restarting transaction", fmt.Errorf("try restarting transaction"), true},
		{"database is read only", fmt.Errorf("database is read only"), true},
		{"cannot update manifest", fmt.Errorf("cannot update manifest"), true},
		{"config error", fmt.Errorf("not initialized"), false},
		{"generic error", fmt.Errorf("something else"), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isDoltOptimisticLockError(tt.err); got != tt.want {
				t.Errorf("isDoltOptimisticLockError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestIsCurrentHookedIssueForAssignee(t *testing.T) {
	assignee := "testrig/polecats/toast"

	tests := []struct {
		name  string
		issue *beads.Issue
		want  bool
	}{
		{
			name: "nil issue",
			want: false,
		},
		{
			name: "hooked and matching assignee",
			issue: &beads.Issue{
				Status:   beads.StatusHooked,
				Assignee: assignee,
			},
			want: true,
		},
		{
			name: "hooked but different assignee",
			issue: &beads.Issue{
				Status:   beads.StatusHooked,
				Assignee: "testrig/polecats/nux",
			},
			want: false,
		},
		{
			name: "matching assignee but open status",
			issue: &beads.Issue{
				Status:   "open",
				Assignee: assignee,
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isCurrentHookedIssueForAssignee(tt.issue, assignee); got != tt.want {
				t.Fatalf("isCurrentHookedIssueForAssignee() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuildBranchName(t *testing.T) {
	tmpDir := t.TempDir()

	// Initialize a git repo for config access
	gitCmd := exec.Command("git", "init")
	gitCmd.Dir = tmpDir
	if err := gitCmd.Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}

	// Set git user.name for testing
	configCmd := exec.Command("git", "config", "user.name", "testuser")
	configCmd.Dir = tmpDir
	if err := configCmd.Run(); err != nil {
		t.Fatalf("git config: %v", err)
	}

	tests := []struct {
		name     string
		template string
		issue    string
		want     string
	}{
		{
			name:     "default_with_issue",
			template: "", // Empty template = default behavior
			issue:    "gt-123",
			want:     "polecat/alpha/gt-123@", // timestamp suffix varies
		},
		{
			name:     "default_without_issue",
			template: "",
			issue:    "",
			want:     "polecat/alpha-", // timestamp suffix varies
		},
		{
			name:     "custom_template_user_year_month",
			template: "{user}/{year}/{month}/fix",
			issue:    "",
			want:     "testuser/", // year/month will vary
		},
		{
			name:     "custom_template_with_name",
			template: "feature/{name}",
			issue:    "",
			want:     "feature/alpha",
		},
		{
			name:     "custom_template_with_issue",
			template: "work/{issue}",
			issue:    "gt-456",
			want:     "work/456",
		},
		{
			name:     "custom_template_with_timestamp",
			template: "feature/{name}-{timestamp}",
			issue:    "",
			want:     "feature/alpha-", // timestamp suffix varies
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create rig with test template
			r := &rig.Rig{
				Name: "test-rig",
				Path: tmpDir,
			}

			// Override system defaults for this test if template is set
			if tt.template != "" {
				origDefault := rig.SystemDefaults["polecat_branch_template"]
				rig.SystemDefaults["polecat_branch_template"] = tt.template
				defer func() {
					rig.SystemDefaults["polecat_branch_template"] = origDefault
				}()
			}

			g := git.NewGit(tmpDir)
			m := NewManager(r, g, nil)

			got := m.buildBranchName("alpha", tt.issue)

			// For default templates, just check prefix since timestamp varies
			if tt.template == "" {
				if !strings.HasPrefix(got, tt.want) {
					t.Errorf("buildBranchName() = %q, want prefix %q", got, tt.want)
				}
			} else {
				// For custom templates with time-varying fields, check prefix
				if strings.Contains(tt.template, "{year}") || strings.Contains(tt.template, "{month}") || strings.Contains(tt.template, "{timestamp}") {
					if !strings.HasPrefix(got, tt.want) {
						t.Errorf("buildBranchName() = %q, want prefix %q", got, tt.want)
					}
				} else {
					if got != tt.want {
						t.Errorf("buildBranchName() = %q, want %q", got, tt.want)
					}
				}
			}
		})
	}
}

func TestAddWithOptions_NoPrimeMDCreatedLocally(t *testing.T) {
	// This test verifies that ProvisionPrimeMDForWorktree does NOT create
	// a local .beads/PRIME.md in the worktree when there's no tracked one.
	//
	// Bug: If redirect setup fails or ProvisionPrimeMDForWorktree doesn't
	// follow redirects correctly, it may create PRIME.md locally instead
	// of at the rig-level beads location.

	root := t.TempDir()

	// Create mayor/rig directory structure
	mayorRig := filepath.Join(root, "mayor", "rig")
	if err := os.MkdirAll(mayorRig, 0755); err != nil {
		t.Fatalf("mkdir mayor/rig: %v", err)
	}

	// Create rig-level .beads directory
	rigBeads := filepath.Join(root, ".beads")
	if err := os.MkdirAll(rigBeads, 0755); err != nil {
		t.Fatalf("mkdir rig .beads: %v", err)
	}

	// Create redirect at rig level pointing to mayor/rig/.beads
	mayorBeads := filepath.Join(mayorRig, ".beads")
	if err := os.MkdirAll(mayorBeads, 0755); err != nil {
		t.Fatalf("mkdir mayor/rig/.beads: %v", err)
	}
	rigRedirect := filepath.Join(rigBeads, "redirect")
	if err := os.WriteFile(rigRedirect, []byte("mayor/rig/.beads\n"), 0644); err != nil {
		t.Fatalf("write rig redirect: %v", err)
	}

	// Initialize beads database so agent bead creation works.
	// Use real bd if available; fall back to a mock for environments (like
	// Windows CI) where bd is not installed.
	if _, err := exec.LookPath("bd"); err == nil {
		testutil.RequireDoltContainer(t)
		port, _ := strconv.Atoi(testutil.DoltContainerPort())
		bd := beads.NewIsolatedWithPort(mayorRig, port)
		if err := bd.Init("gt"); err != nil {
			t.Fatalf("bd init: %v", err)
		}
	} else {
		installMockBd(t)
		// Write the custom-types sentinel so EnsureCustomTypes is a no-op.
		_ = os.WriteFile(filepath.Join(mayorBeads, ".gt-types-configured"), []byte("v1\n"), 0644)
	}

	// Initialize git repo in mayor/rig WITHOUT any .beads/PRIME.md
	cmd := exec.Command("git", "init")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	// Create a dummy file and commit (NO .beads/PRIME.md)
	dummyPath := filepath.Join(mayorRig, "README.md")
	if err := os.WriteFile(dummyPath, []byte("# Test\n"), 0644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	mayorGit := git.NewGit(mayorRig)
	if err := mayorGit.Add("README.md"); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if err := mayorGit.Commit("Initial commit without PRIME.md"); err != nil {
		t.Fatalf("git commit: %v", err)
	}

	// AddWithOptions needs origin/main to exist. Add self as origin and create tracking ref.
	cmd = exec.Command("git", "remote", "add", "origin", mayorRig)
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}
	// When using a local directory as remote, fetch doesn't create tracking branches.
	// Create origin/main manually since AddWithOptions expects origin/main by default.
	cmd = exec.Command("git", "update-ref", "refs/remotes/origin/main", "HEAD")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git update-ref: %v\n%s", err, out)
	}

	// Create rig pointing to root
	r := &rig.Rig{
		Name: "rig",
		Path: root,
	}
	m := NewManager(r, git.NewGit(root), nil)

	// Create polecat
	polecat, err := m.AddWithOptions("TestNoLocal", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}

	// BUG CHECK: The worktree should NOT have a local .beads/PRIME.md
	// ProvisionPrimeMDForWorktree should follow redirect to mayor/rig/.beads
	worktreePrimeMD := filepath.Join(polecat.ClonePath, ".beads", "PRIME.md")
	if _, err := os.Stat(worktreePrimeMD); err == nil {
		t.Errorf("PRIME.md should NOT exist in worktree .beads/ (should be at rig level via redirect): %s", worktreePrimeMD)
	}

	// Verify the redirect file exists
	worktreeRedirect := filepath.Join(polecat.ClonePath, ".beads", "redirect")
	if _, err := os.Stat(worktreeRedirect); os.IsNotExist(err) {
		t.Errorf("redirect file should exist at: %s", worktreeRedirect)
	}

	// Verify PRIME.md was created at mayor/rig/.beads/ (where redirect points)
	mayorPrimeMD := filepath.Join(mayorBeads, "PRIME.md")
	if _, err := os.Stat(mayorPrimeMD); os.IsNotExist(err) {
		t.Errorf("PRIME.md should exist at mayor/rig/.beads/: %s", mayorPrimeMD)
	}
}

func TestAddWithOptions_UsesCanonicalOriginDefaultBranch(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)

	mayorGit := git.NewGit(mayorRig)
	baseSHA, err := mayorGit.Rev("origin/main")
	if err != nil {
		t.Fatalf("resolve origin/main: %v", err)
	}
	staleSHA := createStalePolecatCommit(t, mayorRig, "main", "polecat/stale-source")

	polecat, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}

	worktreeGit := git.NewGit(polecat.ClonePath)
	staleAncestor, err := worktreeGit.IsAncestor(staleSHA, polecat.Branch)
	if err != nil {
		t.Fatalf("check stale ancestry: %v", err)
	}
	if staleAncestor {
		t.Fatalf("new polecat branch %q unexpectedly includes stale local commit %s", polecat.Branch, staleSHA)
	}

	baseAncestor, err := worktreeGit.IsAncestor(baseSHA, polecat.Branch)
	if err != nil {
		t.Fatalf("check canonical ancestry: %v", err)
	}
	if !baseAncestor {
		t.Fatalf("new polecat branch %q should descend from origin/main commit %s", polecat.Branch, baseSHA)
	}
}

func TestAllocateAndAdd_RunsWispSetupCommand(t *testing.T) {
	mgr, _ := setupCanonicalBranchManagerTest(t)
	writeWispSetupCommand(t, mgr, setupCommandWriteMarker("setup-marker"))

	_, polecat, err := mgr.AllocateAndAdd(AddOptions{})
	if err != nil {
		t.Fatalf("AllocateAndAdd: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(polecat.ClonePath, "setup-marker"))
	if err != nil {
		t.Fatalf("setup command marker was not created: %v", err)
	}
	if got := strings.TrimSpace(string(data)); got != "setup" {
		t.Fatalf("setup marker = %q, want setup", got)
	}
}

func TestAddWithOptions_SetupCommandFailureRollsBack(t *testing.T) {
	mgr, _ := setupCanonicalBranchManagerTest(t)
	writeWispSetupCommand(t, mgr, setupCommandFail())

	_, err := mgr.AddWithOptions("toast", AddOptions{})
	if err == nil {
		t.Fatal("AddWithOptions should fail when setup_command fails")
	}
	if !strings.Contains(err.Error(), "setup_command failed") {
		t.Fatalf("error = %q, want setup_command failure", err.Error())
	}

	polecatDir := filepath.Join(mgr.rig.Path, "polecats", "toast")
	if _, statErr := os.Stat(polecatDir); !os.IsNotExist(statErr) {
		t.Fatalf("polecat dir %s still exists after setup_command rollback", polecatDir)
	}
}

func TestReuseIdlePolecat_RunsSetupCommand(t *testing.T) {
	mgr, _ := setupCanonicalBranchManagerTest(t)

	polecat, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	_ = git.NewGit(polecat.ClonePath).CleanForce()
	writeWispSetupCommand(t, mgr, setupCommandWriteMarker("reuse-setup-marker"))

	reused, err := mgr.ReuseIdlePolecat("toast", AddOptions{HookBead: "gt-next"})
	if err != nil {
		t.Fatalf("ReuseIdlePolecat: %v", err)
	}
	if reused.ClonePath != polecat.ClonePath {
		t.Fatalf("reused clone path = %q, want %q", reused.ClonePath, polecat.ClonePath)
	}

	data, err := os.ReadFile(filepath.Join(reused.ClonePath, "reuse-setup-marker"))
	if err != nil {
		t.Fatalf("reuse setup command marker was not created: %v", err)
	}
	if got := strings.TrimSpace(string(data)); got != "setup" {
		t.Fatalf("reuse setup marker = %q, want setup", got)
	}
}

func TestReuseIdlePolecat_SetupCommandFailureCleansWorktree(t *testing.T) {
	mgr, _ := setupCanonicalBranchManagerTest(t)

	polecat, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	_ = git.NewGit(polecat.ClonePath).CleanForce()
	writeWispSetupCommand(t, mgr, setupCommandWriteMarkerAndFail("dirty-setup-marker"))

	_, err = mgr.ReuseIdlePolecat("toast", AddOptions{HookBead: "gt-next"})
	if err == nil {
		t.Fatal("ReuseIdlePolecat should fail when setup_command fails")
	}
	if !strings.Contains(err.Error(), "setup_command failed") {
		t.Fatalf("error = %q, want setup_command failure", err.Error())
	}

	dirtyPath := filepath.Join(mgr.clonePath("toast"), "dirty-setup-marker")
	if _, statErr := os.Stat(dirtyPath); !os.IsNotExist(statErr) {
		t.Fatalf("dirty setup marker %s still exists after setup_command cleanup", dirtyPath)
	}
}

// TestReuseIdlePolecat_ResumeBranchHardSyncsAwayStaleContent pins gt-94p1
// requirement 2: re-slinging onto a reused worktree must hard-sync to the
// remote head of the target branch, never starting from whatever content
// the worktree's PREVIOUS assignment left behind — even content that was
// itself fully committed and pushed as part of main, just not part of the
// branch this polecat is about to resume. This is the mechanism behind the
// graphql-api #166 incident (gt-2stz): a reused directory's stale pre-fix
// content got auto-committed and pushed, exactly reverting a P0 fix.
func TestReuseIdlePolecat_ResumeBranchHardSyncsAwayStaleContent(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)
	mayorGit := git.NewGit(mayorRig)

	// The point main was at when the polecat pool/rig was set up — the
	// target "PR branch" below forks from here, BEFORE old-content.txt
	// exists, so old-content.txt is genuinely foreign to it.
	preOldContentSHA, err := mayorGit.Rev("HEAD")
	if err != nil {
		t.Fatalf("resolve pre-old-content HEAD: %v", err)
	}

	// Advance main with content unrelated to the branch under test — this
	// stands in for "whatever a previous, unrelated bead merged," which a
	// polecat cloned from main afterward would legitimately start with.
	if err := os.WriteFile(filepath.Join(mayorRig, "old-content.txt"), []byte("from a previous bead\n"), 0644); err != nil {
		t.Fatalf("write old-content.txt: %v", err)
	}
	if err := mayorGit.Add("old-content.txt"); err != nil {
		t.Fatalf("git add old-content.txt: %v", err)
	}
	if err := mayorGit.Commit("merge previous bead's work"); err != nil {
		t.Fatalf("git commit old-content.txt: %v", err)
	}
	cmd := exec.Command("git", "update-ref", "refs/remotes/origin/main", "HEAD")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("update-ref origin/main: %v\n%s", err, out)
	}

	// A fresh idle polecat, cloned from the now-advanced main: perfectly
	// clean and reusable, but its worktree legitimately contains
	// old-content.txt — content that has nothing to do with the branch
	// it's about to be re-slung onto.
	polecat, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	_ = git.NewGit(polecat.ClonePath).CleanForce()
	oldContentPath := filepath.Join(polecat.ClonePath, "old-content.txt")
	if _, statErr := os.Stat(oldContentPath); statErr != nil {
		t.Fatalf("expected the freshly cloned polecat to already carry old-content.txt from main: %v", statErr)
	}

	// The target "PR branch" on origin, forked from BEFORE old-content.txt
	// existed, with its own real content — mimicking gh#3602's resume flow.
	prBranch := "polecat/example/gt-166@fedcba"
	prCommit := createStalePolecatCommit(t, mayorRig, preOldContentSHA, prBranch)
	cmd = exec.Command("git", "update-ref", "refs/remotes/origin/"+prBranch, "HEAD")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("update-ref origin/%s: %v\n%s", prBranch, err, out)
	}
	// mayorRig and the polecat worktree are linked worktrees of the same
	// repo — leaving mayorRig checked out on prBranch would make
	// ReuseIdlePolecat's plain `git checkout -B` below refuse it as
	// "already used by worktree". Only the commit + remote-tracking ref
	// are needed from createStalePolecatCommit, so hand mayorRig back.
	if err := mayorGit.Checkout("main"); err != nil {
		t.Fatalf("checkout mayorRig back to main: %v", err)
	}

	reused, err := mgr.ReuseIdlePolecat("toast", AddOptions{ResumeBranch: prBranch, HookBead: "gt-166"})
	if err != nil {
		t.Fatalf("ReuseIdlePolecat: %v", err)
	}
	if reused.Branch != prBranch {
		t.Fatalf("reused.Branch = %q, want %q", reused.Branch, prBranch)
	}

	worktreeGit := git.NewGit(reused.ClonePath)
	current, err := worktreeGit.CurrentBranch()
	if err != nil {
		t.Fatalf("CurrentBranch: %v", err)
	}
	if current != prBranch {
		t.Fatalf("worktree HEAD on branch %q, want %q", current, prBranch)
	}

	reachable, err := worktreeGit.IsAncestor(prCommit, "HEAD")
	if err != nil {
		t.Fatalf("IsAncestor: %v", err)
	}
	if !reachable {
		t.Fatalf("target branch's commit %s must be reachable from HEAD after reuse", prCommit)
	}

	if _, statErr := os.Stat(oldContentPath); !os.IsNotExist(statErr) {
		t.Fatal("old-content.txt (foreign to the target branch) survived reuse — worktree was not hard-synced to the remote head (gt-94p1 requirement 2)")
	}

	// Note: the worktree is deliberately NOT asserted fully clean here —
	// ReuseIdlePolecat intentionally re-provisions an untracked CLAUDE.md
	// overlay after the hard reset (see its own comment), so an untracked
	// CLAUDE.md is expected scaffolding, not stale content.
}

// TestRemoveWithOptions_PreservesDirtyWorkLocallyWithoutMovingBranchOrPushing
// pins gt-94p1: the pre-removal preserve records the work in a LOCAL ref that
// outlives the worktree, never advances the polecat's branch, and pushes
// nothing.
func TestRemoveWithOptions_PreservesDirtyWorkLocallyWithoutMovingBranchOrPushing(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)

	polecat, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	wtGit := git.NewGit(polecat.ClonePath)
	headBefore, err := wtGit.Rev("HEAD")
	if err != nil {
		t.Fatalf("Rev HEAD: %v", err)
	}
	if err := os.WriteFile(filepath.Join(polecat.ClonePath, "README.md"), []byte("# Test\nunsaved polecat work\n"), 0644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}

	if err := mgr.RemoveWithOptions("toast", true, false, false); err != nil {
		t.Fatalf("RemoveWithOptions: %v", err)
	}

	// The worktree is gone, but the snapshot ref survives in the shared repo
	// (mayorRig is that repo in this fixture) and holds the dirty content.
	ref := git.LocalPreservationRefName(polecat.Branch)
	out, err := exec.Command("git", "-C", mayorRig, "show", ref+":README.md").Output()
	if err != nil || string(out) != "# Test\nunsaved polecat work\n" {
		t.Fatalf("local preserve ref %s does not hold the dirty content after removal: %q (err %v)", ref, out, err)
	}
	subj, err := exec.Command("git", "-C", mayorRig, "log", "-1", "--format=%s", ref).Output()
	if err != nil || !strings.Contains(string(subj), checkpoint.WIPCommitPrefix) {
		t.Fatalf("preservation commit subject %q lacks the WIP prefix %q (err %v)", subj, checkpoint.WIPCommitPrefix, err)
	}

	// Nothing was pushed: origin is mayorRig itself, so no remote-style preserve ref.
	if refs, _ := exec.Command("git", "-C", mayorRig, "for-each-ref", "refs/heads/polecat/preserve-*").Output(); len(strings.TrimSpace(string(refs))) != 0 {
		t.Fatalf("a preserve ref was pushed: %s", refs)
	}
	branchTip, err := exec.Command("git", "-C", mayorRig, "rev-parse", "refs/heads/"+polecat.Branch).Output()
	if err == nil && strings.TrimSpace(string(branchTip)) != headBefore {
		t.Fatalf("polecat branch %s moved to %s, want it left at %s", polecat.Branch, strings.TrimSpace(string(branchTip)), headBefore)
	}
}

// TestRemoveWithOptions_ForceRemovalKeepsCommitsOfACleanDetachedWorktree pins
// that a clean detached worktree's local commit (reachable from no branch)
// survives a forced removal via a local preserve ref.
func TestRemoveWithOptions_ForceRemovalKeepsCommitsOfACleanDetachedWorktree(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)

	polecat, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	wtGit := git.NewGit(polecat.ClonePath)
	if err := wtGit.CheckoutDetach("HEAD"); err != nil {
		t.Fatalf("detach: %v", err)
	}
	if err := os.WriteFile(filepath.Join(polecat.ClonePath, "local.txt"), []byte("local work\n"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := wtGit.Add("local.txt"); err != nil {
		t.Fatalf("add: %v", err)
	}
	if err := wtGit.Commit("local commit on a detached HEAD"); err != nil {
		t.Fatalf("commit: %v", err)
	}
	commit, err := wtGit.Rev("HEAD")
	if err != nil {
		t.Fatalf("Rev HEAD: %v", err)
	}

	if err := mgr.RemoveWithOptions("toast", true, false, false); err != nil {
		t.Fatalf("RemoveWithOptions: %v", err)
	}

	refs, err := exec.Command("git", "-C", mayorRig, "for-each-ref", "--contains", commit, "--format=%(refname)", "refs/gt/preserve/").Output()
	if err != nil || strings.TrimSpace(string(refs)) == "" {
		t.Fatalf("commit %s is not reachable from any refs/gt/preserve ref after forced removal (err %v)", commit, err)
	}
}

// unverifiedMsg is a commit message carrying the trailer that marks a commit as
// made with hooks bypassed, which the unverified-commit guard refuses to publish.
func unverifiedMsg(file string) string {
	return "polecat work " + file + "\n\nGastown-Unverified: pre-commit hook failed"
}

// TestRemoveWithOptions_RefusedPreRemovalPushKeepsWorktree: when the
// pre-removal push is refused (a genuinely unverified commit) and the branch
// has unpushed commits, removal fails, the worktree and commit survive, and the
// error names the recovery details. force is set: it waives the routine
// checks, not the unpushed-work gate.
func TestRemoveWithOptions_RefusedPreRemovalPushKeepsWorktree(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)
	bare := useBareOrigin(t, mayorRig)

	polecat, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	sha := commitInWorktree(t, polecat.ClonePath, "unverified.txt", unverifiedMsg("unverified.txt"))

	err = mgr.RemoveWithOptions("toast", true, false, false)
	if err == nil {
		t.Fatal("RemoveWithOptions succeeded; want a refusal while an unverified commit is unpushed")
	}
	var unpublished *WorkAtRiskError
	if !errors.As(err, &unpublished) || !errors.Is(err, ErrUnpublishedWork) {
		t.Fatalf("error = %v, want *WorkAtRiskError wrapping ErrUnpublishedWork", err)
	}
	if unpublished.Unpushed != 1 {
		t.Errorf("Unpushed = %d, want 1", unpublished.Unpushed)
	}
	for _, want := range []string{polecat.Branch, polecat.ClonePath, "1 unpushed", "hooks bypassed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if _, statErr := os.Stat(polecat.ClonePath); statErr != nil {
		t.Fatalf("worktree was removed despite the refused push: %v", statErr)
	}
	if got, revErr := git.NewGit(polecat.ClonePath).Rev("HEAD"); revErr != nil || got != sha {
		t.Fatalf("worktree HEAD = %q (err %v), want the unpushed commit %s", got, revErr, sha)
	}
	if !mgr.exists("toast") {
		t.Fatal("polecat no longer exists after a refused removal")
	}
	if out, _ := exec.Command("git", "-C", bare, "branch", "--list", polecat.Branch).Output(); strings.TrimSpace(string(out)) != "" {
		t.Fatalf("the refused commit reached origin: %s", out)
	}
}

// TestRemoveWithOptions_PushFailureKeepsWorktree: the push itself failing with
// unpushed commits must also abort rather than warn and delete.
func TestRemoveWithOptions_PushFailureKeepsWorktree(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)
	useBareOrigin(t, mayorRig)

	polecat, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	commitInWorktree(t, polecat.ClonePath, "work.txt", "polecat work work.txt")
	if out, err := exec.Command("git", "-C", mayorRig, "config", "remote.origin.pushurl", filepath.Join(t.TempDir(), "missing.git")).CombinedOutput(); err != nil {
		t.Fatalf("git config pushurl: %v\n%s", err, out)
	}

	err = mgr.RemoveWithOptions("toast", true, false, false)
	if !errors.Is(err, ErrUnpublishedWork) {
		t.Fatalf("error = %v, want ErrUnpublishedWork", err)
	}
	if _, statErr := os.Stat(polecat.ClonePath); statErr != nil {
		t.Fatalf("worktree was removed despite the failed push: %v", statErr)
	}
}

// TestRemoveWithOptions_UnknownPushedStateFailsClosed: when whether the branch
// is pushed cannot be established at all (no comparison ref resolves), removal
// must refuse with an unknown count rather than assume nothing is at risk.
func TestRemoveWithOptions_UnknownPushedStateFailsClosed(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)
	useBareOrigin(t, mayorRig)

	polecat, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	commitInWorktree(t, polecat.ClonePath, "work.txt", "polecat work work.txt")
	// Without any origin ref both the guards and the pushed-state check error.
	if out, err := exec.Command("git", "-C", mayorRig, "update-ref", "-d", "refs/remotes/origin/main").CombinedOutput(); err != nil {
		t.Fatalf("delete origin/main: %v\n%s", err, out)
	}

	err = mgr.RemoveWithOptions("toast", true, false, false)
	var unpublished *WorkAtRiskError
	if !errors.As(err, &unpublished) {
		t.Fatalf("error = %v, want *WorkAtRiskError", err)
	}
	if unpublished.Unpushed != -1 {
		t.Errorf("Unpushed = %d, want -1 (unknown)", unpublished.Unpushed)
	}
	if !strings.Contains(err.Error(), "an unknown number of") {
		t.Errorf("error should say the count is unknown: %v", err)
	}
	if _, statErr := os.Stat(polecat.ClonePath); statErr != nil {
		t.Fatalf("worktree was removed although its pushed state is unknown: %v", statErr)
	}
}

// TestRemoveWithOptions_RefusedButAlreadyPushedContinues: a guard refusing to
// push is harmless when the commits are already on origin.
func TestRemoveWithOptions_RefusedButAlreadyPushedContinues(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)
	useBareOrigin(t, mayorRig)

	polecat, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	commitInWorktree(t, polecat.ClonePath, "unverified.txt", unverifiedMsg("unverified.txt"))
	if out, err := exec.Command("git", "-C", polecat.ClonePath, "push", "origin", polecat.Branch).CombinedOutput(); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}

	if err := mgr.RemoveWithOptions("toast", true, false, false); err != nil {
		t.Fatalf("RemoveWithOptions: %v (everything is on origin, nothing is at risk)", err)
	}
	if _, statErr := os.Stat(polecat.ClonePath); !os.IsNotExist(statErr) {
		t.Fatalf("worktree still exists (stat err %v)", statErr)
	}
}

// TestRemoveWithOptions_DetachedHeadWithoutPreserveRefIsRefused: a detached
// HEAD is only safe to drop when a ref holds its commits. If the auto-preserve
// step could not pin one, removal must refuse instead of trusting it ran.
func TestRemoveWithOptions_DetachedHeadWithoutPreserveRefIsRefused(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)
	useBareOrigin(t, mayorRig)

	polecat, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	wtGit := git.NewGit(polecat.ClonePath)
	if err := wtGit.CheckoutDetach("HEAD"); err != nil {
		t.Fatalf("detach: %v", err)
	}
	commit := commitInWorktree(t, polecat.ClonePath, "local.txt", "polecat work local.txt")
	// A ref nested under the name the preserve step wants makes its update-ref
	// fail (directory/file conflict), so no preserve ref can be created.
	blocker := git.LocalPreservationRefName("detached-toast-"+commit[:8]) + "/blocker"
	if out, err := exec.Command("git", "-C", mayorRig, "update-ref", blocker, commit).CombinedOutput(); err != nil {
		t.Fatalf("create blocking ref %s: %v\n%s", blocker, err, out)
	}
	// The blocker itself holds the commit; delete it from consideration by
	// pointing it at an unrelated commit so only the preserve ref could.
	base, err := exec.Command("git", "-C", mayorRig, "rev-parse", "refs/remotes/origin/main").Output()
	if err != nil {
		t.Fatalf("rev-parse origin/main: %v", err)
	}
	if out, err := exec.Command("git", "-C", mayorRig, "update-ref", blocker, strings.TrimSpace(string(base))).CombinedOutput(); err != nil {
		t.Fatalf("repoint blocking ref: %v\n%s", err, out)
	}

	err = mgr.RemoveWithOptions("toast", true, false, false)
	if !errors.Is(err, ErrUnpublishedWork) {
		t.Fatalf("error = %v, want ErrUnpublishedWork", err)
	}
	if _, statErr := os.Stat(polecat.ClonePath); statErr != nil {
		t.Fatalf("detached worktree was removed with its commit held by no ref: %v", statErr)
	}
	if got, _ := wtGit.Rev("HEAD"); got != commit {
		t.Fatalf("HEAD = %s, want %s", got, commit)
	}
}

// TestRemoveWithOptions_DetachedHeadHeldOnlyByPolecatBranchIsRefused: the
// polecat's own refs/heads/polecat/* branch is force-deleted by gt polecat gc
// and the sling rollback, so it must not count as a durable holder of a
// detached HEAD's unpushed (here hooks-bypassed) commits.
func TestRemoveWithOptions_DetachedHeadHeldOnlyByPolecatBranchIsRefused(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)
	useBareOrigin(t, mayorRig)

	polecat, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	commit := commitInWorktree(t, polecat.ClonePath, "unverified.txt", unverifiedMsg("unverified.txt"))
	wtGit := git.NewGit(polecat.ClonePath)
	if err := wtGit.CheckoutDetach("HEAD"); err != nil {
		t.Fatalf("detach: %v", err)
	}

	err = mgr.RemoveWithOptions("toast", true, false, false)
	if !errors.Is(err, ErrUnpublishedWork) {
		t.Fatalf("error = %v, want ErrUnpublishedWork: only the polecat's own branch holds the commit", err)
	}
	if _, statErr := os.Stat(polecat.ClonePath); statErr != nil {
		t.Fatalf("worktree was removed although only a gc-deletable branch holds %s: %v", commit, statErr)
	}
}

// TestWorkAtRiskError_RecoveryHint pins that the hint works for a branch
// that was never pushed and never interpolates the polecat-controlled branch
// name into a command unquoted.
func TestWorkAtRiskError_RecoveryHint(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)
	useBareOrigin(t, mayorRig)
	polecat, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	commitInWorktree(t, polecat.ClonePath, "unverified.txt", unverifiedMsg("unverified.txt"))

	err = mgr.RemoveWithOptions("toast", true, false, false)
	var unpublished *WorkAtRiskError
	if !errors.As(err, &unpublished) {
		t.Fatalf("error = %v, want *WorkAtRiskError", err)
	}
	if strings.Contains(err.Error(), "--nuclear") {
		t.Errorf("hint names a flag the remove command does not have: %v", err)
	}
	// Nuke no longer pushes the branch before deleting it: it runs the same gate
	// and refuses these commits, so the only discard is its explicit flag.
	if strings.Contains(err.Error(), "nuclear removal") || !strings.Contains(err.Error(), "gt polecat nuke refuses these commits too; the only way to delete them on purpose is its --discard-unpushed flag") {
		t.Errorf("hint must say gt polecat nuke refuses too and name --discard-unpushed, not recommend nuclear removal: %v", err)
	}
	out, runErr := exec.Command("sh", "-c", unpublished.RecoveryCommand()).CombinedOutput()
	if runErr != nil || !strings.Contains(string(out), "polecat work unverified.txt") {
		t.Fatalf("recovery command %q must list the unpushed commit on a never-pushed branch: %v\n%s", unpublished.RecoveryCommand(), runErr, out)
	}

	evil := &WorkAtRiskError{Polecat: "p", Branch: "polecat/x;touch${IFS}pwned", ClonePath: "/tmp/it's", Unpushed: 1, Reason: "r"}
	cmd := evil.RecoveryCommand()
	if !strings.Contains(cmd, `'polecat/x;touch${IFS}pwned'`) || !strings.Contains(cmd, `'/tmp/it'\''s'`) {
		t.Errorf("branch and path must be single-quoted in %q", cmd)
	}
}

// TestWorkAtRiskError_ForceWording pins that the text an operator sees agrees
// with what --force actually does: it never implies --force deletes known
// unpushed commits, and it does not deny --force where --force is the way past
// an unchecked branch (the Reason names it).
func TestWorkAtRiskError_ForceWording(t *testing.T) {
	known := &WorkAtRiskError{Polecat: "p", Branch: "polecat/x", ClonePath: "/tmp/p", Unpushed: 2, Reason: "r"}
	msg := known.Error()
	if !strings.Contains(msg, "--force does not bypass this") || !strings.Contains(msg, "--discard-unpushed") {
		t.Errorf("known unpushed commits: Error() must say --force does not bypass and name --discard-unpushed: %v", msg)
	}

	unchecked := &WorkAtRiskError{Polecat: "p", Branch: "(unknown)", ClonePath: "/tmp/p", Unpushed: -1,
		Reason: "worktree is missing and its branch could not be checked: boom; pass --force to remove it anyway", ForceBypasses: true}
	msg = unchecked.Error()
	if strings.Contains(msg, "does not bypass") || strings.Contains(msg, "the only way to delete") {
		t.Errorf("unchecked branch: Error() contradicts the Reason's --force advice: %v", msg)
	}
	if !strings.Contains(msg, "gt polecat remove --force") {
		t.Errorf("unchecked branch: Error() must name gt polecat remove --force: %v", msg)
	}
	if strings.Contains(msg, "--discard-unpushed") {
		t.Errorf("unchecked branch: Error() must not offer --discard-unpushed, which gt polecat remove lacks: %v", msg)
	}
}

// TestRemoveWithOptions_PushedBranchIsRemoved: with everything on origin the
// removal proceeds as before, both when the branch was already pushed and when
// the pre-removal push is what publishes it.
func TestRemoveWithOptions_PushedBranchIsRemoved(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prePush bool
	}{
		{"already pushed", true},
		{"pushed by the pre-removal push", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, mayorRig := setupCanonicalBranchManagerTest(t)
			bare := useBareOrigin(t, mayorRig)
			polecat, err := mgr.AddWithOptions("toast", AddOptions{})
			if err != nil {
				t.Fatalf("AddWithOptions: %v", err)
			}
			sha := commitInWorktree(t, polecat.ClonePath, "work.txt", "polecat work work.txt")
			if tc.prePush {
				if out, err := exec.Command("git", "-C", polecat.ClonePath, "push", "origin", polecat.Branch).CombinedOutput(); err != nil {
					t.Fatalf("push: %v\n%s", err, out)
				}
			}

			if err := mgr.RemoveWithOptions("toast", true, false, false); err != nil {
				t.Fatalf("RemoveWithOptions: %v", err)
			}
			if _, statErr := os.Stat(polecat.ClonePath); !os.IsNotExist(statErr) {
				t.Fatalf("worktree still exists after a fully pushed removal (stat err %v)", statErr)
			}
			tip, err := exec.Command("git", "-C", bare, "rev-parse", "refs/heads/"+polecat.Branch).Output()
			if err != nil || strings.TrimSpace(string(tip)) != sha {
				t.Fatalf("origin branch tip = %q (err %v), want %s", tip, err, sha)
			}
		})
	}
}

func writeWispSetupCommand(t *testing.T, mgr *Manager, command string) {
	t.Helper()

	townRoot := filepath.Dir(mgr.rig.Path)
	wispDir := filepath.Join(townRoot, ".beads-wisp", "config")
	if err := os.MkdirAll(wispDir, 0755); err != nil {
		t.Fatalf("mkdir wisp config: %v", err)
	}
	cfg := fmt.Sprintf(`{"rig":"%s","values":{"setup_command":%q},"blocked":[]}`, mgr.rig.Name, command)
	if err := os.WriteFile(filepath.Join(wispDir, mgr.rig.Name+".json"), []byte(cfg), 0644); err != nil {
		t.Fatalf("write wisp config: %v", err)
	}
}

func setupCommandWriteMarker(marker string) string {
	if os.PathSeparator == '\\' {
		return "echo setup> " + marker
	}
	return "printf setup > " + marker
}

func setupCommandFail() string {
	if os.PathSeparator == '\\' {
		return "exit /b 7"
	}
	return "exit 7"
}

func setupCommandWriteMarkerAndFail(marker string) string {
	if os.PathSeparator == '\\' {
		return "echo dirty> " + marker + " & exit /b 7"
	}
	return "printf dirty > " + marker + "; exit 7"
}

func TestReuseIdlePolecat_UsesCanonicalOriginDefaultBranch(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)

	mayorGit := git.NewGit(mayorRig)
	baseSHA, err := mayorGit.Rev("origin/main")
	if err != nil {
		t.Fatalf("resolve origin/main: %v", err)
	}

	polecat, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}

	staleSHA := createStalePolecatCommit(t, polecat.ClonePath, "HEAD", "polecat/toast-stale")

	_, err = mgr.ReuseIdlePolecat("toast", AddOptions{HookBead: "gt-next"})
	if !errors.Is(err, ErrPolecatNeedsRecovery) {
		t.Fatalf("ReuseIdlePolecat error = %v, want ErrPolecatNeedsRecovery", err)
	}
	worktreeGit := git.NewGit(polecat.ClonePath)
	currentSHA, err := worktreeGit.Rev("HEAD")
	if err != nil {
		t.Fatalf("resolve current HEAD: %v", err)
	}
	if currentSHA != staleSHA {
		t.Fatalf("reuse should preserve stale local commit %s, got HEAD %s", staleSHA, currentSHA)
	}
	if baseSHA == "" {
		t.Fatal("base SHA unexpectedly empty")
	}
}

// TestAddWithOptions_ResumeBranch verifies gh#3602: when ResumeBranch is set,
// AddWithOptions checks out the named existing branch instead of creating a
// fresh polecat/<name>/<bead>@<ts> branch. This lets `gt sling --branch/--pr`
// resume work on an existing PR branch without creating duplicates.
func TestAddWithOptions_ResumeBranch(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)

	// Create a "PR branch" on origin with a marker commit, mimicking an existing
	// open PR that a polecat needs to resume.
	prBranch := "polecat/example/gh-1234@abcdef"
	prCommit := createStalePolecatCommit(t, mayorRig, "main", prBranch)

	// Push the branch to the remote-tracking ref so the bare repo can resolve it.
	cmd := exec.Command("git", "update-ref", "refs/remotes/origin/"+prBranch, "HEAD")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("update-ref origin/%s: %v\n%s", prBranch, err, out)
	}

	polecat, err := mgr.AddWithOptions("toast", AddOptions{ResumeBranch: prBranch})
	if err != nil {
		t.Fatalf("AddWithOptions with ResumeBranch: %v", err)
	}

	if polecat.Branch != prBranch {
		t.Fatalf("polecat.Branch = %q, want %q (ResumeBranch should override fresh-branch naming)", polecat.Branch, prBranch)
	}

	worktreeGit := git.NewGit(polecat.ClonePath)
	current, err := worktreeGit.CurrentBranch()
	if err != nil {
		t.Fatalf("CurrentBranch: %v", err)
	}
	if current != prBranch {
		t.Fatalf("worktree HEAD on branch %q, want %q", current, prBranch)
	}

	// The PR commit must be reachable from HEAD — proves we attached to the
	// existing branch rather than starting fresh from main.
	reachable, err := worktreeGit.IsAncestor(prCommit, "HEAD")
	if err != nil {
		t.Fatalf("IsAncestor: %v", err)
	}
	if !reachable {
		t.Fatalf("PR commit %s should be reachable from HEAD on resumed branch", prCommit)
	}
}

func TestAddWithOptions_NoFilesAddedToRepo(t *testing.T) {
	// This test verifies the invariant that polecat creation does NOT add any
	// TRACKED files to the repo's directory structure. The user's code should stay pure.
	//
	// After polecat install, `git status` in the worktree should show no
	// untracked files and no modifications. Settings are installed at the shared
	// polecats/.claude/settings.json directory (outside worktrees), so they
	// never appear in any worktree's git status.

	root := t.TempDir()

	// Create mayor/rig directory structure
	mayorRig := filepath.Join(root, "mayor", "rig")
	if err := os.MkdirAll(mayorRig, 0755); err != nil {
		t.Fatalf("mkdir mayor/rig: %v", err)
	}

	// Create rig-level .beads directory with redirect
	rigBeads := filepath.Join(root, ".beads")
	if err := os.MkdirAll(rigBeads, 0755); err != nil {
		t.Fatalf("mkdir rig .beads: %v", err)
	}
	mayorBeads := filepath.Join(mayorRig, ".beads")
	if err := os.MkdirAll(mayorBeads, 0755); err != nil {
		t.Fatalf("mkdir mayor/rig/.beads: %v", err)
	}
	rigRedirect := filepath.Join(rigBeads, "redirect")
	if err := os.WriteFile(rigRedirect, []byte("mayor/rig/.beads\n"), 0644); err != nil {
		t.Fatalf("write rig redirect: %v", err)
	}

	// Initialize beads database so agent bead creation works.
	// Use real bd if available; fall back to a mock for environments (like
	// Windows CI) where bd is not installed.
	if _, err := exec.LookPath("bd"); err == nil {
		testutil.RequireDoltContainer(t)
		port, _ := strconv.Atoi(testutil.DoltContainerPort())
		bd := beads.NewIsolatedWithPort(mayorRig, port)
		if err := bd.Init("gt"); err != nil {
			t.Fatalf("bd init: %v", err)
		}
	} else {
		installMockBd(t)
		// Write the custom-types sentinel so EnsureCustomTypes is a no-op.
		_ = os.WriteFile(filepath.Join(mayorBeads, ".gt-types-configured"), []byte("v1\n"), 0644)
	}

	// Initialize a CLEAN git repo with known files only
	cmd := exec.Command("git", "init")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	// Create .gitignore with .claude/ and .beads/ (standard practice)
	// .claude/ - Claude Code local state
	// .beads/ - Gas Town local state (redirect file)
	gitignorePath := filepath.Join(mayorRig, ".gitignore")
	if err := os.WriteFile(gitignorePath, []byte(".claude/\n.beads/\n"), 0644); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}

	// Create minimal repo content (NO .beads, NO .claude, NO CLAUDE.md)
	readmePath := filepath.Join(mayorRig, "README.md")
	if err := os.WriteFile(readmePath, []byte("# Clean Repo\n"), 0644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	srcDir := filepath.Join(mayorRig, "src")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	mainPath := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(mainPath, []byte("package main\n"), 0644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	// Commit everything
	mayorGit := git.NewGit(mayorRig)
	if err := mayorGit.Add("."); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if err := mayorGit.Commit("Initial commit - clean repo"); err != nil {
		t.Fatalf("git commit: %v", err)
	}

	// AddWithOptions needs origin/main to exist. Add self as origin and create tracking ref.
	cmd = exec.Command("git", "remote", "add", "origin", mayorRig)
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}
	// When using a local directory as remote, fetch doesn't create tracking branches.
	// Create origin/main manually since AddWithOptions expects origin/main by default.
	cmd = exec.Command("git", "update-ref", "refs/remotes/origin/main", "HEAD")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git update-ref: %v\n%s", err, out)
	}

	// Create AGENTS.md in mayor/rig AFTER git commit (NOT tracked in git)
	// This triggers the fallback copy during polecat install
	agentsMDPath := filepath.Join(mayorRig, "AGENTS.md")
	if err := os.WriteFile(agentsMDPath, []byte("# AGENTS\n\nFallback content.\n"), 0644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}

	// Create rig and polecat manager
	r := &rig.Rig{
		Name: "rig",
		Path: root,
	}
	m := NewManager(r, git.NewGit(root), nil)

	// Create polecat
	polecat, err := m.AddWithOptions("TestClean", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}

	// Run git status in worktree - should show nothing except .beads/ (infrastructure)
	// Settings are at polecats/.claude/settings.json (outside worktree) so won't appear
	cmd = exec.Command("git", "status", "--porcelain")
	cmd.Dir = polecat.ClonePath
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git status: %v\n%s", err, out)
	}

	// Filter out expected infrastructure files
	var unexpected []string
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		// .beads/ is expected - it contains the redirect file for shared beads
		if strings.Contains(line, ".beads") {
			continue
		}
		// CLAUDE.md is expected - provisioned by CreatePolecatCLAUDEmd for gt done instructions
		if strings.Contains(line, "CLAUDE.md") {
			continue
		}
		unexpected = append(unexpected, line)
	}
	if len(unexpected) > 0 {
		t.Errorf("polecat worktree should be clean after install (no files added to repo), but git status shows:\n%s", strings.Join(unexpected, "\n"))
	}
}

func TestAddWithOptions_SettingsInstalledInPolecatsDir(t *testing.T) {
	// This test verifies that polecat creation installs .claude/settings.json
	// in the SHARED polecats/ parent directory (not inside individual worktrees).
	// Claude Code with --settings supports parent directory settings, and placing
	// them at the polecats/ level avoids polluting individual worktree repos.

	root := t.TempDir()

	// Create mayor/rig directory structure
	mayorRig := filepath.Join(root, "mayor", "rig")
	if err := os.MkdirAll(mayorRig, 0755); err != nil {
		t.Fatalf("mkdir mayor/rig: %v", err)
	}

	// Create rig-level .beads directory with redirect
	rigBeads := filepath.Join(root, ".beads")
	if err := os.MkdirAll(rigBeads, 0755); err != nil {
		t.Fatalf("mkdir rig .beads: %v", err)
	}
	mayorBeads := filepath.Join(mayorRig, ".beads")
	if err := os.MkdirAll(mayorBeads, 0755); err != nil {
		t.Fatalf("mkdir mayor/rig/.beads: %v", err)
	}
	rigRedirect := filepath.Join(rigBeads, "redirect")
	if err := os.WriteFile(rigRedirect, []byte("mayor/rig/.beads\n"), 0644); err != nil {
		t.Fatalf("write rig redirect: %v", err)
	}

	// Initialize beads database so agent bead creation works.
	// Use real bd if available; fall back to a mock for environments (like
	// Windows CI) where bd is not installed.
	if _, err := exec.LookPath("bd"); err == nil {
		testutil.RequireDoltContainer(t)
		port, _ := strconv.Atoi(testutil.DoltContainerPort())
		bd := beads.NewIsolatedWithPort(mayorRig, port)
		if err := bd.Init("gt"); err != nil {
			t.Fatalf("bd init: %v", err)
		}
	} else {
		installMockBd(t)
		// Write the custom-types sentinel so EnsureCustomTypes is a no-op.
		_ = os.WriteFile(filepath.Join(mayorBeads, ".gt-types-configured"), []byte("v1\n"), 0644)
	}

	// Initialize a git repo
	cmd := exec.Command("git", "init")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	readmePath := filepath.Join(mayorRig, "README.md")
	if err := os.WriteFile(readmePath, []byte("# Test Repo\n"), 0644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}

	mayorGit := git.NewGit(mayorRig)
	if err := mayorGit.Add("."); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if err := mayorGit.Commit("Initial commit"); err != nil {
		t.Fatalf("git commit: %v", err)
	}

	// AddWithOptions needs origin/main to exist. Add self as origin and create tracking ref.
	cmd = exec.Command("git", "remote", "add", "origin", mayorRig)
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}
	// When using a local directory as remote, fetch doesn't create tracking branches.
	// Create origin/main manually since AddWithOptions expects origin/main by default.
	cmd = exec.Command("git", "update-ref", "refs/remotes/origin/main", "HEAD")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git update-ref: %v\n%s", err, out)
	}

	// Create rig and polecat manager
	r := &rig.Rig{
		Name: "rig",
		Path: root,
	}
	m := NewManager(r, git.NewGit(root), nil)

	// Create polecat
	polecat, err := m.AddWithOptions("TestSettings", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}

	// Verify settings.json exists in the SHARED polecats/ parent directory
	// polecats dir is the parent of polecat.ClonePath's parent (ClonePath = polecats/<name>/<rig>)
	polecatsDir := filepath.Dir(filepath.Dir(polecat.ClonePath))
	settingsPath := filepath.Join(polecatsDir, ".claude", "settings.json")
	if _, err := os.Stat(settingsPath); os.IsNotExist(err) {
		t.Errorf("settings.json should exist at %s (shared polecats dir) for Claude Code to find hooks", settingsPath)
	}

	// Verify settings.json does NOT exist inside the worktree (no longer installed there)
	worktreeSettingsPath := filepath.Join(polecat.ClonePath, ".claude", "settings.json")
	if _, err := os.Stat(worktreeSettingsPath); err == nil {
		t.Errorf("settings.json should NOT exist inside worktree at %s (settings are now in shared polecats dir)", worktreeSettingsPath)
	}
}

// TestOverflowNameSessionFormat verifies that overflow names don't create double-prefix.
// Regression test for the double-prefix bug (tr-testrig-N instead of tr-N).
func TestOverflowNameSessionFormat(t *testing.T) {
	// Register prefix for testrig so PrefixFor("testrig") returns "tr"
	reg := session.NewPrefixRegistry()
	reg.Register("tr", "testrig")
	old := session.DefaultRegistry()
	session.SetDefaultRegistry(reg)
	t.Cleanup(func() { session.SetDefaultRegistry(old) })

	tmpDir := t.TempDir()

	// Create minimal rig
	rigPath := filepath.Join(tmpDir, "testrig")
	if err := os.MkdirAll(rigPath, 0755); err != nil {
		t.Fatal(err)
	}

	r := &rig.Rig{
		Name: "testrig",
		Path: rigPath,
	}

	// Create name pool with small size to trigger overflow quickly
	pool := NewNamePoolWithConfig(rigPath, "testrig", "mad-max", nil, 2)
	mgr := &Manager{
		rig:      r,
		namePool: pool,
	}

	// Allocate all themed names
	_, _ = mgr.namePool.Allocate() // furiosa
	_, _ = mgr.namePool.Allocate() // nux

	// Next allocation should be overflow (just a number)
	overflowName, err := mgr.namePool.Allocate()
	if err != nil {
		t.Fatalf("overflow allocation failed: %v", err)
	}

	// Overflow name should be just "3", not "testrig-3"
	if overflowName != "3" {
		t.Errorf("expected overflow name '3', got %s", overflowName)
	}

	// Create session manager
	sessMgr := NewSessionManager(nil, r)
	sessionName := sessMgr.SessionName(overflowName)

	// Verify session name is tr-3, NOT tr-testrig-3
	expected := "tr-3"
	if sessionName != expected {
		t.Errorf("expected session name %s, got %s (double-prefix bug!)", expected, sessionName)
	}

	// Verify no double-prefix
	if strings.Contains(sessionName, "testrig-testrig") {
		t.Errorf("double-prefix detected in session name: %s", sessionName)
	}
}

// TestPendingMarkerBlocksReallocation verifies that a .pending reservation file
// written by AllocateName prevents a concurrent reconcile from treating the name
// as available (the TOCTOU fix: hq-ypvza / gt-601kx).
func TestPendingMarkerBlocksReallocation(t *testing.T) {
	t.Parallel()

	tmpDir, err := os.MkdirTemp("", "pending-marker-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	// Use "myrig" which hashes to mad-max theme (furiosa is first name)
	r := &rig.Rig{
		Name: "myrig",
		Path: tmpDir,
	}
	m := NewManager(r, nil, nil)

	// Simulate AllocateName: create polecats/ dir and write a .pending marker
	// for "furiosa" (as if AllocateName ran but AddWithOptions hasn't yet).
	polecatsDir := filepath.Join(tmpDir, "polecats")
	if err := os.MkdirAll(polecatsDir, 0755); err != nil {
		t.Fatal(err)
	}
	pendingPath := m.pendingPath("furiosa")
	if err := os.WriteFile(pendingPath, []byte("999"), 0644); err != nil {
		t.Fatal(err)
	}

	// Simulate a concurrent reconcile (no directories exist, only the marker).
	// reconcilePoolInternal should treat "furiosa" as in-use via the marker.
	m.reconcilePoolInternal()

	// Now allocate — should NOT get furiosa (it's reserved by .pending).
	name, err := m.namePool.Allocate()
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if name == "furiosa" {
		t.Errorf("allocated furiosa despite active .pending marker — TOCTOU race not fixed")
	}
}

// TestStalePendingMarkerIsCleanedUp verifies that cleanupOrphanPolecatState
// removes .pending files older than pendingMaxAge.
func TestStalePendingMarkerIsCleanedUp(t *testing.T) {
	t.Parallel()

	tmpDir, err := os.MkdirTemp("", "stale-pending-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	r := &rig.Rig{
		Name: "myrig",
		Path: tmpDir,
	}
	m := NewManager(r, nil, nil)

	polecatsDir := filepath.Join(tmpDir, "polecats")
	if err := os.MkdirAll(polecatsDir, 0755); err != nil {
		t.Fatal(err)
	}

	pendingPath := m.pendingPath("furiosa")
	if err := os.WriteFile(pendingPath, []byte("999"), 0644); err != nil {
		t.Fatal(err)
	}

	// Backdate the file to simulate a stale marker (older than pendingMaxAge).
	staleTime := time.Now().Add(-(pendingMaxAge + time.Minute))
	if err := os.Chtimes(pendingPath, staleTime, staleTime); err != nil {
		t.Fatal(err)
	}

	// cleanupOrphanPolecatState should remove stale markers.
	m.cleanupOrphanPolecatState()

	if _, err := os.Stat(pendingPath); !os.IsNotExist(err) {
		t.Errorf("stale .pending file was not cleaned up by cleanupOrphanPolecatState")
	}
}

// TestAddWithOptions_RollbackReleasesName verifies that when AddWithOptions fails,
// the allocated name is released back to the pool and the polecat directory is cleaned up.
// Regression test for gt-2vs22: cleanupOnError previously only removed the directory,
// leaking pool names on spawn failure.
func TestAddWithOptions_RollbackReleasesName(t *testing.T) {
	root := t.TempDir()

	// Create mayor/rig directory structure (acts as repo base)
	mayorRig := filepath.Join(root, "mayor", "rig")
	if err := os.MkdirAll(mayorRig, 0755); err != nil {
		t.Fatalf("mkdir mayor/rig: %v", err)
	}

	// Initialize git repo in mayor/rig
	cmd := exec.Command("git", "init")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	// Create and commit a file
	if err := os.WriteFile(filepath.Join(mayorRig, "README.md"), []byte("# Test\n"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
	mayorGit := git.NewGit(mayorRig)
	if err := mayorGit.Add("."); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if err := mayorGit.Commit("Initial commit"); err != nil {
		t.Fatalf("git commit: %v", err)
	}

	// Add origin remote pointing to a nonexistent path so that fetch fails
	// and origin/main is never created. This causes AddWithOptions to fail at
	// ref validation, testing rollback.
	cmd = exec.Command("git", "remote", "add", "origin", "/nonexistent/repo")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}

	r := &rig.Rig{
		Name: "rig",
		Path: root,
	}
	m := NewManager(r, git.NewGit(root), nil)

	// Allocate a name (simulates what gt sling does before AddWithOptions)
	name, err := m.AllocateName()
	if err != nil {
		t.Fatalf("AllocateName: %v", err)
	}

	// Verify name is active in pool after allocation
	activeBeforeAdd := m.namePool.ActiveCount()
	if activeBeforeAdd == 0 {
		t.Fatal("expected at least 1 active name after AllocateName")
	}

	// Try to create polecat — should fail because origin/main doesn't exist
	_, err = m.AddWithOptions(name, AddOptions{})
	if err == nil {
		t.Fatal("AddWithOptions should have failed without origin/main ref")
	}

	// Verify name was released back to pool (gt-2vs22 fix)
	activeNames := m.namePool.ActiveNames()
	for _, n := range activeNames {
		if n == name {
			t.Errorf("name %q still active in pool after failed AddWithOptions — rollback didn't release it", name)
		}
	}

	// Verify polecat directory was cleaned up
	polecatDir := m.polecatDir(name)
	if _, err := os.Stat(polecatDir); !os.IsNotExist(err) {
		t.Errorf("polecat directory %s still exists after failed AddWithOptions", polecatDir)
	}

	// Verify pending marker was cleaned up
	pendingPath := m.pendingPath(name)
	if _, err := os.Stat(pendingPath); !os.IsNotExist(err) {
		t.Errorf("pending marker %s still exists after failed AddWithOptions", pendingPath)
	}
}

// TestAddWithOptions_RollbackCleansWorktree verifies that when AddWithOptions fails
// AFTER the worktree is created (e.g., agent bead creation fails), the worktree
// registration is cleaned up along with the directory and pool name.
// Regression test for gt-2vs22.
func TestAddWithOptions_RollbackCleansWorktree(t *testing.T) {
	root := t.TempDir()

	// Create mayor/rig directory structure
	mayorRig := filepath.Join(root, "mayor", "rig")
	if err := os.MkdirAll(mayorRig, 0755); err != nil {
		t.Fatalf("mkdir mayor/rig: %v", err)
	}

	// Initialize git repo with a commit
	cmd := exec.Command("git", "init")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(mayorRig, "README.md"), []byte("# Test\n"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
	mayorGit := git.NewGit(mayorRig)
	if err := mayorGit.Add("."); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if err := mayorGit.Commit("Initial commit"); err != nil {
		t.Fatalf("git commit: %v", err)
	}

	// Set up origin/main ref (so worktree creation succeeds)
	cmd = exec.Command("git", "remote", "add", "origin", mayorRig)
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}
	cmd = exec.Command("git", "update-ref", "refs/remotes/origin/main", "HEAD")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git update-ref: %v\n%s", err, out)
	}

	// Install a mock bd that FAILS on create (simulates agent bead creation failure)
	binDir := t.TempDir()
	if runtime.GOOS == "windows" {
		psPath := filepath.Join(binDir, "bd.ps1")
		psScript := `$cmd = ''
foreach ($arg in $args) {
  if ($arg -like '--*') { continue }
  $cmd = $arg
  break
}
switch ($cmd) {
  'create' {
    Write-Error 'error: database not initialized'
    exit 1
  }
  default { exit 0 }
}
`
		cmdScript := "@echo off\r\npwsh -NoProfile -NoLogo -File \"" + psPath + "\" %*\r\n"
		if err := os.WriteFile(psPath, []byte(psScript), 0644); err != nil {
			t.Fatalf("write mock bd.ps1: %v", err)
		}
		if err := os.WriteFile(filepath.Join(binDir, "bd.cmd"), []byte(cmdScript), 0644); err != nil {
			t.Fatalf("write mock bd.cmd: %v", err)
		}
	} else {
		script := `#!/bin/sh
cmd=""
for arg in "$@"; do
  case "$arg" in
    --*) ;;
    *) cmd="$arg"; break ;;
  esac
done
case "$cmd" in
  create)
    echo "error: database not initialized" >&2
    exit 1
    ;;
  *)
    exit 0
    ;;
esac
`
		if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(script), 0755); err != nil {
			t.Fatalf("write mock bd: %v", err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Create rig-level .beads directory
	rigBeads := filepath.Join(root, ".beads")
	if err := os.MkdirAll(rigBeads, 0755); err != nil {
		t.Fatalf("mkdir .beads: %v", err)
	}
	mayorBeads := filepath.Join(mayorRig, ".beads")
	if err := os.MkdirAll(mayorBeads, 0755); err != nil {
		t.Fatalf("mkdir mayor .beads: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rigBeads, "redirect"), []byte("mayor/rig/.beads\n"), 0644); err != nil {
		t.Fatalf("write redirect: %v", err)
	}
	// Write custom-types sentinel so EnsureCustomTypes is a no-op
	_ = os.WriteFile(filepath.Join(mayorBeads, ".gt-types-configured"), []byte("v1\n"), 0644)

	r := &rig.Rig{
		Name: "rig",
		Path: root,
	}
	m := NewManager(r, git.NewGit(root), nil)

	// Allocate a name
	name, err := m.AllocateName()
	if err != nil {
		t.Fatalf("AllocateName: %v", err)
	}

	// AddWithOptions should fail at agent bead creation (mock bd fails on create)
	_, err = m.AddWithOptions(name, AddOptions{})
	if err == nil {
		t.Fatal("AddWithOptions should have failed with mock bd failing on create")
	}

	// Verify name was released back to pool
	activeNames := m.namePool.ActiveNames()
	for _, n := range activeNames {
		if n == name {
			t.Errorf("name %q still active in pool after failed AddWithOptions — rollback didn't release it", name)
		}
	}

	// Verify polecat directory was cleaned up
	polecatDir := m.polecatDir(name)
	if _, err := os.Stat(polecatDir); !os.IsNotExist(err) {
		t.Errorf("polecat directory %s still exists after rollback", polecatDir)
	}

	// Verify worktree registration was cleaned up from git.
	// The branch ref may remain (cleaned later by CleanupStaleBranches),
	// but the worktree entry should be removed so git doesn't track a stale path.
	clonePath := filepath.Join(polecatDir, r.Name)
	cmd = exec.Command("git", "worktree", "list", "--porcelain")
	cmd.Dir = mayorRig
	out, cmdErr := cmd.CombinedOutput()
	if cmdErr == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if strings.Contains(line, clonePath) {
				t.Errorf("stale worktree entry for %s still registered in git after rollback", clonePath)
			}
		}
	}
}

func TestManagerAgentLifecycleUsesTownBeadsDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses Unix shell script mock for bd")
	}

	townRoot := t.TempDir()
	rigName := "gastown"
	rigPath := filepath.Join(townRoot, rigName)
	mayorRig := filepath.Join(rigPath, "mayor", "rig")
	townBeadsDir := filepath.Join(townRoot, ".beads")
	rigBeadsDir := filepath.Join(mayorRig, ".beads")

	for _, dir := range []string{
		filepath.Join(townRoot, "mayor"),
		townBeadsDir,
		rigBeadsDir,
		filepath.Join(rigPath, ".beads"),
	} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(townRoot, "mayor", "town.json"), []byte("{}"), 0644); err != nil {
		t.Fatalf("write town.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rigPath, ".beads", "redirect"), []byte("mayor/rig/.beads\n"), 0644); err != nil {
		t.Fatalf("write redirect: %v", err)
	}
	if err := beads.WriteRoutes(townBeadsDir, []beads.Route{
		{Prefix: "hq-", Path: "."},
		{Prefix: "gt-", Path: filepath.Join(rigName, "mayor", "rig")},
	}); err != nil {
		t.Fatalf("write routes: %v", err)
	}
	if err := os.WriteFile(filepath.Join(townBeadsDir, ".gt-types-configured"), []byte("v1\n"), 0644); err != nil {
		t.Fatalf("write types sentinel: %v", err)
	}

	binDir := t.TempDir()
	logPath := filepath.Join(binDir, "bd.log")
	script := fmt.Sprintf(`#!/bin/sh
LOG=%q
EXPECTED=%q
printf 'env=%%s args=%%s\n' "${BEADS_DIR:-<unset>}" "$*" >> "$LOG"
cmd=""
for arg in "$@"; do
  case "$arg" in
    --*) ;;
    *) cmd="$arg"; break ;;
  esac
done
if [ "$cmd" != "version" ] && [ "${BEADS_DIR:-}" != "$EXPECTED" ]; then
  echo "wrong BEADS_DIR ${BEADS_DIR:-<unset>}" >&2
  exit 9
fi
case "$cmd" in
  version)
    echo "bd 0.60.0"
    exit 0
    ;;
  update|config|reopen)
    exit 0
    ;;
  create)
    printf '%%s\n' '{"id":"gt-gastown-polecat-rust","title":"gt-gastown-polecat-rust","status":"open","description":"role_type: polecat\nrig: gastown\nagent_state: spawning\nhook_bead: gt-work"}'
    exit 0
    ;;
  show)
    printf '%%s\n' '[{"id":"gt-gastown-polecat-rust","title":"gt-gastown-polecat-rust","issue_type":"task","labels":["gt:agent"],"status":"open","description":"role_type: polecat\nrig: gastown\nagent_state: working\nhook_bead: gt-work\nactive_mr: gt-mr\ncleanup_status: has_unpushed"}]'
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`, logPath, townBeadsDir)
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(script), 0755); err != nil {
		t.Fatalf("write mock bd: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	m := NewManager(&rig.Rig{Name: rigName, Path: rigPath}, git.NewGit(rigPath), nil)
	agentID := m.agentBeadID("rust")
	if err := m.createAgentBeadWithRetry(agentID, &beads.AgentFields{RoleType: "polecat", Rig: rigName, AgentState: "spawning"}); err != nil {
		t.Fatalf("createAgentBeadWithRetry: %v", err)
	}
	if err := m.resetAgentBeadForReuse(agentID, "test reset"); err != nil {
		t.Fatalf("resetAgentBeadForReuse: %v", err)
	}

	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read mock log: %v", err)
	}
	logOutput := string(logBytes)
	if strings.Contains(logOutput, "env="+rigBeadsDir) {
		t.Fatalf("manager agent lifecycle used rig BEADS_DIR; log:\n%s", logOutput)
	}
	if !strings.Contains(logOutput, "env="+townBeadsDir+" args=") || !strings.Contains(logOutput, " create") {
		t.Fatalf("manager create did not use town BEADS_DIR; log:\n%s", logOutput)
	}
	if !strings.Contains(logOutput, "env="+townBeadsDir+" args=") || !strings.Contains(logOutput, " show") || !strings.Contains(logOutput, " update") {
		t.Fatalf("manager reset did not use town BEADS_DIR for show/update; log:\n%s", logOutput)
	}
}

// TestAllocateAndAdd_NoDuplicateNames verifies that concurrent AllocateAndAdd
// calls never produce duplicate polecat names (GH#2215). Each goroutine will
// fail at worktree creation (no origin/main), but the allocated names must
// all be unique — the race condition would show as duplicate names.
func TestAllocateAndAdd_NoDuplicateNames(t *testing.T) {
	const concurrency = 20
	root := t.TempDir()

	// Create mayor/rig directory structure
	mayorRig := filepath.Join(root, "mayor", "rig")
	if err := os.MkdirAll(mayorRig, 0755); err != nil {
		t.Fatalf("mkdir mayor/rig: %v", err)
	}

	// Initialize git repo with origin remote (will fail fetch, that's expected)
	cmdInit := exec.Command("git", "init")
	cmdInit.Dir = mayorRig
	if out, err := cmdInit.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(mayorRig, "README.md"), []byte("# Test\n"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
	mayorGit := git.NewGit(mayorRig)
	if err := mayorGit.Add("."); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if err := mayorGit.Commit("Initial commit"); err != nil {
		t.Fatalf("git commit: %v", err)
	}
	cmdRemote := exec.Command("git", "remote", "add", "origin", "/nonexistent/repo")
	cmdRemote.Dir = mayorRig
	if out, err := cmdRemote.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}

	r := &rig.Rig{
		Name: "rig",
		Path: root,
	}
	m := NewManager(r, git.NewGit(root), nil)

	// Launch concurrent AllocateAndAdd calls. They will fail at worktree
	// creation (no origin/main), but the names they attempt must be unique.
	type result struct {
		name string
		err  error
	}
	results := make(chan result, concurrency)

	for i := 0; i < concurrency; i++ {
		go func() {
			name, _, err := m.AllocateAndAdd(AddOptions{})
			results <- result{name: name, err: err}
		}()
	}

	// Collect results
	seen := make(map[string]int)
	for i := 0; i < concurrency; i++ {
		r := <-results
		if r.name != "" {
			seen[r.name]++
		}
	}

	// Verify no duplicate names
	for name, count := range seen {
		if count > 1 {
			t.Errorf("name %q allocated %d times — race condition (GH#2215)", name, count)
		}
	}
}

// TestReuseIdlePolecat_KillsLiveSession verifies that ReuseIdlePolecat kills
// an existing live (non-stale) tmux session instead of returning ErrSessionRunning.
// This is the regression test for the sling-reuse-stale-session bug: idle polecats
// with a live Claude session at a dead ❯ prompt must have their session killed so
// StartSession can create a fresh session with a proper gt prime --hook cycle.
func TestReuseIdlePolecat_KillsLiveSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tmux not supported on Windows")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}

	townRoot := t.TempDir()
	rigName := "testreuse"
	rigPath := filepath.Join(townRoot, rigName)
	polecatName := "toast"

	// Create minimal polecat directory structure
	polecatDir := filepath.Join(rigPath, "polecats", polecatName)
	if err := os.MkdirAll(polecatDir, 0755); err != nil {
		t.Fatalf("mkdir polecat dir: %v", err)
	}

	// Register a unique prefix for session naming
	reg := session.NewPrefixRegistry()
	reg.Register("gt", rigName)
	old := session.DefaultRegistry()
	session.SetDefaultRegistry(reg)
	t.Cleanup(func() { session.SetDefaultRegistry(old) })

	tm := tmux.NewTmux()
	r := &rig.Rig{Name: rigName, Path: rigPath}
	mgr := NewManager(r, git.NewGit(rigPath), tm)

	// Create a live tmux session (simulates Claude sitting at ❯ after gt done)
	sessMgr := NewSessionManager(tm, r)
	sessionName := sessMgr.SessionName(polecatName)
	if err := tm.NewSessionWithCommand(sessionName, townRoot, "sleep 300"); err != nil {
		t.Fatalf("create tmux session: %v", err)
	}
	t.Cleanup(func() { _ = tm.KillSessionWithProcesses(sessionName) })

	// Write a fresh heartbeat (simulating a session that just finished gt done
	// but hasn't gone stale yet — this is the exact scenario that previously
	// caused ReuseIdlePolecat to return ErrSessionRunning)
	TouchSessionHeartbeat(townRoot, sessionName)

	// Verify session is alive and heartbeat exists
	running, err := tm.HasSession(sessionName)
	if err != nil || !running {
		t.Fatalf("precondition: session %s should be running", sessionName)
	}
	if hb := ReadSessionHeartbeat(townRoot, sessionName); hb == nil {
		t.Fatal("precondition: heartbeat should exist")
	}

	// Call ReuseIdlePolecat — it will kill the session, then fail on worktree
	// operations (no real git repo). The important thing is it does NOT return
	// ErrSessionRunning.
	_, reuseErr := mgr.ReuseIdlePolecat(polecatName, AddOptions{})

	// Verify it did NOT return ErrSessionRunning (the old buggy behavior)
	if errors.Is(reuseErr, ErrSessionRunning) {
		t.Fatalf("ReuseIdlePolecat returned ErrSessionRunning for live session — " +
			"this is the sling-reuse-stale-session bug: idle polecats with live " +
			"sessions must have their session killed, not rejected")
	}

	// We expect an error from later steps (worktree not found), but not from session handling
	if reuseErr == nil {
		t.Fatal("expected error from worktree operations (test has no real git repo)")
	}
	if !strings.Contains(reuseErr.Error(), "worktree") {
		t.Logf("ReuseIdlePolecat error (expected worktree-related): %v", reuseErr)
	}

	// Verify the session was killed
	running, _ = tm.HasSession(sessionName)
	if running {
		t.Error("session should have been killed by ReuseIdlePolecat")
	}

	// Verify heartbeat was cleaned up
	if hb := ReadSessionHeartbeat(townRoot, sessionName); hb != nil {
		t.Error("heartbeat should have been removed after session kill")
	}
}

func TestRepairWorktreeWithOptions_KillsLiveSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tmux not supported on Windows")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	installMockBd(t)

	townRoot := t.TempDir()
	rigName := "testrepair"
	rigPath := filepath.Join(townRoot, rigName)
	mayorRig := filepath.Join(rigPath, "mayor", "rig")
	if err := os.MkdirAll(mayorRig, 0755); err != nil {
		t.Fatalf("mkdir mayor rig: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(rigPath, ".beads"), 0755); err != nil {
		t.Fatalf("mkdir rig beads: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(mayorRig, ".beads"), 0755); err != nil {
		t.Fatalf("mkdir mayor beads: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rigPath, ".beads", "redirect"), []byte("mayor/rig/.beads\n"), 0644); err != nil {
		t.Fatalf("write beads redirect: %v", err)
	}

	cmd := exec.Command("git", "init", "-b", "main")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(mayorRig, "README.md"), []byte("# Test\n"), 0644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	mayorGit := git.NewGit(mayorRig)
	if err := mayorGit.Add("README.md"); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if err := mayorGit.Commit("Initial commit"); err != nil {
		t.Fatalf("git commit: %v", err)
	}
	cmd = exec.Command("git", "remote", "add", "origin", mayorRig)
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git remote add: %v\n%s", err, out)
	}
	cmd = exec.Command("git", "update-ref", "refs/remotes/origin/main", "HEAD")
	cmd.Dir = mayorRig
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git update-ref: %v\n%s", err, out)
	}

	polecatName := "toast"
	oldClonePath := filepath.Join(rigPath, "polecats", polecatName, rigName)
	if err := mayorGit.WorktreeAddFromRef(oldClonePath, "old-toast", "HEAD"); err != nil {
		t.Fatalf("create old worktree: %v", err)
	}

	reg := session.NewPrefixRegistry()
	reg.Register("gt", rigName)
	old := session.DefaultRegistry()
	session.SetDefaultRegistry(reg)
	t.Cleanup(func() { session.SetDefaultRegistry(old) })

	tm := tmux.NewTmux()
	sessionName := session.PolecatSessionName(session.PrefixFor(rigName), polecatName)
	if err := tm.NewSessionWithCommand(sessionName, oldClonePath, "sleep 300"); err != nil {
		t.Fatalf("create tmux session: %v", err)
	}
	t.Cleanup(func() { _ = tm.KillSessionWithProcesses(sessionName) })
	TouchSessionHeartbeat(townRoot, sessionName)

	mgr := NewManager(&rig.Rig{Name: rigName, Path: rigPath}, git.NewGit(rigPath), tm)
	if _, err := mgr.RepairWorktreeWithOptions(polecatName, true, AddOptions{HookBead: "gt-next"}); err != nil {
		t.Fatalf("RepairWorktreeWithOptions: %v", err)
	}

	running, _ := tm.HasSession(sessionName)
	if running {
		t.Error("session should have been killed by RepairWorktreeWithOptions")
	}
	if hb := ReadSessionHeartbeat(townRoot, sessionName); hb != nil {
		t.Error("heartbeat should have been removed after repair session kill")
	}
}

// TestReuseIdlePolecat_KillsStaleSession verifies that ReuseIdlePolecat also
// handles the stale-session case correctly (regression: the original code path
// that worked before the fix should still work after).
func TestReuseIdlePolecat_KillsStaleSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tmux not supported on Windows")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}

	townRoot := t.TempDir()
	rigName := "teststale"
	rigPath := filepath.Join(townRoot, rigName)
	polecatName := "marmalade"

	polecatDir := filepath.Join(rigPath, "polecats", polecatName)
	if err := os.MkdirAll(polecatDir, 0755); err != nil {
		t.Fatalf("mkdir polecat dir: %v", err)
	}

	reg := session.NewPrefixRegistry()
	reg.Register("gt", rigName)
	old := session.DefaultRegistry()
	session.SetDefaultRegistry(reg)
	t.Cleanup(func() { session.SetDefaultRegistry(old) })

	tm := tmux.NewTmux()
	r := &rig.Rig{Name: rigName, Path: rigPath}
	mgr := NewManager(r, git.NewGit(rigPath), tm)

	sessMgr := NewSessionManager(tm, r)
	sessionName := sessMgr.SessionName(polecatName)
	if err := tm.NewSessionWithCommand(sessionName, townRoot, "sleep 300"); err != nil {
		t.Fatalf("create tmux session: %v", err)
	}
	t.Cleanup(func() { _ = tm.KillSessionWithProcesses(sessionName) })

	// Write a STALE heartbeat (old timestamp)
	dir := filepath.Join(townRoot, ".runtime", "heartbeats")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-10 * time.Minute).UTC()
	data := []byte(`{"timestamp":"` + oldTime.Format(time.RFC3339Nano) + `","state":"exiting"}`)
	if err := os.WriteFile(filepath.Join(dir, sessionName+".json"), data, 0644); err != nil {
		t.Fatal(err)
	}

	_, reuseErr := mgr.ReuseIdlePolecat(polecatName, AddOptions{})

	// Should not return ErrSessionRunning
	if errors.Is(reuseErr, ErrSessionRunning) {
		t.Fatal("ReuseIdlePolecat should not return ErrSessionRunning for stale session")
	}

	// Session should be killed
	running, _ := tm.HasSession(sessionName)
	if running {
		t.Error("stale session should have been killed")
	}

	// Heartbeat should be cleaned up
	if hb := ReadSessionHeartbeat(townRoot, sessionName); hb != nil {
		t.Error("heartbeat should have been removed after stale session kill")
	}
}

// TestReuseIdlePolecat_NoSessionNoop verifies that ReuseIdlePolecat proceeds
// normally when there's no existing session (the most common reuse case: session
// was already killed by the Witness or expired).
func TestReuseIdlePolecat_NoSessionNoop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tmux not supported on Windows")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}

	townRoot := t.TempDir()
	rigName := "testnoop"
	rigPath := filepath.Join(townRoot, rigName)
	polecatName := "jam"

	polecatDir := filepath.Join(rigPath, "polecats", polecatName)
	if err := os.MkdirAll(polecatDir, 0755); err != nil {
		t.Fatalf("mkdir polecat dir: %v", err)
	}

	reg := session.NewPrefixRegistry()
	reg.Register("gt", rigName)
	old := session.DefaultRegistry()
	session.SetDefaultRegistry(reg)
	t.Cleanup(func() { session.SetDefaultRegistry(old) })

	tm := tmux.NewTmux()
	r := &rig.Rig{Name: rigName, Path: rigPath}
	mgr := NewManager(r, git.NewGit(rigPath), tm)

	// No tmux session, no heartbeat — the common idle case
	_, reuseErr := mgr.ReuseIdlePolecat(polecatName, AddOptions{})

	// Should not return ErrSessionRunning
	if errors.Is(reuseErr, ErrSessionRunning) {
		t.Fatal("ReuseIdlePolecat should not return ErrSessionRunning when no session exists")
	}

	// Error should be from later steps (worktree ops), not session handling
	if reuseErr == nil {
		t.Fatal("expected error from worktree operations")
	}
}

// breakOrigin points origin at a path that cannot accept a push while leaving
// the refs/remotes/origin/* tracking refs intact, so the "unpushed" comparison
// still works but publishing fails.
func breakOrigin(t *testing.T, repo string) {
	t.Helper()
	if out, err := exec.Command("git", "-C", repo, "remote", "set-url", "origin", filepath.Join(repo, "does-not-exist.git")).CombinedOutput(); err != nil {
		t.Fatalf("break origin: %v\n%s", err, out)
	}
}

// commitInWorktree makes one real commit with message msg in the polecat
// worktree and returns its SHA. A msg carrying the Gastown-Unverified trailer
// (see unverifiedMsg) is one the unverified-commit guard refuses to publish.
func commitInWorktree(t *testing.T, clonePath, file, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(clonePath, file), []byte(msg+"\n"), 0644); err != nil {
		t.Fatalf("write %s: %v", file, err)
	}
	wtGit := git.NewGit(clonePath)
	if err := wtGit.Add(file); err != nil {
		t.Fatalf("add: %v", err)
	}
	if err := wtGit.Commit(msg); err != nil {
		t.Fatalf("commit: %v", err)
	}
	sha, err := wtGit.Rev("HEAD")
	if err != nil {
		t.Fatalf("Rev HEAD: %v", err)
	}
	return sha
}

// TestRemoveWithOptions_RefusesWhenUnpushedCommitsCannotBePublished pins gt-yu9l
// defect A: a removal that finds commits living only in the worktree and cannot
// publish them must abort and leave the worktree in place, under force AND
// nuclear — neither is the explicit discard flag.
func TestRemoveWithOptions_RefusesWhenUnpushedCommitsCannotBePublished(t *testing.T) {
	for _, tc := range []struct {
		name           string
		force, nuclear bool
	}{
		{"force", true, false},
		{"nuclear", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, mayorRig := setupCanonicalBranchManagerTest(t)
			p, err := mgr.AddWithOptions("toast", AddOptions{})
			if err != nil {
				t.Fatalf("AddWithOptions: %v", err)
			}
			commitInWorktree(t, p.ClonePath, "real-work.txt", "genuinely unpushed work")
			breakOrigin(t, mayorRig)

			err = mgr.RemoveWithOptions("toast", tc.force, tc.nuclear, false)
			var risk *WorkAtRiskError
			if !errors.As(err, &risk) {
				t.Fatalf("RemoveWithOptions err = %v, want *WorkAtRiskError", err)
			}
			if risk.Unpushed != 1 {
				t.Errorf("Unpushed = %d, want 1", risk.Unpushed)
			}
			if _, statErr := os.Stat(filepath.Join(p.ClonePath, "real-work.txt")); statErr != nil {
				t.Fatalf("worktree content was deleted despite the refusal: %v", statErr)
			}
		})
	}
}

// TestRemoveWithOptions_DiscardUnpushedIsTheExplicitOverride pins that the
// named flag — and only it — lets the removal proceed.
func TestRemoveWithOptions_DiscardUnpushedIsTheExplicitOverride(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)
	p, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	commitInWorktree(t, p.ClonePath, "real-work.txt", "genuinely unpushed work")
	breakOrigin(t, mayorRig)

	if err := mgr.RemoveWith("toast", RemoveOptions{Force: true, Nuclear: true, DiscardUnpushed: true}); err != nil {
		t.Fatalf("RemoveWith(DiscardUnpushed): %v", err)
	}
	if _, statErr := os.Stat(p.ClonePath); !os.IsNotExist(statErr) {
		t.Fatalf("worktree still present after an explicit discard: %v", statErr)
	}
}

// TestRemoveWithOptions_PublishesUnpushedCommitsInsteadOfRefusing pins that the
// gate only fires when publishing failed: a reachable origin gets the branch.
func TestRemoveWithOptions_PublishesUnpushedCommitsInsteadOfRefusing(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)
	p, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	commitInWorktree(t, p.ClonePath, "real-work.txt", "genuinely unpushed work")

	if err := mgr.RemoveWithOptions("toast", true, false, false); err != nil {
		t.Fatalf("RemoveWithOptions: %v", err)
	}
	if out, err := exec.Command("git", "-C", mayorRig, "log", "-1", "--format=%s", "refs/heads/"+p.Branch).Output(); err != nil || !strings.Contains(string(out), "genuinely unpushed work") {
		t.Fatalf("branch %s does not carry the commit after removal: %q (err %v)", p.Branch, out, err)
	}
}

// TestRemoveWithOptions_DetachedHeadIsNeverPushedByLiteralName pins gt-yu9l
// defect B: on a detached HEAD the push target must not be the literal "HEAD",
// and a clean detached HEAD that is an ancestor of the remote target must not
// raise a WORK AT RISK warning.
func TestRemoveWithOptions_DetachedHeadIsNeverPushedByLiteralName(t *testing.T) {
	mgr, _ := setupCanonicalBranchManagerTest(t)
	p, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	if err := git.NewGit(p.ClonePath).CheckoutDetach("origin/main"); err != nil {
		t.Fatalf("detach: %v", err)
	}

	stderr := captureStderr(t, func() {
		if err := mgr.RemoveWithOptions("toast", true, false, false); err != nil {
			t.Fatalf("RemoveWithOptions: %v", err)
		}
	})
	if strings.Contains(stderr, "WORK AT RISK") || strings.Contains(stderr, "HEAD -> HEAD") {
		t.Fatalf("clean detached worktree (HEAD is an ancestor of the remote target) raised a false alarm:\n%s", stderr)
	}
}

// TestRemoveWithOptions_UnpushedDetachedCommitDoesNotAttemptLiteralHeadPush
// covers the detached branch of defect B with a commit that really is local.
func TestRemoveWithOptions_UnpushedDetachedCommitDoesNotAttemptLiteralHeadPush(t *testing.T) {
	mgr, _ := setupCanonicalBranchManagerTest(t)
	p, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	if err := git.NewGit(p.ClonePath).CheckoutDetach("HEAD"); err != nil {
		t.Fatalf("detach: %v", err)
	}
	commitInWorktree(t, p.ClonePath, "local.txt", "local detached commit")

	stderr := captureStderr(t, func() {
		if err := mgr.RemoveWithOptions("toast", true, false, false); err != nil {
			t.Fatalf("RemoveWithOptions: %v", err)
		}
	})
	for _, bad := range []string{"HEAD -> HEAD", "branch HEAD", "refs/heads/HEAD", "WORK AT RISK"} {
		if strings.Contains(stderr, bad) {
			t.Fatalf("treated the literal ref HEAD as a branch name (%q in stderr):\n%s", bad, stderr)
		}
	}
}

// TestRemoveWithOptions_NuclearRefusesUnpushedDetachedCommit pins that the
// detached-HEAD exemption holds only where the removal path pins the commit
// under refs/gt/preserve. Nuclear skips that pin, so a detached commit that
// exists nowhere else is at risk exactly like a branch's, and only
// DiscardUnpushed may delete it.
func TestRemoveWithOptions_NuclearRefusesUnpushedDetachedCommit(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)
	p, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	if err := git.NewGit(p.ClonePath).CheckoutDetach("HEAD"); err != nil {
		t.Fatalf("detach: %v", err)
	}
	commitInWorktree(t, p.ClonePath, "local.txt", "local detached commit")
	breakOrigin(t, mayorRig)

	err = mgr.RemoveWith("toast", RemoveOptions{Force: true, Nuclear: true})
	var risk *WorkAtRiskError
	if !errors.As(err, &risk) {
		t.Fatalf("RemoveWith err = %v, want *WorkAtRiskError", err)
	}
	if risk.Branch != "(detached)" || risk.Unpushed != 1 {
		t.Errorf("risk = %+v, want Branch (detached) with 1 unpushed commit", risk)
	}
	if _, statErr := os.Stat(filepath.Join(p.ClonePath, "local.txt")); statErr != nil {
		t.Fatalf("worktree content was deleted despite the refusal: %v", statErr)
	}

	if err := mgr.RemoveWith("toast", RemoveOptions{Force: true, Nuclear: true, DiscardUnpushed: true}); err != nil {
		t.Fatalf("RemoveWith(DiscardUnpushed): %v", err)
	}
}

// TestRemoveWithOptions_NuclearAllowsCleanDetachedWorktree pins that the
// stricter nuclear detached check does not refuse a detached HEAD whose commits
// the remote already has.
func TestRemoveWithOptions_NuclearAllowsCleanDetachedWorktree(t *testing.T) {
	mgr, _ := setupCanonicalBranchManagerTest(t)
	p, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	if err := git.NewGit(p.ClonePath).CheckoutDetach("origin/main"); err != nil {
		t.Fatalf("detach: %v", err)
	}
	if err := mgr.RemoveWith("toast", RemoveOptions{Force: true, Nuclear: true}); err != nil {
		t.Fatalf("RemoveWith: %v", err)
	}
}

// TestPreserveUnpushedWork_FailsClosedWhenComparisonErrors pins that a worktree
// whose commits cannot be compared against the remote is refused, not treated
// as pushed — the same "could not verify" answer pushUnpushedBranch gives.
func TestPreserveUnpushedWork_FailsClosedWhenComparisonErrors(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)
	p, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	commitInWorktree(t, p.ClonePath, "real-work.txt", "genuinely unpushed work")

	// Unreachable origin and no tracking refs to fall back on: nothing resolves.
	breakOrigin(t, mayorRig)
	refs, err := exec.Command("git", "-C", p.ClonePath, "for-each-ref", "--format=%(refname)", "refs/remotes/origin/").Output()
	if err != nil {
		t.Fatalf("list tracking refs: %v", err)
	}
	for _, ref := range strings.Fields(string(refs)) {
		if out, err := exec.Command("git", "-C", p.ClonePath, "update-ref", "-d", ref).CombinedOutput(); err != nil {
			t.Fatalf("delete %s: %v\n%s", ref, err, out)
		}
	}
	_ = exec.Command("git", "-C", p.ClonePath, "branch", "--unset-upstream").Run()

	err = mgr.PreserveUnpushedWork("toast", false, false)
	var risk *WorkAtRiskError
	if !errors.As(err, &risk) {
		t.Fatalf("PreserveUnpushedWork err = %v, want *WorkAtRiskError", err)
	}
	if !strings.Contains(risk.Reason, "could not determine whether commits are pushed") {
		t.Errorf("Reason = %q, want the could-not-determine reason", risk.Reason)
	}
	if !strings.Contains(risk.Error(), "possibly unpushed commits") {
		t.Errorf("Error() = %q, want it to say the count is unknown", risk.Error())
	}
	if err := mgr.PreserveUnpushedWork("toast", false, true); err != nil {
		t.Fatalf("PreserveUnpushedWork(discard) = %v, want nil", err)
	}
}

// TestRemoveWithOptions_RemovesPolecatDirWithNoWorktree pins that a polecat
// directory whose worktree is already gone is removable without the discard
// override: no worktree means no commits that live only there, so the
// fail-closed branch comparison must not fire.
func TestRemoveWithOptions_RemovesPolecatDirWithNoWorktree(t *testing.T) {
	mgr, _ := setupCanonicalBranchManagerTest(t)
	p, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	if err := os.RemoveAll(p.ClonePath); err != nil {
		t.Fatalf("remove worktree: %v", err)
	}
	if _, err := os.Stat(mgr.polecatDir("toast")); err != nil {
		t.Fatalf("polecat dir should remain: %v", err)
	}

	if err := mgr.PreserveUnpushedWork("toast", false, false); err != nil {
		t.Fatalf("PreserveUnpushedWork on a missing worktree = %v, want nil", err)
	}
	if err := mgr.RemoveWith("toast", RemoveOptions{Force: true}); err != nil {
		t.Fatalf("RemoveWith(force) on a polecat dir with no worktree: %v", err)
	}
	if _, err := os.Stat(mgr.polecatDir("toast")); !os.IsNotExist(err) {
		t.Fatalf("polecat dir still present after removal: %v", err)
	}
}

// TestRemoveWithOptions_MissingWorktreeChecksTheBranchInTheSharedRepo pins that
// an absent worktree is judged by its branch in the shared repo: commits that
// exist only on that branch still block removal, even under force.
func TestRemoveWithOptions_MissingWorktreeChecksTheBranchInTheSharedRepo(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)
	p, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	commitInWorktree(t, p.ClonePath, "real-work.txt", "genuinely unpushed work")
	breakOrigin(t, mayorRig)
	if err := os.RemoveAll(p.ClonePath); err != nil {
		t.Fatalf("remove worktree: %v", err)
	}

	err = mgr.RemoveWith("toast", RemoveOptions{Force: true})
	var risk *WorkAtRiskError
	if !errors.As(err, &risk) {
		t.Fatalf("RemoveWith err = %v, want *WorkAtRiskError", err)
	}
	if risk.Unpushed != 1 {
		t.Errorf("risk = %+v, want 1 unpushed commit", risk)
	}
	if _, statErr := os.Stat(mgr.polecatDir("toast")); statErr != nil {
		t.Fatalf("polecat dir removed despite the refusal: %v", statErr)
	}
	if err := mgr.RemoveWith("toast", RemoveOptions{Force: true, DiscardUnpushed: true}); err != nil {
		t.Fatalf("RemoveWith(DiscardUnpushed): %v", err)
	}
}

// TestRemoveWithOptions_MissingWorktreeWithUnresolvableBranchNamesForce pins
// that when neither the worktree nor its branch can be found, removal is
// refused with a message that names --force, and force lets it through.
func TestRemoveWithOptions_MissingWorktreeWithUnresolvableBranchNamesForce(t *testing.T) {
	mgr, _ := setupCanonicalBranchManagerTest(t)
	p, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	if err := os.RemoveAll(p.ClonePath); err != nil {
		t.Fatalf("remove worktree: %v", err)
	}
	repo, err := mgr.repoBase()
	if err != nil {
		t.Fatalf("repoBase: %v", err)
	}
	if err := repo.WorktreePrune(); err != nil {
		t.Fatalf("prune: %v", err)
	}

	err = mgr.RemoveWith("toast", RemoveOptions{})
	var risk *WorkAtRiskError
	if !errors.As(err, &risk) {
		t.Fatalf("RemoveWith err = %v, want *WorkAtRiskError", err)
	}
	if !strings.Contains(risk.Error(), "--force") {
		t.Errorf("Error() = %q, want it to name --force", risk.Error())
	}
	if err := mgr.RemoveWith("toast", RemoveOptions{Force: true}); err != nil {
		t.Fatalf("RemoveWith(force): %v", err)
	}
}

// TestRemoveWithOptions_ForceRefusesDetachedCommitWhenPinFails pins that the
// detached-HEAD exemption rests on the pin having succeeded. Force lets a
// failed pin through as a warning, but then nothing holds the commit, so the
// unpushed-work gate must refuse unless DiscardUnpushed is passed.
func TestRemoveWithOptions_ForceRefusesDetachedCommitWhenPinFails(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)
	p, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	if err := git.NewGit(p.ClonePath).CheckoutDetach("HEAD"); err != nil {
		t.Fatalf("detach: %v", err)
	}
	commitInWorktree(t, p.ClonePath, "local.txt", "local detached commit")
	breakOrigin(t, mayorRig)

	// A regular file where the refs/gt/preserve directory must go makes every
	// pin under it fail.
	commonDir, err := exec.Command("git", "-C", p.ClonePath, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		t.Fatalf("git-common-dir: %v", err)
	}
	gtRefs := filepath.Join(strings.TrimSpace(string(commonDir)), "refs", "gt")
	if err := os.MkdirAll(gtRefs, 0755); err != nil {
		t.Fatalf("mkdir refs/gt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gtRefs, "preserve"), []byte("block\n"), 0644); err != nil {
		t.Fatalf("block preserve refs: %v", err)
	}

	var rmErr error
	captureStderr(t, func() {
		rmErr = mgr.RemoveWith("toast", RemoveOptions{Force: true})
	})
	var risk *WorkAtRiskError
	if !errors.As(rmErr, &risk) {
		t.Fatalf("RemoveWith err = %v, want *WorkAtRiskError", rmErr)
	}
	if risk.Branch != "(detached)" || risk.Unpushed != 1 {
		t.Errorf("risk = %+v, want Branch (detached) with 1 unpushed commit", risk)
	}
	if _, statErr := os.Stat(filepath.Join(p.ClonePath, "local.txt")); statErr != nil {
		t.Fatalf("worktree content was deleted despite the refusal: %v", statErr)
	}

	captureStderr(t, func() {
		rmErr = mgr.RemoveWith("toast", RemoveOptions{Force: true, DiscardUnpushed: true})
	})
	if rmErr != nil {
		t.Fatalf("RemoveWith(DiscardUnpushed): %v", rmErr)
	}
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stderr = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	func() {
		defer func() { os.Stderr = old; _ = w.Close() }()
		fn()
	}()
	return <-done
}

// useBareOrigin repoints the shared repo's origin at a separate bare clone, so a
// test can tell whether a branch was published: with origin pointing at the
// shared repo itself, the branch is "on the remote" before any push.
func useBareOrigin(t *testing.T, mayorRig string) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "origin.git")
	// Auto-gc and maintenance detach from fetch/push and write into the repo
	// while t.TempDir is being removed, which fails the cleanup.
	for _, args := range [][]string{
		{"-C", mayorRig, "config", "gc.auto", "0"},
		{"-C", mayorRig, "config", "maintenance.auto", "false"},
		{"clone", "--bare", mayorRig, bare},
		{"-C", bare, "config", "gc.auto", "0"},
		{"-C", bare, "config", "maintenance.auto", "false"},
		{"-C", mayorRig, "remote", "set-url", "origin", bare},
		{"-C", mayorRig, "fetch", "origin"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return bare
}

// remoteBranches lists the polecat branches the bare origin holds.
func remoteBranches(t *testing.T, bare string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", bare, "for-each-ref", "--format=%(refname)", "refs/heads/polecat/").Output()
	if err != nil {
		t.Fatalf("list remote branches: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// missingWorktreeFixture is a polecat with a real bare origin whose worktree
// directory has been removed, leaving only its branch in the shared repo.
type missingWorktreeFixture struct {
	mgr    *Manager
	bare   string
	branch string
	tip    string
	p      *Polecat
}

// newMissingWorktreeFixture adds toast, commits msg in its worktree, and
// removes the worktree directory. The commit is local-only unless the test
// pushes it.
func newMissingWorktreeFixture(t *testing.T, msg string, rmWorktree bool) *missingWorktreeFixture {
	t.Helper()
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)
	bare := useBareOrigin(t, mayorRig)
	p, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	commitInWorktree(t, p.ClonePath, "work.txt", msg)
	wtGit := git.NewGit(p.ClonePath)
	branch, err := wtGit.CurrentBranch()
	if err != nil {
		t.Fatalf("current branch: %v", err)
	}
	tip, err := wtGit.Rev("HEAD")
	if err != nil {
		t.Fatalf("rev HEAD: %v", err)
	}
	if rmWorktree {
		if err := os.RemoveAll(p.ClonePath); err != nil {
			t.Fatalf("remove worktree: %v", err)
		}
	}
	return &missingWorktreeFixture{mgr: mgr, bare: bare, branch: branch, tip: tip, p: p}
}

func (f *missingWorktreeFixture) requireRefused(t *testing.T, err error) *WorkAtRiskError {
	t.Helper()
	var risk *WorkAtRiskError
	if !errors.As(err, &risk) {
		t.Fatalf("err = %v, want *WorkAtRiskError", err)
	}
	if !strings.Contains(risk.Reason, f.tip[:8]) {
		t.Errorf("Reason = %q, want it to name the tip %s", risk.Reason, f.tip[:8])
	}
	if !strings.Contains(risk.Reason, "--discard-unpushed") {
		t.Errorf("Reason = %q, want it to name the --discard-unpushed flag", risk.Reason)
	}
	return risk
}

func (f *missingWorktreeFixture) requireNothingPublished(t *testing.T) {
	t.Helper()
	if got := remoteBranches(t, f.bare); got != "" {
		t.Errorf("origin gained %q; a missing worktree's branch must never be published", got)
	}
}

// TestPreserveUnpushedWork_MissingWorktreeNeverPublishes pins the missing-
// worktree design: the branch tip is judged against the remote and removal is
// refused when no remote holds it, but nothing is ever pushed — not a plain
// commit, and not a commit carrying the Gastown-Unverified trailer, which the
// present-worktree gate refuses to publish for the same reason.
func TestPreserveUnpushedWork_MissingWorktreeNeverPublishes(t *testing.T) {
	for _, tc := range []struct {
		name, msg string
	}{
		{"plain commit", "genuinely unpushed work"},
		{"unverified commit", "made with the no-verify fallback\n\nGastown-Unverified: pre-commit hook failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingWorktreeFixture(t, tc.msg, true)
			risk := f.requireRefused(t, f.mgr.PreserveUnpushedWork("toast", false, false))
			if risk.Unpushed != 1 {
				t.Errorf("risk = %+v, want 1 unpushed commit", risk)
			}
			f.requireNothingPublished(t)
		})
	}
}

// TestRemoveWith_MissingWorktreeNeverPublishesUnderAnyFlag pins that no
// removal flag turns the missing-worktree check into a push. Force and Nuclear
// without the discard override are refused; the discard override (what
// gt start --shutdown --nuclear passes at start.go, Force+Nuclear+
// DiscardUnpushed) removes the polecat, and still publishes nothing.
func TestRemoveWith_MissingWorktreeNeverPublishesUnderAnyFlag(t *testing.T) {
	for _, tc := range []struct {
		name        string
		opts        RemoveOptions
		wantRefused bool
	}{
		{"force", RemoveOptions{Force: true}, true},
		{"nuclear", RemoveOptions{Force: true, Nuclear: true}, true},
		{"discard", RemoveOptions{Force: true, DiscardUnpushed: true}, false},
		{"nuclear+discard (gt start --shutdown --nuclear)", RemoveOptions{Force: true, Nuclear: true, DiscardUnpushed: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingWorktreeFixture(t, "genuinely unpushed work", true)
			err := f.mgr.RemoveWith("toast", tc.opts)
			if tc.wantRefused {
				f.requireRefused(t, err)
				if _, statErr := os.Stat(f.mgr.polecatDir("toast")); statErr != nil {
					t.Errorf("polecat dir removed despite the refusal: %v", statErr)
				}
			} else if err != nil {
				t.Fatalf("RemoveWith: %v", err)
			}
			f.requireNothingPublished(t)
		})
	}
}

// TestRemoveWith_MissingWorktreeAllowedWhenTipIsOnARemote pins that a branch
// whose tip a remote already holds is removable without any override, and that
// the check publishes nothing further.
func TestRemoveWith_MissingWorktreeAllowedWhenTipIsOnARemote(t *testing.T) {
	f := newMissingWorktreeFixture(t, "work that was pushed", false)
	// The worktree owner pushed the branch before its directory went away.
	if out, err := exec.Command("git", "-C", f.p.ClonePath, "push", "origin", f.branch+":refs/heads/"+f.branch).CombinedOutput(); err != nil {
		t.Fatalf("push: %v\n%s", err, out)
	}
	repo, err := f.mgr.repoBase()
	if err != nil {
		t.Fatalf("repoBase: %v", err)
	}
	if out, err := exec.Command("git", "-C", repo.WorkDir(), "fetch", "origin").CombinedOutput(); err != nil {
		t.Fatalf("fetch: %v\n%s", err, out)
	}
	if err := os.RemoveAll(f.p.ClonePath); err != nil {
		t.Fatalf("remove worktree: %v", err)
	}
	before := remoteBranches(t, f.bare)

	if err := f.mgr.RemoveWith("toast", RemoveOptions{Force: true}); err != nil {
		t.Fatalf("RemoveWith: %v", err)
	}
	if got := remoteBranches(t, f.bare); got != before {
		t.Errorf("remote branches changed from %q to %q", before, got)
	}
}

// TestWorkAtRiskError_RecoveryCommand pins the recovery hint on both of its
// producers, for the three branch names that have each broken it. The
// worktree form takes the name from CurrentBranch, which reports heads/<b> for
// a branch shadowed by a same-named tag; the shared-repo form takes a bare name
// from WorktreeList, and a same-named tag must not shadow it. A name beginning
// with '-' must never be read by git as an option (--output=<path> would
// truncate that file when the operator pastes the hint).
func TestWorkAtRiskError_RecoveryCommand(t *testing.T) {
	const branchWork, tagWork = "BRANCHWORK", "TAGWORK"
	for _, path := range []string{"worktree", "shared repo"} {
		for _, name := range []string{"plain", "same-named tag", "dash-leading"} {
			t.Run(path+"/"+name, func(t *testing.T) {
				dir := t.TempDir()
				victim := filepath.Join(t.TempDir(), "victim")
				if err := os.WriteFile(victim, []byte("precious\n"), 0644); err != nil {
					t.Fatalf("write victim: %v", err)
				}
				branch := "polecat/x"
				if name == "dash-leading" {
					branch = "--output=" + victim
				}
				run := func(args ...string) string {
					t.Helper()
					out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...).CombinedOutput()
					if err != nil {
						t.Fatalf("git %v: %v\n%s", args, err, out)
					}
					return strings.TrimSpace(string(out))
				}
				run("init", "-q", "-b", "main")
				run("commit", "-q", "--allow-empty", "-m", "base")
				base := run("rev-parse", "HEAD")
				run("commit", "-q", "--allow-empty", "-m", branchWork)
				run("update-ref", "refs/heads/"+branch, "HEAD")
				run("symbolic-ref", "HEAD", "refs/heads/"+branch)
				if name == "same-named tag" {
					// A commit disjoint from the branch's, so a hint that walks the
					// tag instead of the branch lists the wrong work.
					tagged := run("commit-tree", "-m", tagWork, "-p", base, base+"^{tree}")
					run("tag", branch, tagged)
				}

				risk := &WorkAtRiskError{Polecat: "toast", ClonePath: dir, Unpushed: 1}
				if path == "worktree" {
					got, err := git.NewGit(dir).CurrentBranch()
					if err != nil {
						t.Fatalf("CurrentBranch: %v", err)
					}
					if wantShadow := name == "same-named tag"; wantShadow != strings.HasPrefix(got, "heads/") {
						t.Fatalf("CurrentBranch = %q; the fixture no longer exercises the disambiguated form", got)
					}
					risk.Branch = got
				} else {
					wts, err := git.NewGit(dir).WorktreeList()
					if err != nil || len(wts) == 0 {
						t.Fatalf("WorktreeList = %v, %v", wts, err)
					}
					risk.Branch, risk.RepoPath = wts[0].Branch, dir
				}

				cmd := risk.RecoveryCommand()
				out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
				if err != nil || !strings.Contains(string(out), branchWork) || strings.Contains(string(out), tagWork) {
					t.Fatalf("recovery command %q must list %s and not %s: %v\n%s", cmd, branchWork, tagWork, err, out)
				}
				if got, err := os.ReadFile(victim); err != nil || string(got) != "precious\n" {
					t.Fatalf("recovery command %q modified the victim file: %q (err %v)", cmd, got, err)
				}
			})
		}
	}
}

// TestRemoveWith_MissingWorktreeOnBareRepoHintRunsInTheBareRepo pins the
// production layout, where the shared repo is <rig>/.repo.git and has no work
// dir: the refusal must name that repo and its recovery command must list the
// stranded commit from it, not run inside the worktree that is gone.
func TestRemoveWith_MissingWorktreeOnBareRepoHintRunsInTheBareRepo(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)
	bare := filepath.Join(mgr.rig.Path, ".repo.git")
	for _, args := range [][]string{
		// Auto-gc and maintenance detach and write into the repos while t.TempDir
		// is being removed, which fails the cleanup.
		{"-C", mayorRig, "config", "gc.auto", "0"},
		{"-C", mayorRig, "config", "maintenance.auto", "false"},
		{"clone", "--bare", mayorRig, bare},
		{"-C", bare, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"},
		{"-C", bare, "config", "gc.auto", "0"},
		{"-C", bare, "config", "maintenance.auto", "false"},
		{"-C", bare, "fetch", "origin"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	p, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	commitInWorktree(t, p.ClonePath, "work.txt", "stranded bare-repo work")
	if err := os.RemoveAll(p.ClonePath); err != nil {
		t.Fatalf("remove worktree: %v", err)
	}

	err = mgr.RemoveWith("toast", RemoveOptions{Force: true})
	var risk *WorkAtRiskError
	if !errors.As(err, &risk) {
		t.Fatalf("RemoveWith err = %v, want *WorkAtRiskError", err)
	}
	if risk.RepoPath != bare {
		t.Errorf("RepoPath = %q, want the bare repo %q", risk.RepoPath, bare)
	}
	if !strings.Contains(risk.Error(), "shared repo") {
		t.Errorf("Error() should say the commits live in the shared repo: %v", risk)
	}
	out, runErr := exec.Command("sh", "-c", risk.RecoveryCommand()).CombinedOutput()
	if runErr != nil || !strings.Contains(string(out), "stranded bare-repo work") {
		t.Fatalf("recovery command %q must list the stranded commit: %v\n%s", risk.RecoveryCommand(), runErr, out)
	}
}

func TestAddWithOptions_IndexesTheNewWorktree(t *testing.T) {
	mgr, _ := setupCanonicalBranchManagerTest(t)
	var indexed []string
	prev := ensureCodegraphIndex
	ensureCodegraphIndex = func(worktreePath, _, _ string) error {
		indexed = append(indexed, worktreePath)
		return nil
	}
	t.Cleanup(func() { ensureCodegraphIndex = prev })

	p, err := mgr.AddWithOptions("toast", AddOptions{})
	if err != nil {
		t.Fatalf("AddWithOptions: %v", err)
	}
	if len(indexed) != 1 || indexed[0] != p.ClonePath {
		t.Errorf("indexed = %q, want only %q", indexed, p.ClonePath)
	}
}

// bd's dial errors other than "connection refused" (i/o timeout, no route to
// host) carry no marker isDoltConfigError matches except bd's "The Dolt server
// may not be running" diagnosis. The error must keep it after bd's `bd dolt
// start` advice is rewritten, or the health check retries for ~2 minutes. gt
// pins BEADS_DOLT_AUTO_START=0, so the auto-start-disabled wording is the one
// bd actually prints.
func TestIsDoltConfigError_NonRefusedBdDialError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a sh mock bd")
	}
	dial := "Error: failed to open database: Dolt server unreachable at 127.0.0.1:3307: dial tcp 127.0.0.1:3307: i/o timeout\n\n"
	tests := []struct{ name, stderr string }{
		{"auto-start disabled", dial + "Dolt server auto-start is disabled (dolt.auto-start: false).\nStart the server manually:\n  bd dolt start\n"},
		{"auto-start enabled", dial + "The Dolt server may not be running. Try:\n  bd dolt start    # Start a local server\n  gt dolt start    # If using an orchestrator\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			binDir := t.TempDir()
			script := "#!/bin/sh\ncat >&2 <<'EOF'\n" + tt.stderr + "EOF\nexit 1\n"
			if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(script), 0755); err != nil {
				t.Fatalf("write mock bd: %v", err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			_, err := beads.New(t.TempDir()).Show("gt-abc")
			if err == nil {
				t.Fatal("Show succeeded against a failing mock bd")
			}
			if strings.Contains(err.Error(), "bd dolt start") {
				t.Errorf("error still advises bd dolt start: %v", err)
			}
			if !isDoltConfigError(err) {
				t.Errorf("isDoltConfigError(%v) = false, want true (would retry ~2 min instead of failing fast)", err)
			}
		})
	}
}

// A review-dispatch record is for one life of a polecat name: nuking it, or
// giving the name or the idle polecat new work, drops the record.
func TestReviewDispatchRecordDroppedWithPolecat(t *testing.T) {
	mgr, mayorRig := setupCanonicalBranchManagerTest(t)
	useBareOrigin(t, mayorRig)
	record := filepath.Join(mgr.rig.Path, ".runtime", "review-dispatch", "toast.json")

	for _, step := range []struct {
		name string
		run  func() error
	}{
		{"a new polecat takes the name", func() error { _, err := mgr.AddWithOptions("toast", AddOptions{}); return err }},
		{"the idle polecat is reused", func() error {
			_ = git.NewGit(mgr.clonePath("toast")).CleanForce()
			_, err := mgr.ReuseIdlePolecat("toast", AddOptions{HookBead: "gt-next"})
			return err
		}},
		{"the polecat is nuked", func() error { return mgr.RemoveWithOptions("toast", true, true, false) }},
	} {
		if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(record, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := step.run(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if _, err := os.Stat(record); !os.IsNotExist(err) {
			t.Errorf("%s: the record is still there (stat err %v)", step.name, err)
		}
	}
}
