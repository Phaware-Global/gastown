package constants

import (
	"strconv"
	"testing"
)

func TestGitHooksPathEnvCopiesOnlyAllowlistedConfig(t *testing.T) {
	for key, kept := range map[string]bool{
		"user.name":                   true,
		"User.Email":                  true,
		"safe.directory":              true,
		"http.proxy":                  false,
		"http.sslCAInfo":              false,
		"core.hooksPath":              false,
		"core.fsmonitor":              false,
		"core.sshCommand":             false,
		"alias.st":                    false,
		"filter.x.smudge":             false,
		"credential.helper":           false,
		"include.path":                false,
		"url.file:///x.insteadOf":     false,
		"http.https://x/.extraHeader": false,
		"protocol.file.allow":         false,
		"":                            false,
	} {
		inherited := map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": key, "GIT_CONFIG_VALUE_0": "v"}
		env := GitHooksPathEnv("/h", func(k string) string { return inherited[k] })
		want := 1
		if kept {
			want = 2
		}
		if env["GIT_CONFIG_COUNT"] != strconv.Itoa(want) {
			t.Errorf("%q: env = %v, want kept = %v", key, env, kept)
		}
	}
}
