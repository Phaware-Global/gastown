package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/scheduler/capacity"
)

// reviewFixTown is a town whose bd stub reports an open bead and logs every
// call, with the sling seams replaced and all sling flags restored afterwards.
type reviewFixTown struct {
	root, bdLog, fieldsLog string

	events  []string
	started []*SpawnedPolecatInfo
}

func newReviewFixTown(t *testing.T) *reviewFixTown {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("bd stub needs a POSIX shell")
	}
	town := &reviewFixTown{root: t.TempDir()}
	town.bdLog = filepath.Join(town.root, "bd.log")
	town.fieldsLog = filepath.Join(town.root, "fields.log")
	for _, dir := range []string{"mayor/rig", "gastown/mayor/rig", ".beads", "bin"} {
		if err := os.MkdirAll(filepath.Join(town.root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{
		"mayor/town.json":     `{"version":1}`,
		".beads/routes.jsonl": `{"prefix":"gt-","path":"."}` + "\n",
	} {
		if err := os.WriteFile(filepath.Join(town.root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rigs := &config.RigsConfig{Version: 1, Rigs: map[string]config.RigEntry{
		"gastown": {GitURL: "git@github.com:test/gastown.git", AddedAt: time.Now(), BeadsConfig: &config.BeadsConfig{Repo: "local", Prefix: "gt-"}},
	}}
	if err := config.SaveRigsConfig(filepath.Join(town.root, "mayor", "rigs.json"), rigs); err != nil {
		t.Fatal(err)
	}
	writeBDStub(t, filepath.Join(town.root, "bin"), `#!/bin/sh
echo "$*" >> "`+town.bdLog+`"
for arg in "$@"; do
  case "$arg" in
    show) echo '[{"id":"gt-abc123","title":"Test issue","status":"open","assignee":"","description":""}]'; exit 0 ;;
    list) echo '[]'; exit 0 ;;
    create) echo '{"id":"gt-ctx1","title":"ctx","status":"open"}'; exit 0 ;;
  esac
done
exit 0
`, "")
	t.Setenv("PATH", filepath.Join(town.root, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(EnvGTRole, "mayor")
	t.Setenv("GT_POLECAT", "")
	t.Setenv("GT_CREW", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("GT_TEST_NO_NUDGE", "1")
	t.Setenv("GT_TEST_ATTACHED_MOLECULE_LOG", town.fieldsLog)
	t.Chdir(filepath.Join(town.root, "mayor", "rig"))

	noConvoy, noBoot, raw, resume, pr, branch, vars := slingNoConvoy, slingNoBoot, slingHookRawBead, slingResumeBranch, slingPR, slingBranchOverride, slingVars
	spawn, resolve, start := spawnPolecatForSling, resolveTargetAgentFn, startPolecatSessionFn
	hook, hookTown, rollback := hookBeadWithRetryFn, hookBeadWithRetryWithTownRootFn, rollbackSlingArtifactsFn
	prepare, stop, unhook := prepareReviewFixRestartFn, stopPolecatForRestartFn, unhookSlungBeadFn
	store := storeFieldsInBeadFn
	t.Cleanup(func() {
		slingNoConvoy, slingNoBoot, slingHookRawBead, slingResumeBranch, slingPR, slingBranchOverride, slingVars = noConvoy, noBoot, raw, resume, pr, branch, vars
		spawnPolecatForSling, resolveTargetAgentFn, startPolecatSessionFn = spawn, resolve, start
		hookBeadWithRetryFn, hookBeadWithRetryWithTownRootFn, rollbackSlingArtifactsFn = hook, hookTown, rollback
		prepareReviewFixRestartFn, stopPolecatForRestartFn, unhookSlungBeadFn = prepare, stop, unhook
		storeFieldsInBeadFn = store
	})
	slingNoConvoy, slingNoBoot, slingHookRawBead = true, true, true
	slingResumeBranch, slingPR, slingBranchOverride, slingVars = "", 0, "", nil

	spawnPolecatForSling = func(rig string, _ SlingSpawnOptions) (*SpawnedPolecatInfo, error) {
		return &SpawnedPolecatInfo{RigName: rig, PolecatName: "Toast", ClonePath: filepath.Join(town.root, "clone")}, nil
	}
	startPolecatSessionFn = func(s *SpawnedPolecatInfo) (string, error) {
		town.events = append(town.events, "start")
		town.started = append(town.started, s)
		return "%9", nil
	}
	hookBeadWithRetryFn = func(string, string, string) error {
		town.events = append(town.events, "hook")
		return nil
	}
	hookBeadWithRetryWithTownRootFn = func(string, string, string, string) error { return nil }
	rollbackSlingArtifactsFn = func(*SpawnedPolecatInfo, string, string, string) {}
	return town
}

func (town *reviewFixTown) read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

var reviewFixDispatches = []struct {
	name         string
	resume       string
	reviewPR     int
	reviewBranch string
	trusted      bool
	recorded     string // what a later restart reads off the bead
}{
	{name: "resume branch (--pr, --branch)", resume: "polecat/a/x", trusted: true, recorded: "resume_branch=polecat/a/x"},
	{name: "review PR", reviewPR: 7, trusted: true, recorded: "review_pr: 7"},
	{name: "review branch", reviewBranch: "polecat/a/x", trusted: true, recorded: "review_branch: polecat/a/x"},
	{name: "ordinary work"},
}

func TestSlingToRigStartsReviewFixesWithTrustedHooks(t *testing.T) {
	for _, tt := range reviewFixDispatches {
		t.Run(tt.name, func(t *testing.T) {
			town := newReviewFixTown(t)
			slingResumeBranch, slingPR, slingBranchOverride = tt.resume, tt.reviewPR, tt.reviewBranch
			if err := runSling(nil, []string{"gt-abc123", "gastown"}); err != nil {
				t.Fatal(err)
			}
			if len(town.started) != 1 || town.started[0].reviewFix != tt.trusted {
				t.Fatalf("started = %+v, want one session with reviewFix = %v", town.started, tt.trusted)
			}
			if got := town.read(t, town.fieldsLog); !strings.Contains(got, tt.recorded) {
				t.Errorf("bead fields = %q, want %q", got, tt.recorded)
			}
		})
	}
}

func TestScheduledDispatchStartsReviewFixesWithTrustedHooks(t *testing.T) {
	for _, tt := range reviewFixDispatches {
		t.Run(tt.name, func(t *testing.T) {
			town := newReviewFixTown(t)
			result, err := dispatchSingleBead(capacity.PendingBead{
				ID: "gt-ctx1", WorkBeadID: "gt-abc123", TargetRig: "gastown",
				Context: &capacity.SlingContextFields{
					WorkBeadID: "gt-abc123", TargetRig: "gastown", HookRawBead: true,
					ResumeBranch: tt.resume, ReviewPR: tt.reviewPR, ReviewBranch: tt.reviewBranch,
				},
			}, town.root, "")
			if err != nil {
				t.Fatal(err)
			}
			if !result.Success || len(town.started) != 1 || town.started[0].reviewFix != tt.trusted {
				t.Fatalf("started = %+v, want one session with reviewFix = %v", town.started, tt.trusted)
			}
			if got := town.read(t, town.fieldsLog); !strings.Contains(got, tt.recorded) {
				t.Errorf("bead fields = %q, want %q", got, tt.recorded)
			}
		})
	}
}

func TestSchedulingKeepsTheReviewFlags(t *testing.T) {
	town := newReviewFixTown(t)
	settings := config.NewTownSettings()
	max := 3
	settings.Scheduler = &capacity.SchedulerConfig{MaxPolecats: &max}
	if err := config.SaveTownSettings(config.TownSettingsPath(town.root), settings); err != nil {
		t.Fatal(err)
	}
	slingPR, slingBranchOverride = 7, "polecat/a/x"
	if err := runSling(nil, []string{"gt-abc123", "gastown"}); err != nil {
		t.Fatal(err)
	}
	got := town.read(t, town.bdLog)
	for _, want := range []string{`"review_pr":7`, `"review_branch":"polecat/a/x"`} {
		if !strings.Contains(got, want) {
			t.Errorf("sling context lacks %s:\n%s", want, got)
		}
	}
}

func TestReviewFixToAnExistingPolecatRestartsIt(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name                      string
		resume                    string
		reviewPR                  int
		self                      bool
		refuse, stopErr, startErr error
		storeErr, hookErr         error
		formulaFails              bool
		wantEvents                []string
		wantErr                   string
	}{
		{name: "review PR", reviewPR: 7, wantEvents: []string{"stop", "hook", "start"}},
		{name: "resume branch", resume: "polecat/a/x", wantEvents: []string{"stop", "hook", "start"}},
		{name: "ordinary work keeps its session", wantEvents: []string{"hook"}},
		{name: "cannot restart", reviewPR: 7, refuse: boom, wantErr: "boom"},
		{name: "own session", reviewPR: 7, self: true, wantErr: "own session"},
		{name: "stop fails", reviewPR: 7, stopErr: boom, wantEvents: []string{"stop"}, wantErr: "boom"},
		{name: "cannot record", reviewPR: 7, storeErr: boom, wantEvents: []string{"stop", "hook", "unhook", "start"}, wantErr: "boom"},
		{name: "hook fails", reviewPR: 7, hookErr: boom, wantEvents: []string{"stop", "hook", "start"}, wantErr: "boom"},
		{name: "formula fails", reviewPR: 7, formulaFails: true, wantErr: "formula"},
		{name: "start fails", reviewPR: 7, startErr: boom, wantEvents: []string{"stop", "hook", "start", "unhook"}, wantErr: "boom"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			town := newReviewFixTown(t)
			slingResumeBranch, slingPR = tt.resume, tt.reviewPR
			if tt.self {
				t.Setenv("TMUX_PANE", "%1")
			}
			resolveTargetAgentFn = func(string) (string, string, string, error) {
				return "gastown/polecats/toast", "%1", filepath.Join(town.root, "clone"), nil
			}
			prepareReviewFixRestartFn = func(_, agentID, _ string, _ bool) (*SpawnedPolecatInfo, error) {
				return &SpawnedPolecatInfo{RigName: "gastown", PolecatName: "toast", reviewFix: true}, tt.refuse
			}
			stopPolecatForRestartFn = func(*SpawnedPolecatInfo) error {
				town.events = append(town.events, "stop")
				return tt.stopErr
			}
			start := startPolecatSessionFn
			startPolecatSessionFn = func(s *SpawnedPolecatInfo) (string, error) {
				pane, _ := start(s)
				return pane, tt.startErr
			}
			unhookSlungBeadFn = func(string, string) { town.events = append(town.events, "unhook") }
			if tt.hookErr != nil {
				hook := hookBeadWithRetryFn
				hookBeadWithRetryFn = func(a, b, c string) error {
					_ = hook(a, b, c)
					return tt.hookErr
				}
			}
			if tt.formulaFails {
				slingHookRawBead = false
				writeBDStub(t, filepath.Join(town.root, "bin"), `#!/bin/sh
for arg in "$@"; do
  case "$arg" in
    show) echo '[{"id":"gt-abc123","title":"Test issue","status":"open","assignee":"","description":""}]'; exit 0 ;;
    list) echo '[]'; exit 0 ;;
    cook|wisp|formula) echo "no such variable" >&2; exit 1 ;;
  esac
done
exit 0
`, "")
			}
			if tt.storeErr != nil {
				storeFieldsInBeadFn = func(string, beadFieldUpdates) error { return tt.storeErr }
			}

			err := runSling(nil, []string{"gt-abc123", "gastown/polecats/toast"})
			if tt.wantErr == "" && err != nil {
				t.Fatal(err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("error = %v, want it to mention %q", err, tt.wantErr)
			}
			if !slices.Equal(town.events, tt.wantEvents) {
				t.Errorf("events = %v, want %v", town.events, tt.wantEvents)
			}
			for _, s := range town.started {
				if !s.reviewFix {
					t.Errorf("restarted without the trusted hooks: %+v", s)
				}
			}
		})
	}
}

type fakeRigBeads struct {
	issues []*beads.Issue
	err    error
}

func (f fakeRigBeads) List(o beads.ListOptions) ([]*beads.Issue, error) {
	var out []*beads.Issue
	for _, issue := range f.issues {
		if issue.Status == o.Status {
			out = append(out, issue)
		}
	}
	return out, f.err
}

func TestRefuseRestartingABusyPolecat(t *testing.T) {
	holds := func(id, status string) fakeRigBeads {
		return fakeRigBeads{issues: []*beads.Issue{{ID: id, Status: status}}}
	}
	for name, tc := range map[string]struct {
		beads   fakeRigBeads
		force   bool
		refused bool
	}{
		"idle":                    {},
		"holds only this bead":    {beads: holds("gt-new", beads.StatusHooked)},
		"hooked on other work":    {beads: holds("gt-old", beads.StatusHooked), refused: true},
		"working on other work":   {beads: holds("gt-old", "in_progress"), refused: true},
		"forced":                  {beads: holds("gt-old", "in_progress"), force: true},
		"cannot tell if it works": {beads: fakeRigBeads{err: errors.New("down")}, refused: true},
	} {
		err := refuseBusyPolecat(tc.beads, "gastown/polecats/toast", "gt-new", tc.force)
		if (err != nil) != tc.refused {
			t.Errorf("%s: error = %v, want refused = %v", name, err, tc.refused)
		}
	}
}

// An unrecorded review-fix would run the checkout's hooks after a restart.
func TestSpawnedReviewFixThatCannotBeRecordedIsRolledBack(t *testing.T) {
	for name, dispatch := range map[string]func(town *reviewFixTown) error{
		"sling": func(*reviewFixTown) error {
			slingPR = 7
			return runSling(nil, []string{"gt-abc123", "gastown"})
		},
		"scheduled": func(town *reviewFixTown) error {
			_, err := executeSling(SlingParams{BeadID: "gt-abc123", RigName: "gastown", TownRoot: town.root, HookRawBead: true, NoConvoy: true, ReviewPR: 7})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			town := newReviewFixTown(t)
			storeFieldsInBeadFn = func(string, beadFieldUpdates) error { return errors.New("boom") }
			rolledBack := false
			rollbackSlingArtifactsFn = func(*SpawnedPolecatInfo, string, string, string) { rolledBack = true }
			if err := dispatch(town); err == nil || !strings.Contains(err.Error(), "boom") {
				t.Fatalf("error = %v, want the recording failure", err)
			}
			if !rolledBack || len(town.started) != 0 {
				t.Errorf("rolled back = %v, started = %v", rolledBack, town.started)
			}
		})
	}
}

// Sling forces on its own when a bead's holder is dead. That says nothing about
// whether the target polecat may be interrupted.
func TestAutoForceDoesNotRestartABusyPolecat(t *testing.T) {
	town := newReviewFixTown(t)
	writeBDStub(t, filepath.Join(town.root, "bin"), `#!/bin/sh
for arg in "$@"; do
  case "$arg" in
    show) echo '[{"id":"gt-abc123","title":"Test issue","status":"hooked","assignee":"gastown/crew/gone","description":""}]'; exit 0 ;;
    list) echo '[]'; exit 0 ;;
  esac
done
exit 0
`, "")
	dead := isHookedAgentDeadFn
	t.Cleanup(func() { isHookedAgentDeadFn = dead })
	isHookedAgentDeadFn = func(string) bool { return true }
	slingPR = 7
	resolveTargetAgentFn = func(string) (string, string, string, error) {
		return "gastown/polecats/toast", "%1", filepath.Join(town.root, "clone"), nil
	}
	var forced []bool
	prepareReviewFixRestartFn = func(_, _, _ string, force bool) (*SpawnedPolecatInfo, error) {
		forced = append(forced, force)
		return nil, errors.New("busy")
	}
	if err := runSling(nil, []string{"gt-abc123", "gastown/polecats/toast"}); err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("error = %v, want the refusal", err)
	}
	if !slices.Equal(forced, []bool{false}) {
		t.Errorf("force = %v, want only an explicit --force to count", forced)
	}
}

// A restart keeps the agent and account the running session has, unless the
// sling names others.
func TestReviewFixRestartKeepsAgentAndAccount(t *testing.T) {
	for name, tc := range map[string]struct {
		agentFlag, accountFlag   string
		wantAgent, wantConfigDir string
	}{
		"from the running session": {wantAgent: "codex", wantConfigDir: "/accounts/second"},
		"agent flag":               {agentFlag: "gemini", wantAgent: "gemini", wantConfigDir: "/accounts/second"},
		"account flag":             {accountFlag: "third", wantAgent: "codex"},
	} {
		t.Run(name, func(t *testing.T) {
			town := newReviewFixTown(t)
			agent, account, env := slingAgent, slingAccount, polecatSessionEnvFn
			t.Cleanup(func() { slingAgent, slingAccount, polecatSessionEnvFn = agent, account, env })
			slingAgent, slingAccount = tc.agentFlag, tc.accountFlag
			polecatSessionEnvFn = func(_, key string) string {
				return map[string]string{"GT_AGENT": "codex", "CLAUDE_CONFIG_DIR": "/accounts/second"}[key]
			}
			info, err := prepareReviewFixRestartFn(town.root, "gastown/polecats/toast", "gt-abc123", false)
			if err != nil {
				t.Fatal(err)
			}
			if info.agent != tc.wantAgent || info.configDir != tc.wantConfigDir || info.account != tc.accountFlag {
				t.Errorf("agent = %q, configDir = %q, account = %q", info.agent, info.configDir, info.account)
			}
			if tc.wantConfigDir == "" {
				return
			}
			// The kept directory wins over the caller's own account.
			dir, err := info.runtimeConfigDir(filepath.Join(town.root, "mayor", "accounts.json"))
			if err != nil || dir != tc.wantConfigDir {
				t.Errorf("runtime config dir = %q, %v; want %q", dir, err, tc.wantConfigDir)
			}
		})
	}
}
