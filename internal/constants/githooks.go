package constants

import (
	"fmt"
	"strconv"
	"strings"
)

// NoHooksPath is the core.hooksPath under which git runs no client-side hook.
const NoHooksPath = "/dev/null"

// inheritedGitConfig are the command-scope keys carried over from the
// environment, in lower case. Keys that can make git run a program, include
// another file or send a request elsewhere than asked are left out.
var inheritedGitConfig = map[string]bool{
	"core.autocrlf":      true,
	"core.longpaths":     true,
	"gc.auto":            true,
	"http.proxy":         true,
	"http.sslcainfo":     true,
	"init.defaultbranch": true,
	"maintenance.auto":   true,
	"safe.directory":     true,
	"user.email":         true,
	"user.name":          true,
}

// GitHooksPathEnv returns the environment that points git's core.hooksPath at
// dir: command-scope config that overrides repo and worktree config without
// writing to either.
//
// It is for processes that run git against content they did not author. A
// repository's hooks path may be a tracked directory, in which case checking
// out a branch also chooses the hooks that run next.
//
// Of the command-scope config already carried by getenv, only the keys in
// inheritedGitConfig are kept, with the new entry after them.
func GitHooksPathEnv(dir string, getenv func(string) string) map[string]string {
	inherited, err := strconv.Atoi(getenv("GIT_CONFIG_COUNT"))
	if err != nil {
		inherited = 0
	}
	env := make(map[string]string)
	n := 0
	add := func(key, value string) {
		env[fmt.Sprintf("GIT_CONFIG_KEY_%d", n)] = key
		env[fmt.Sprintf("GIT_CONFIG_VALUE_%d", n)] = value
		n++
	}
	for i := 0; i < inherited; i++ {
		key := getenv(fmt.Sprintf("GIT_CONFIG_KEY_%d", i))
		if inheritedGitConfig[strings.ToLower(key)] {
			add(key, getenv(fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)))
		}
	}
	add("core.hooksPath", dir)
	env["GIT_CONFIG_COUNT"] = strconv.Itoa(n)
	return env
}
