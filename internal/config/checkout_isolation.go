package config

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/steveyegge/gastown/internal/constants"
)

// The reviewer and the refinery run with their working directory inside a
// checkout that can hold an unmerged PR branch, so the PR's author controls the
// project files there. Claude Code runs hooks, applies env and starts MCP
// servers from those files at session start, with the session's credentials in
// scope. These launch flags and the check below keep all of that from being
// loaded.
//
// Polecats are not isolated: they use the repository's skills and settings, and
// the branch they check out is normally their own.
//
// They do not cover CLAUDE.md or anything else the agent reads as text.

// CodegraphMCPArg is the gt subcommand that serves the code graph to a session
// in a PR checkout.
const CodegraphMCPArg = "codegraph-mcp"

// codegraphServer is the name of the reviewer's own MCP server.
const codegraphServer = "codegraph"

var gtExecutable = os.Executable

// checkoutMCPConfig is the reviewer's own MCP configuration: the code graph
// server the review passes use. It is started through this gt binary, which
// runs codegraph from an absolute path; a bare name would be looked up from the
// checkout, where a version-manager shim reads the PR author's configuration.
func checkoutMCPConfig() string {
	gt, err := gtExecutable()
	if err != nil {
		gt = "" // refused by verifyCheckoutIsolation
	}
	data, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{codegraphServer: map[string]any{
		"type": "stdio", "command": gt, "args": []string{"reviewer", CodegraphMCPArg},
	}}})
	return string(data)
}

// pinCheckoutTools keeps the checkout from choosing which programs a session in
// it runs, or their versions: the agent binary becomes an absolute path, and
// the reviewer's mise is told to ignore configuration files in its checkout.
// A binary that cannot be resolved is left for verifyCheckoutIsolation.
// The exec wrapper is pinned separately, once it is known.
func pinCheckoutTools(rc *RuntimeConfig, role, rigPath string) {
	rc.Command = pinProgram(cmp.Or(rc.Command, "claude"))
	if role != constants.RoleReviewer {
		return
	}
	const ignored = "MISE_IGNORED_CONFIG_PATHS"
	paths := filepath.SplitList(cmp.Or(rc.Env[ignored], os.Getenv(ignored)))
	// mise matches these against physical paths.
	for _, checkout := range []string{filepath.Join(rigPath, role, "rig"), physicalCheckout(rigPath, role)} {
		if checkout != "" && !slices.Contains(paths, checkout) {
			paths = append(paths, checkout)
		}
	}
	env := map[string]string{} // rc.Env may be shared with an agent preset
	maps.Copy(env, rc.Env)
	env[ignored] = strings.Join(paths, string(os.PathListSeparator))
	rc.Env = env
}

// physicalCheckout returns the role's checkout with symlinks resolved, or ""
// if not even the rig path can be resolved. The checkout may not exist yet.
func physicalCheckout(rigPath, role string) string {
	if path, err := filepath.EvalSymlinks(filepath.Join(rigPath, role, "rig")); err == nil {
		return path
	}
	if path, err := filepath.EvalSymlinks(rigPath); err == nil {
		return filepath.Join(path, role, "rig")
	}
	return ""
}

// pinProgram returns the absolute path a bare program name resolves to now,
// or the name unchanged.
func pinProgram(name string) string {
	if strings.ContainsRune(name, '/') || filepath.IsAbs(name) {
		return name
	}
	if name == "claude" {
		return resolveClaudePath() // also finds installs outside PATH
	}
	if path, err := exec.LookPath(name); err == nil && filepath.IsAbs(path) {
		return path
	}
	return name
}

// pinExecWrapper returns wrapper with its program pinned. The input may be
// shared with the loaded settings, so it is not modified.
func pinExecWrapper(wrapper []string) []string {
	if len(wrapper) == 0 {
		return wrapper
	}
	pinned := slices.Clone(wrapper)
	pinned[0] = pinProgram(pinned[0])
	return pinned
}

// RunsInPRCheckout reports whether sessions of role start inside a PR checkout.
// Every path that starts or respawns such a session must get its command from
// BuildStartupCommandWithAgentOverride or PRCheckoutRuntimeConfig.
func RunsInPRCheckout(role string) bool {
	return role == constants.RoleReviewer || role == constants.RoleRefinery
}

// PRCheckoutRuntimeConfig returns the isolated runtime config for respawning a
// session of role, or an error if the session cannot be isolated.
// agentOverride, when set, replaces the role's configured agent.
func PRCheckoutRuntimeConfig(role, rigPath, agentOverride string) (*RuntimeConfig, error) {
	if rigPath == "" {
		return nil, fmt.Errorf("refusing to start in a PR checkout: no rig path to locate the %s settings", role)
	}
	townRoot := filepath.Dir(rigPath)
	var rc *RuntimeConfig
	if agentOverride == "" {
		rc = ResolveRoleAgentConfig(role, townRoot, rigPath)
	} else {
		var err error
		rc, _, err = ResolveAgentConfigWithOverride(townRoot, rigPath, agentOverride)
		if err != nil {
			return nil, err
		}
		rc = withRoleSettingsFlag(rc, role, rigPath)
	}
	if err := verifyCheckoutIsolation(rc, rc.Env, RoleSettingsFile(rc, role, rigPath)); err != nil {
		return nil, err
	}
	return rc, nil
}

// addCheckoutIsolationFlags appends the isolation flags the agent's own
// arguments do not already set. A conflicting value the agent does set is left
// in place for verifyCheckoutIsolation to refuse.
//
// An operator's --mcp-config adds servers. The reviewer's own goes last,
// because a later one wins a server name. --strict-mcp-config follows it:
// --mcp-config takes several values and would swallow the positional prompt.
func addCheckoutIsolationFlags(args []string, settingsFile string) []string {
	own := checkoutMCPConfig()
	var out []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--strict-mcp-config":
		case args[i] == "--mcp-config" && i+1 < len(args) && args[i+1] == own:
			i++
		default:
			out = append(out, args[i])
		}
	}
	if len(flagValues(out, "--settings")) == 0 {
		out = append(out, "--settings", settingsFile)
	}
	if len(flagValues(out, "--setting-sources")) == 0 {
		out = append(out, "--setting-sources", "user")
	}
	return append(out, "--mcp-config", own, "--strict-mcp-config")
}

// verifyCheckoutIsolation returns an error unless a session started from rc
// loads no settings, hooks, plugins or MCP servers from its working directory.
// settingsFile is the only --settings value accepted: it carries the role's
// tool guards.
func verifyCheckoutIsolation(rc *RuntimeConfig, env map[string]string, settingsFile string) error {
	refuse := func(format string, a ...any) error {
		return fmt.Errorf("refusing to start in a PR checkout: "+format, a...)
	}
	if !isClaudeAgent(rc) {
		return refuse("agent %q is not Claude Code, so its project configuration cannot be excluded", rc.Command)
	}
	// A relative path resolves inside the checkout.
	for _, program := range append([]string{rc.Command}, rc.ExecWrapper...) {
		if strings.ContainsRune(program, '/') && !filepath.IsAbs(program) {
			return refuse("command %q is a relative path", program)
		}
	}
	programs := []string{rc.Command}
	if len(rc.ExecWrapper) > 0 {
		programs = append(programs, rc.ExecWrapper[0])
	}
	for _, program := range programs {
		if !filepath.IsAbs(program) {
			return refuse("command %q has no absolute path", program)
		}
	}
	if dir := env["CLAUDE_CONFIG_DIR"]; dir != "" && !filepath.IsAbs(dir) {
		return refuse("CLAUDE_CONFIG_DIR %q is a relative path", dir)
	}
	if slices.Contains(rc.Args, "--") {
		return refuse(`the agent arguments contain "--", which turns the isolation flags into prompt text`)
	}
	for _, value := range flagValues(rc.Args, "--setting-sources") {
		for _, source := range strings.Split(value, ",") {
			if source = strings.TrimSpace(source); source != "user" {
				return refuse("setting source %q is allowed by the agent arguments; only \"user\" is", source)
			}
		}
	}
	if !filepath.IsAbs(settingsFile) {
		return refuse("the settings file %q is a relative path", settingsFile)
	}
	if got := flagValues(rc.Args, "--settings"); !slices.Equal(got, []string{settingsFile}) {
		return refuse("--settings must be %s only, got %q", settingsFile, got)
	}
	if len(flagValues(rc.Args, "--setting-sources")) == 0 || !slices.Contains(rc.Args, "--strict-mcp-config") {
		return refuse("--setting-sources or --strict-mcp-config is missing")
	}
	for _, flag := range []string{"--mcp-config", "--plugin-dir"} {
		for _, value := range flagValues(rc.Args, flag) {
			if !strings.HasPrefix(value, "{") && !filepath.IsAbs(value) {
				return refuse("%s %q is a relative path", flag, value)
			}
		}
	}
	if gt, err := gtExecutable(); err != nil || !filepath.IsAbs(gt) {
		return refuse("cannot locate the gt binary that serves the code graph (%q, %v)", gt, err)
	}
	own := checkoutMCPConfig()
	configs := flagValues(rc.Args, "--mcp-config")
	if len(configs) == 0 || configs[len(configs)-1] != own {
		return refuse("the reviewer's own --mcp-config is not the last one")
	}
	for _, value := range configs {
		if value == own {
			continue
		}
		switch defines, err := definesMCPServer(value, codegraphServer); {
		case err != nil:
			return refuse("--mcp-config %q cannot be checked: %v", value, err)
		case defines:
			return refuse("--mcp-config %q defines the server %q, which is the reviewer's own", value, codegraphServer)
		}
	}
	return nil
}

// definesMCPServer reports whether an --mcp-config value, inline JSON or a file
// path, defines a server called name.
func definesMCPServer(value, name string) (bool, error) {
	data := []byte(value)
	if !strings.HasPrefix(value, "{") {
		var err error
		if data, err = os.ReadFile(value); err != nil {
			return false, err
		}
	}
	// Maps, so that keys match by case as the agent matches them.
	var config map[string]json.RawMessage
	if err := json.Unmarshal(data, &config); err != nil {
		return false, err
	}
	var servers map[string]json.RawMessage
	if raw, ok := config["mcpServers"]; ok {
		if err := json.Unmarshal(raw, &servers); err != nil {
			return false, err
		}
	}
	_, ok := servers[name]
	return ok, nil
}

// flagValues returns every value args give flag, in the "--flag value..." and
// "--flag=value" forms.
func flagValues(args []string, flag string) []string {
	var values []string
	for i := 0; i < len(args); i++ {
		if value, ok := strings.CutPrefix(args[i], flag+"="); ok {
			values = append(values, value)
			continue
		}
		if args[i] != flag {
			continue
		}
		for i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			i++
			values = append(values, args[i])
		}
	}
	return values
}
