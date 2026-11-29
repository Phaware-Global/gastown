package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/git"
	"github.com/steveyegge/gastown/internal/polecat"
)

func TestReviewDispatchRecord(t *testing.T) {
	const target = "gastown/polecats/toast"
	stubReviewPRHead(t, "abc123")
	want := reviewDispatch{Bead: "gt-fix", PR: 7, Branch: "polecat/nux/gt-1@abc", Polecat: "gastown/toast", Head: "abc123"}
	read := func(t *testing.T, town string) *reviewDispatch {
		t.Helper()
		got, err := readReviewDispatch(town, "gastown", "toast")
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		return got
	}
	record := func(t *testing.T, town, agent string, pr int, branch string) {
		t.Helper()
		if err := recordReviewDispatch(town, agent, "gt-fix", pr, branch); err != nil {
			t.Fatalf("record: %v", err)
		}
	}
	t.Setenv("GT_PROXY_IDENTITY", "")

	tests := []struct {
		name   string
		agent  string
		pr     int
		branch string
		want   bool
	}{
		{name: "a review-fix dispatch is recorded", agent: target, pr: 7, branch: want.Branch, want: true},
		{name: "a dispatch with no PR is not", agent: target, branch: want.Branch},
		{name: "a dispatch with no branch is not", agent: target, pr: 7},
		{name: "a crew target is not", agent: "gastown/crew/toast", pr: 7, branch: want.Branch},
		{name: "the mayor is not", agent: "mayor/", pr: 7, branch: want.Branch},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			town := t.TempDir()
			record(t, town, tt.agent, tt.pr, tt.branch)
			got := read(t, town)
			if !tt.want {
				if got != nil {
					t.Fatalf("recorded %+v", *got)
				}
				return
			}
			checkReviewDispatch(t, got, want)
		})
	}

	t.Run("a later ordinary dispatch drops the record", func(t *testing.T) {
		town := t.TempDir()
		record(t, town, target, 7, want.Branch)
		record(t, town, target, 0, "")
		if got := read(t, town); got != nil {
			t.Fatalf("still recorded: %+v", *got)
		}
	})

	// Wherever the bead goes next, every earlier grant for it ends.
	for _, next := range []string{"gastown/polecats/nux", "other/polecats/toast", "gastown/crew/max", "mayor/"} {
		t.Run("a later dispatch of the bead to "+next+" revokes the grant", func(t *testing.T) {
			town := t.TempDir()
			record(t, town, target, 7, want.Branch)
			if err := recordReviewDispatch(town, "gastown/polecats/furiosa", "gt-else", 8, "b"); err != nil {
				t.Fatalf("record: %v", err)
			}
			record(t, town, next, 0, "")
			if got := read(t, town); got != nil {
				t.Errorf("still recorded: %+v", *got)
			}
			if got, err := readReviewDispatch(town, "gastown", "furiosa"); err != nil || got == nil {
				t.Errorf("another bead's record was dropped (err %v)", err)
			}
		})
	}

	t.Run("an unreadable PR leaves no record", func(t *testing.T) {
		town := t.TempDir()
		record(t, town, target, 7, want.Branch)
		readable := reviewPRHead
		defer func() { reviewPRHead = readable }()
		reviewPRHead = func(string, int) (git.PRHead, error) { return git.PRHead{}, errors.New("gh unavailable") }
		if err := recordReviewDispatch(town, target, "gt-fix", 7, want.Branch); err == nil {
			t.Fatal("recorded a dispatch without the PR head")
		}
		if got := read(t, town); got != nil {
			t.Fatalf("still recorded: %+v", *got)
		}
	})

	t.Run("one polecat's record is no use to another", func(t *testing.T) {
		town := t.TempDir()
		record(t, town, target, 7, want.Branch)
		rig := filepath.Join(town, "gastown")
		data, err := os.ReadFile(polecat.ReviewDispatchPath(rig, "toast"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(polecat.ReviewDispatchPath(rig, "nux"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := readReviewDispatch(town, "gastown", "nux"); err == nil {
			t.Fatalf("nux read %+v", got)
		}
	})

	t.Run("a proxied caller cannot write one", func(t *testing.T) {
		town := t.TempDir()
		t.Setenv("GT_PROXY_IDENTITY", "gastown/toast")
		if err := recordReviewDispatch(town, target, "gt-fix", 7, want.Branch); err == nil {
			t.Fatal("a proxied caller recorded a dispatch")
		}
		if got := read(t, town); got != nil {
			t.Fatalf("recorded %+v", *got)
		}
	})

	// A proxied agent can make bd export issues to a path it chooses.
	t.Run("a file that is not a record is refused", func(t *testing.T) {
		town := t.TempDir()
		record(t, town, target, 7, want.Branch)
		path := filepath.Join(town, "gastown", ".runtime", "review-dispatch", "toast.json")
		line := `{"id":"gt-x","review_bead":"gt-fix","review_pr":9,"review_branch":"other"}`
		if err := os.WriteFile(path, []byte(line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := readReviewDispatch(town, "gastown", "toast"); err == nil {
			t.Fatalf("read %+v from an export line", got)
		}
	})
}

// gt sling writes the record gt done later publishes by.
func TestSlingRecordsReviewDispatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script bd stub")
	}
	// A town with the gastown rig, and a bd that reports an open bead.
	town := setupHookedBeadTown(t)
	writeBDStub(t, filepath.Join(town, "bin"), `#!/bin/sh
case " $* " in
  *" show "*) echo '[{"title":"Test issue","status":"open","assignee":"","description":""}]' ;;
esac
`, "")
	for key, value := range map[string]string{
		"GT_CREW": "", "GT_POLECAT": "", "TMUX_PANE": "", "GT_PROXY_IDENTITY": "",
		"GT_TEST_SKIP_HOOK_VERIFY":      "1",
		"GT_TEST_ATTACHED_MOLECULE_LOG": filepath.Join(town, "mol.log"),
	} {
		t.Setenv(key, value)
	}

	prevResolve := resolveTargetAgentFn
	prevDryRun, prevNoConvoy, prevNoMerge, prevBoot := slingDryRun, slingNoConvoy, slingNoMerge, slingNoBoot
	prevPR, prevBranch, prevRaw := slingPR, slingBranchOverride, slingHookRawBead
	t.Cleanup(func() {
		resolveTargetAgentFn = prevResolve
		slingDryRun, slingNoConvoy, slingNoMerge, slingNoBoot = prevDryRun, prevNoConvoy, prevNoMerge, prevBoot
		slingPR, slingBranchOverride, slingHookRawBead = prevPR, prevBranch, prevRaw
	})
	resolveTargetAgentFn = func(string) (string, string, string, error) {
		return "gastown/polecats/toast", "", town, nil
	}
	slingDryRun, slingNoConvoy, slingNoMerge, slingNoBoot = false, true, true, true
	slingPR, slingBranchOverride, slingHookRawBead = 7, "polecat/nux/gt-1@abc", true
	stubReviewPRHead(t, "abc123")

	// A review fix to a running polecat restarts its session.
	prevPrepare, prevStop, prevStart := prepareReviewFixRestartFn, stopPolecatForRestartFn, startPolecatSessionFn
	t.Cleanup(func() {
		prepareReviewFixRestartFn, stopPolecatForRestartFn, startPolecatSessionFn = prevPrepare, prevStop, prevStart
	})
	prepareReviewFixRestartFn = func(string, string, string, bool) (*SpawnedPolecatInfo, error) {
		return &SpawnedPolecatInfo{RigName: "gastown", PolecatName: "toast"}, nil
	}
	stopPolecatForRestartFn = func(*SpawnedPolecatInfo) error { return nil }
	startPolecatSessionFn = func(*SpawnedPolecatInfo) (string, error) { return "", nil }

	if err := runSling(nil, []string{"gt-test123", "gastown/polecats/toast"}); err != nil {
		t.Fatalf("runSling: %v", err)
	}
	got, err := readReviewDispatch(town, "gastown", "toast")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	checkReviewDispatch(t, got, reviewDispatch{Bead: "gt-test123", PR: 7, Branch: "polecat/nux/gt-1@abc", Polecat: "gastown/toast", Head: "abc123"})
}

// stubReviewPRHead makes every PR looked up at dispatch have the given head.
func stubReviewPRHead(t *testing.T, sha string) {
	t.Helper()
	prev := reviewPRHead
	t.Cleanup(func() { reviewPRHead = prev })
	reviewPRHead = func(string, int) (git.PRHead, error) { return git.PRHead{SHA: sha, State: "OPEN"}, nil }
}

// checkReviewDispatch compares a record, apart from when it was issued, which
// must be recent.
func checkReviewDispatch(t *testing.T, got *reviewDispatch, want reviewDispatch) {
	t.Helper()
	if got == nil {
		t.Fatal("nothing recorded")
	}
	if age := time.Since(got.Issued); age < 0 || age > time.Minute {
		t.Errorf("issued %s ago", age)
	}
	want.Issued = got.Issued
	if *got != want {
		t.Fatalf("recorded %+v, want %+v", *got, want)
	}
}

// The record is only as good as a proxied agent's inability to run gt sling.
// The proxy runs its commands with GT_ROLE=polecat (internal/proxy).
func TestProxiedPolecatCannotSling(t *testing.T) {
	t.Setenv(EnvGTRole, "polecat")
	t.Setenv("GT_POLECAT", "toast")
	err := runSling(nil, []string{"gt-test123", "gastown/polecats/toast"})
	if err == nil || !strings.Contains(err.Error(), "polecats cannot sling") {
		t.Fatalf("runSling = %v, want the polecat refusal", err)
	}
}

// Batch, scheduler and convoy dispatch go through executeSling. It too must
// replace what an earlier dispatch recorded for the polecat it hooks.
func TestExecuteSlingClearsReviewDispatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script bd stub")
	}
	town := setupHookedBeadTown(t)
	writeBDStub(t, filepath.Join(town, "bin"), `#!/bin/sh
case " $* " in
  *" show "*) echo '[{"title":"Test issue","status":"open","assignee":"","description":""}]' ;;
esac
`, "")
	t.Setenv("GT_PROXY_IDENTITY", "")
	t.Setenv("GT_TEST_ATTACHED_MOLECULE_LOG", filepath.Join(town, "mol.log"))

	prevSpawn, prevHook, prevStart := spawnPolecatForSling, hookBeadWithRetryWithTownRootFn, startPolecatSessionFn
	t.Cleanup(func() {
		spawnPolecatForSling, hookBeadWithRetryWithTownRootFn, startPolecatSessionFn = prevSpawn, prevHook, prevStart
	})
	spawnPolecatForSling = func(rigName string, _ SlingSpawnOptions) (*SpawnedPolecatInfo, error) {
		return &SpawnedPolecatInfo{RigName: rigName, PolecatName: "toast", ClonePath: town}, nil
	}
	hookBeadWithRetryWithTownRootFn = func(string, string, string, string) error { return nil }
	startPolecatSessionFn = func(*SpawnedPolecatInfo) (string, error) { return "", nil }

	record := filepath.Join(town, "gastown", ".runtime", "review-dispatch", "toast.json")
	if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := executeSling(SlingParams{BeadID: "gt-test123", RigName: "gastown", TownRoot: town, NoConvoy: true}); err != nil {
		t.Fatalf("executeSling: %v", err)
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatalf("the earlier record outlived the dispatch (stat err %v)", err)
	}
}

// The sling holds its lock while it records, so a stalled gh must not hold it.
func TestReviewDispatchStalledGh(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script gh stub")
	}
	t.Setenv("GT_PROXY_IDENTITY", "")
	town := t.TempDir()
	if err := os.MkdirAll(filepath.Join(town, "gastown", "mayor", "rig"), 0o755); err != nil {
		t.Fatal(err)
	}
	// gh answers long after the deadline; its child keeps the output open.
	bin := t.TempDir()
	stub := "#!/bin/sh\nsleep 20\necho '{\"headRefName\":\"b\",\"headRefOid\":\"abc\",\"state\":\"OPEN\"}'\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	prev := git.PRHeadTimeout
	t.Cleanup(func() { git.PRHeadTimeout = prev })
	git.PRHeadTimeout = 200 * time.Millisecond

	start := time.Now()
	if err := recordReviewDispatch(town, "gastown/polecats/toast", "gt-fix", 7, "b"); err == nil {
		t.Error("recorded a dispatch from a stalled gh")
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Errorf("waited %s for gh", took)
	}
	if got, err := readReviewDispatch(town, "gastown", "toast"); err != nil || got != nil {
		t.Errorf("granted %+v (err %v)", got, err)
	}
}

// The proxy refuses to write a grant, but revoking only removes authority, so a
// proxied re-dispatch must still end the earlier ones.
func TestProxiedDispatchRevokes(t *testing.T) {
	stubReviewPRHead(t, "abc123")
	t.Setenv("GT_PROXY_IDENTITY", "")
	town := t.TempDir()
	for name, bead := range map[string]string{"toast": "gt-fix", "nux": "gt-else"} {
		if err := recordReviewDispatch(town, "gastown/polecats/"+name, bead, 7, "b"); err != nil {
			t.Fatalf("record: %v", err)
		}
	}
	t.Setenv("GT_PROXY_IDENTITY", "gastown/max")
	if err := recordReviewDispatch(town, "gastown/polecats/nux", "gt-fix", 7, "b"); err == nil {
		t.Error("a proxied caller recorded a dispatch")
	}
	for _, name := range []string{"toast", "nux"} {
		if got, err := readReviewDispatch(town, "gastown", name); err != nil || got != nil {
			t.Errorf("%s still holds %+v (err %v)", name, got, err)
		}
	}
}

// A proxied dispatch with no grant to write has nothing to warn about.
func TestProxiedDispatchWithoutGrantIsQuiet(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script bd stub")
	}
	town := setupHookedBeadTown(t)
	writeBDStub(t, filepath.Join(town, "bin"), `#!/bin/sh
case " $* " in
  *" show "*) echo '[{"title":"Test issue","status":"open","assignee":"","description":""}]' ;;
esac
`, "")
	t.Setenv("GT_PROXY_IDENTITY", "gastown/max")
	t.Setenv("GT_TEST_ATTACHED_MOLECULE_LOG", filepath.Join(town, "mol.log"))

	for _, target := range []string{"gastown/crew/max", "mayor/", "gastown/polecats/toast"} {
		var err error
		var stderr string
		stdout := captureStdout(t, func() {
			stderr = captureStderr(t, func() {
				err = storeDispatchFields(town, target, "gt-test123", beadFieldUpdates{Dispatcher: "gastown/crew/max"})
			})
		})
		if err != nil {
			t.Fatalf("%s: %v", target, err)
		}
		if out := stdout + stderr; strings.Contains(out, "will not be published") {
			t.Errorf("%s: warned about publishing:\n%s", target, out)
		}
	}
}
