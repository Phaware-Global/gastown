package reviewer

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestPRCommandEnv(t *testing.T) {
	private := filepath.Join("private", "dir")
	home := filepath.Join(private, "home")
	tests := []struct {
		name, inherited string
		want            string // the value the command sees; "" means not set
	}{
		{"PATH", "/usr/bin", "/usr/bin"},
		{"LANG", "en_US.UTF-8", "en_US.UTF-8"},
		{"LC_ALL", "C", "C"},
		{"TMPDIR", "/var/tmp", "/var/tmp"},
		{"GOPATH", "/real/go", "/real/go"},
		{"GOCACHE", "/real/cache", "/real/cache"},
		{"GOMODCACHE", "/real/go/pkg/mod", "/real/go/pkg/mod"},
		{"CGO_CPPFLAGS", "-I/opt/icu/include", "-I/opt/icu/include"},
		{"GOPROXY", "https://proxy.example", "https://proxy.example"},

		{"GH_TOKEN", "x", ""},
		{"GITHUB_TOKEN", "x", ""},
		{"GH_ENTERPRISE_TOKEN", "x", ""},
		{"JIRA_API_TOKEN", "x", ""},
		{"ANTHROPIC_API_KEY", "x", ""},
		{"REVIEWER_CRED", "x", ""}, // a configured secret
		{"LC_SMUGGLED_TOKEN", "x", ""},
		{"LC_CONFIGURED", "x", ""}, // a configured secret under an allowed prefix
		{"SSH_AUTH_SOCK", "/tmp/agent.sock", ""},
		{"GIT_ASKPASS", "/bin/askpass", ""},
		{"XDG_DATA_HOME", "/real/home/.local/share", ""},
		{"CARGO_HOME", "/real/home/.cargo", ""},
		{"UNLISTED", "x", ""},
		{"GOFLAGS", "-modfile=https://user:pw@host/x", ""}, // credentials in a URL

		{"HOME", "/real/home", home},
		{"USERPROFILE", "/real/home", home},
		{"XDG_CONFIG_HOME", "/real/home/.config", filepath.Join(home, ".config")},
		{"GH_CONFIG_DIR", "/real/home/.config/gh", filepath.Join(private, "gh")},
		{"GIT_CONFIG_NOSYSTEM", "", "1"},
		{"GIT_TERMINAL_PROMPT", "1", "0"},
	}
	var environ []string
	for _, tt := range tests {
		environ = append(environ, tt.name+"="+tt.inherited)
	}

	got := map[string]string{}
	for _, entry := range prCommandEnv(environ, []string{"REVIEWER_CRED", "LC_CONFIGURED"}, private, "/checkout") {
		name, value, _ := strings.Cut(entry, "=")
		got[name] = value // the last entry wins, as in os/exec
	}
	for _, tt := range tests {
		value, set := got[tt.name]
		switch {
		case tt.want == "" && set:
			t.Errorf("%s reaches the command", tt.name)
		case value != tt.want:
			t.Errorf("%s = %q, want %q", tt.name, value, tt.want)
		}
	}
}
