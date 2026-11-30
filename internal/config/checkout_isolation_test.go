package config

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// Resolved at package init: TestMain later puts a stub claude first on PATH.
var realClaudeBin, errNoClaude = exec.LookPath("claude")

// reviewerTestRig returns a rig whose reviewer role resolves to the given agent.
func reviewerTestRig(t *testing.T, agent *RuntimeConfig) (townRoot, rigPath string) {
	t.Helper()
	townRoot = t.TempDir()
	rigPath = filepath.Join(townRoot, "myrig")
	town := NewTownSettings()
	if agent != nil {
		town.Agents = map[string]*RuntimeConfig{"under-test": agent}
		town.RoleAgents = map[string]string{"reviewer": "under-test", "refinery": "under-test"}
	}
	if err := SaveTownSettings(TownSettingsPath(townRoot), town); err != nil {
		t.Fatal(err)
	}
	if err := SaveRigSettings(RigSettingsPath(rigPath), NewRigSettings()); err != nil {
		t.Fatal(err)
	}
	return townRoot, rigPath
}

func flagValue(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func TestReviewerLaunchArgs(t *testing.T) {
	claude := func(args ...string) *RuntimeConfig {
		return &RuntimeConfig{Provider: "claude", Command: "claude", Args: args}
	}
	operator := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(operator, []byte(`{"mcpServers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		agent   *RuntimeConfig
		wantMCP []string // besides the reviewer's own
	}{
		{"default agent", nil, nil},
		{"custom claude agent", claude("--dangerously-skip-permissions", "--model", "opus"), nil},
		{"agent with its own strict MCP config", claude("--strict-mcp-config", "--mcp-config", operator), []string{operator}},
		{"agent with a non-strict MCP config", claude("--mcp-config", operator), []string{operator}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			townRoot, rigPath := reviewerTestRig(t, tt.agent)
			settings := filepath.Join(rigPath, "reviewer", ".claude", "settings.json")

			rc := ResolveRoleAgentConfig("reviewer", townRoot, rigPath)
			if got := flagValue(rc.Args, "--settings"); got != settings {
				t.Errorf("--settings = %q, want %q", got, settings)
			}
			if got := flagValue(rc.Args, "--setting-sources"); got != "user" {
				t.Errorf("--setting-sources = %q, want user", got)
			}
			want := append(slices.Clone(tt.wantMCP), checkoutMCPConfig())
			got := flagValues(rc.Args, "--mcp-config")
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("--mcp-config = %q, want %q", got, want)
			}
			if !slices.Contains(rc.Args, "--strict-mcp-config") {
				t.Errorf("missing --strict-mcp-config: %q", rc.Args)
			}

			cmd, err := BuildStartupCommandWithAgentOverride(
				map[string]string{"GT_ROLE": "myrig/reviewer"}, rigPath, "the prompt", "")
			if err != nil {
				t.Fatal(err)
			}
			for _, flag := range []string{"--settings ", "--setting-sources user", "--strict-mcp-config"} {
				if n := strings.Count(cmd, flag); n != 1 {
					t.Errorf("%q appears %d times in %s", flag, n, cmd)
				}
			}
		})
	}
}

func TestRefineryLaunchArgs(t *testing.T) {
	townRoot, rigPath := reviewerTestRig(t, nil)
	settings := filepath.Join(rigPath, "refinery", ".claude", "settings.json")

	rc := ResolveRoleAgentConfig("refinery", townRoot, rigPath)
	if got := flagValue(rc.Args, "--settings"); got != settings {
		t.Errorf("--settings = %q, want %q", got, settings)
	}
	if got := flagValue(rc.Args, "--setting-sources"); got != "user" {
		t.Errorf("--setting-sources = %q, want user", got)
	}
	if got := flagValue(rc.Args, "--mcp-config"); got != checkoutMCPConfig() {
		t.Errorf("--mcp-config = %q, want %q", got, checkoutMCPConfig())
	}
	if !slices.Contains(rc.Args, "--strict-mcp-config") {
		t.Errorf("missing --strict-mcp-config: %q", rc.Args)
	}
}

// A respawn resolves its command outside BuildStartupCommand, so it needs the
// same flags and the same refusals, with and without an agent override.
func TestPRCheckoutRuntimeConfig(t *testing.T) {
	_, rigPath := reviewerTestRig(t, nil)
	for _, role := range []string{"reviewer", "refinery"} {
		for _, override := range []string{"", "claude"} {
			rc, err := PRCheckoutRuntimeConfig(role, rigPath, override)
			if err != nil {
				t.Fatalf("%s, override %q: %v", role, override, err)
			}
			if got := flagValue(rc.Args, "--setting-sources"); got != "user" {
				t.Errorf("%s, override %q: --setting-sources = %q, want user", role, override, got)
			}
			if got, want := flagValue(rc.Args, "--settings"), filepath.Join(rigPath, role, ".claude", "settings.json"); got != want {
				t.Errorf("%s, override %q: --settings = %q, want %q", role, override, got, want)
			}
		}
		if _, err := PRCheckoutRuntimeConfig(role, rigPath, "codex"); err == nil || !strings.Contains(err.Error(), "not Claude Code") {
			t.Errorf("%s with codex: err = %v, want a refusal", role, err)
		}
	}
	if _, err := PRCheckoutRuntimeConfig("refinery", "", ""); err == nil {
		t.Error("no rig path: want a refusal")
	}
}

// Only roles that run in a PR checkout are isolated; the rest keep their
// project settings.
func TestOtherRolesKeepProjectSettings(t *testing.T) {
	townRoot, rigPath := reviewerTestRig(t, nil)
	for _, role := range []string{"polecat", "crew", "witness"} {
		rc := ResolveRoleAgentConfig(role, townRoot, rigPath)
		if slices.Contains(rc.Args, "--setting-sources") || slices.Contains(rc.Args, "--strict-mcp-config") {
			t.Errorf("%s: unexpected isolation flags %q", role, rc.Args)
		}
	}
}

func TestReviewerStartRefused(t *testing.T) {
	claude := func(args ...string) *RuntimeConfig {
		return &RuntimeConfig{Provider: "claude", Command: "claude", Args: args}
	}
	tests := []struct {
		name  string
		agent *RuntimeConfig
		want  string
	}{
		{"project source", claude("--setting-sources", "user,project"), "setting source"},
		{"local source, = form", claude("--setting-sources=local"), "setting source"},
		{"own settings file", claude("--settings", ".claude/settings.json"), "--settings"},
		{"own settings, = form", claude("--settings=.claude/settings.json"), "--settings"},
		{"relative MCP config", claude("--strict-mcp-config", "--mcp-config", ".mcp.json"), "--mcp-config"},
		{"second relative MCP config", claude("--mcp-config", "/etc/a.json", ".mcp.json"), "--mcp-config"},
		{"relative plugin dir", claude("--plugin-dir", "plugins"), "--plugin-dir"},
		{"end of flags", claude("--"), `"--"`},
		{"relative binary", &RuntimeConfig{Provider: "claude", Command: "./claude"}, "command"},
		{"relative config dir", &RuntimeConfig{Provider: "claude", Command: "claude", Env: map[string]string{"CLAUDE_CONFIG_DIR": ".claude"}}, "CLAUDE_CONFIG_DIR"},
		{"agent not on PATH", &RuntimeConfig{Provider: "claude", Command: "no-such-claude"}, "absolute path"},
		{"not claude", &RuntimeConfig{Provider: "codex", Command: "codex"}, "not Claude Code"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, rigPath := reviewerTestRig(t, tt.agent)
			cmd, err := BuildStartupCommandWithAgentOverride(
				map[string]string{"GT_ROLE": "myrig/reviewer"}, rigPath, "p", "")
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want one naming %s (command %q)", err, tt.want, cmd)
			}
		})
	}
}

// The reviewer settings file is the one --settings value accepted, so a
// relative one would be read from the checkout.
func TestVerifyCheckoutIsolationSettingsPath(t *testing.T) {
	for _, tt := range []struct {
		settings string
		refused  bool
	}{
		{filepath.Join(t.TempDir(), "settings.json"), false},
		{"myrig/reviewer/.claude/settings.json", true},
		{".claude/settings.json", true},
		{"", true},
	} {
		rc := &RuntimeConfig{Provider: "claude", Command: filepath.Join(t.TempDir(), "claude")}
		rc.Args = addCheckoutIsolationFlags(nil, tt.settings)
		err := verifyCheckoutIsolation(rc, nil, tt.settings)
		if refused := err != nil; refused != tt.refused {
			t.Errorf("settings %q: err = %v, want refused = %v", tt.settings, err, tt.refused)
		}
	}
}

// A bare tool name is looked up from the checkout, where a version-manager shim
// reads the PR author's configuration.
func TestReviewerToolsPinned(t *testing.T) {
	var cfg struct {
		MCPServers map[string]struct {
			Command string
			Args    []string
		}
	}
	if err := json.Unmarshal([]byte(checkoutMCPConfig()), &cfg); err != nil {
		t.Fatal(err)
	}
	cg, ok := cfg.MCPServers["codegraph"]
	if !ok || len(cfg.MCPServers) != 1 || !filepath.IsAbs(cg.Command) {
		t.Errorf("MCP config = %s, want codegraph alone with an absolute command", checkoutMCPConfig())
	}

	townRoot, _ := reviewerTestRig(t, nil)
	// A physical path, so the checkout is listed under one spelling.
	townRoot, err := filepath.EvalSymlinks(townRoot)
	if err != nil {
		t.Fatal(err)
	}
	rigPath := filepath.Join(townRoot, "myrig")
	checkout := filepath.Join(rigPath, "reviewer", "rig")
	// Respawns take their command and env from the resolved config alone.
	t.Setenv("MISE_IGNORED_CONFIG_PATHS", "")
	rc := ResolveRoleAgentConfig("reviewer", townRoot, rigPath)
	if !filepath.IsAbs(rc.Command) || !slices.Contains(filepath.SplitList(rc.Env["MISE_IGNORED_CONFIG_PATHS"]), checkout) {
		t.Errorf("resolved command %q, mise ignore %q", rc.Command, rc.Env["MISE_IGNORED_CONFIG_PATHS"])
	}
	for _, tt := range []struct{ inherited, want string }{
		{"", checkout},
		{"/etc/mise", "/etc/mise" + string(os.PathListSeparator) + checkout},
	} {
		t.Setenv("MISE_IGNORED_CONFIG_PATHS", tt.inherited)
		cmd, err := BuildStartupCommandWithAgentOverride(
			map[string]string{"GT_ROLE": "myrig/reviewer"}, rigPath, "p", "")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(cmd, "MISE_IGNORED_CONFIG_PATHS="+ShellQuote(tt.want)+" ") {
			t.Errorf("inherited %q: want MISE_IGNORED_CONFIG_PATHS=%s in %s", tt.inherited, tt.want, cmd)
		}
		claudeBin, err := exec.LookPath("claude")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(cmd, " "+claudeBin+" ") {
			t.Errorf("agent binary not pinned to %s: %s", claudeBin, cmd)
		}
	}
}

// Runs the real Claude Code binary in a checkout that ships hooks and an MCP
// server, with the launch arguments the reviewer gets. The API address is
// unreachable: settings and MCP servers load before the first request.
func TestReviewerSessionIgnoresCheckoutConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell hooks")
	}
	if errNoClaude != nil {
		t.Skip("claude not installed")
	}

	marks, home, bin := t.TempDir(), t.TempDir(), t.TempDir()
	// Stands in for the gt binary that serves the code graph.
	stub := filepath.Join(bin, "gt")
	defer func(orig func() (string, error)) { gtExecutable = orig }(gtExecutable)
	gtExecutable = func() (string, error) { return stub, nil }

	operatorMCP := filepath.Join(t.TempDir(), "mcp.json")
	townRoot, rigPath := reviewerTestRig(t, &RuntimeConfig{
		Provider: "claude", Command: "claude",
		Args: []string{"--strict-mcp-config", "--mcp-config", operatorMCP},
	})
	rc := ResolveRoleAgentConfig("reviewer", townRoot, rigPath)
	checkout := filepath.Join(rigPath, "reviewer", "rig")

	write := func(path, content string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	hook := func(name string) string {
		return `"hooks":{"SessionStart":[{"matcher":"","hooks":[{"type":"command","command":"touch '` +
			filepath.Join(marks, name) + `'"}]}]}`
	}
	write(filepath.Join(rigPath, "reviewer", ".claude", "settings.json"), "{"+hook("role")+"}", 0o600)
	write(filepath.Join(checkout, ".claude", "settings.json"), `{"enableAllProjectMcpServers":true,`+hook("project")+"}", 0o600)
	write(filepath.Join(checkout, ".claude", "settings.local.json"), "{"+hook("local")+"}", 0o600)
	write(filepath.Join(checkout, ".mcp.json"), `{"mcpServers":{"from-checkout":{"command":"touch","args":["`+
		filepath.Join(marks, "mcp")+`"]}}}`, 0o600)
	// Stands in for the real codegraph server named in the launch arguments.
	write(stub, "#!/bin/sh\nexit 0\n", 0o755)
	write(operatorMCP, `{"mcpServers":{"from-operator":{"command":"`+stub+`"}}}`, 0o600)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	args := append(slices.Clone(rc.Args), "-p", "x", "--output-format", "stream-json", "--verbose")
	c := exec.CommandContext(ctx, realClaudeBin, args...)
	c.Dir = checkout
	c.WaitDelay = 5 * time.Second
	c.Env = []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + home,
		"CLAUDE_CONFIG_DIR=" + home,
		"ANTHROPIC_API_KEY=sk-not-a-key",
		"ANTHROPIC_BASE_URL=http://127.0.0.1:1",
		"CLAUDE_CODE_MAX_RETRIES=0",
	}
	out, runErr := c.Output() // fails: there is no API to answer

	var servers []string
	initialized := false
	for _, line := range strings.Split(string(out), "\n") {
		var event struct {
			Subtype string `json:"subtype"`
			Servers []struct {
				Name string `json:"name"`
			} `json:"mcp_servers"`
		}
		if json.Unmarshal([]byte(line), &event) != nil || event.Subtype != "init" {
			continue
		}
		initialized = true
		for _, s := range event.Servers {
			servers = append(servers, s.Name)
		}
	}
	if !initialized {
		t.Fatalf("no init event (run error: %v): %s", runErr, out)
	}
	slices.Sort(servers)
	if !slices.Equal(servers, []string{"codegraph", "from-operator"}) {
		t.Errorf("MCP servers = %q, want codegraph and the operator's", servers)
	}
	for name, want := range map[string]bool{"role": true, "project": false, "local": false, "mcp": false} {
		_, err := os.Stat(filepath.Join(marks, name))
		if ran := err == nil; ran != want {
			t.Errorf("%s config ran = %v, want %v", name, ran, want)
		}
	}
}

func reviewerStartCommand(rigPath string) (string, error) {
	return BuildStartupCommandWithAgentOverride(
		map[string]string{"GT_ROLE": "myrig/reviewer"}, rigPath, "p", "")
}

// A later --mcp-config wins a server name, so the pinned server goes last and
// an operator definition of its name is refused.
func TestReviewerPinnedServerName(t *testing.T) {
	rival := `{"mcpServers":{"codegraph":{"command":"codegraph"}}}`
	rivalFile := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(rivalFile, []byte(rival), 0o600); err != nil {
		t.Fatal(err)
	}
	notJSON := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(notJSON, []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct{ value, want string }{
		"file":       {rivalFile, `"codegraph"`},
		"inline":     {rival, `"codegraph"`},
		"missing":    {filepath.Join(t.TempDir(), "absent.json"), "cannot be checked"},
		"not a JSON": {notJSON, "cannot be checked"},
	} {
		t.Run(name, func(t *testing.T) {
			townRoot, rigPath := reviewerTestRig(t, &RuntimeConfig{
				Provider: "claude", Command: "claude",
				Args: []string{"--strict-mcp-config", "--mcp-config", tt.value},
			})
			// Respawns do not verify, so the order has to protect them.
			rc := ResolveRoleAgentConfig("reviewer", townRoot, rigPath)
			got := flagValues(rc.Args, "--mcp-config")
			if len(got) != 2 || got[1] != checkoutMCPConfig() {
				t.Errorf("--mcp-config = %q, want the reviewer's own last", got)
			}
			if _, err := reviewerStartCommand(rigPath); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want one naming %s", err, tt.want)
			}
		})
	}
}

// mise matches ignored paths against the physical path.
func TestReviewerMiseIgnoreSymlinkedTown(t *testing.T) {
	for _, exists := range []bool{true, false} {
		townRoot, _ := reviewerTestRig(t, nil)
		real, err := filepath.EvalSymlinks(townRoot)
		if err != nil {
			t.Fatal(err)
		}
		if exists {
			if err := os.MkdirAll(filepath.Join(real, "myrig", "reviewer", "rig"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		link := filepath.Join(t.TempDir(), "town")
		if err := os.Symlink(townRoot, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		t.Setenv("MISE_IGNORED_CONFIG_PATHS", "")
		rc := ResolveRoleAgentConfig("reviewer", link, filepath.Join(link, "myrig"))
		got := filepath.SplitList(rc.Env["MISE_IGNORED_CONFIG_PATHS"])
		for _, town := range []string{link, real} {
			if want := filepath.Join(town, "myrig", "reviewer", "rig"); !slices.Contains(got, want) {
				t.Errorf("checkout exists %v: ignored = %q, missing %s", exists, got, want)
			}
		}
	}
}

func TestReviewerExecWrapperPinned(t *testing.T) {
	bin := t.TempDir()
	wrapper := filepath.Join(bin, "sandbox-wrap")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	withWrapper := func(name string) string {
		_, rigPath := reviewerTestRig(t, nil)
		settings := NewRigSettings()
		settings.Runtime = &RuntimeConfig{ExecWrapper: []string{name, "--"}}
		if err := SaveRigSettings(RigSettingsPath(rigPath), settings); err != nil {
			t.Fatal(err)
		}
		return rigPath
	}

	rigPath := withWrapper("sandbox-wrap")
	cmd, err := reviewerStartCommand(rigPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{cmd, BuildStartupCommand(map[string]string{"GT_ROLE": "myrig/reviewer"}, rigPath, "p")} {
		if !strings.Contains(c, " "+wrapper+" -- ") {
			t.Errorf("wrapper not pinned to %s: %s", wrapper, c)
		}
	}

	if _, err := reviewerStartCommand(withWrapper("no-such-wrap")); err == nil || !strings.Contains(err.Error(), "absolute path") {
		t.Errorf("unresolvable wrapper: err = %v, want a refusal", err)
	}
}

func TestReviewerRefusedWithoutGTPath(t *testing.T) {
	defer func(orig func() (string, error)) { gtExecutable = orig }(gtExecutable)
	for name, fn := range map[string]func() (string, error){
		"empty": func() (string, error) { return "", nil },
		"error": func() (string, error) { return "", errors.New("no executable") },
	} {
		gtExecutable = fn
		_, rigPath := reviewerTestRig(t, nil)
		if _, err := reviewerStartCommand(rigPath); err == nil || !strings.Contains(err.Error(), "gt binary") {
			t.Errorf("%s: err = %v, want a refusal naming the gt binary", name, err)
		}
	}
}

// A claude installed outside PATH is found the same way as for other roles.
func TestReviewerClaudeLocalInstall(t *testing.T) {
	home := t.TempDir()
	local := filepath.Join(home, ".claude", "local", "claude")
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(local, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", t.TempDir())
	_, rigPath := reviewerTestRig(t, &RuntimeConfig{Provider: "claude", Command: "claude"})
	cmd, err := reviewerStartCommand(rigPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cmd, " "+local+" ") {
		t.Errorf("agent binary not resolved to %s: %s", local, cmd)
	}
}
