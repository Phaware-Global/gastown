//go:build !windows

package reviewer

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { //nolint:gosec // a test script
		t.Fatal(err)
	}
}

// A bare "go" is looked up on the command's PATH, not on gt's, where it may be a
// shim that does not work under a private HOME.
func TestRunPRCommandFindsTheProgramOnTheCommandsPath(t *testing.T) {
	shims, root := t.TempDir(), t.TempDir()
	writeScript(t, filepath.Join(shims, "go"), `if [ "$1" = env ]; then echo '{"GOROOT":"`+root+`"}'; else echo shim; fi`)
	writeScript(t, filepath.Join(root, "bin", "go"), "echo toolchain")
	t.Setenv("PATH", shims)

	var out bytes.Buffer
	code, err := RunPRCommand([]string{"go", "version"}, nil, nil, &out, &out)
	if err != nil || code != 0 || strings.TrimSpace(out.String()) != "toolchain" {
		t.Errorf("code=%d err=%v output=%q, want the toolchain's go", code, err, out.String())
	}
}

// A relative program path means one in the checkout, not in the private
// directory the command starts in.
func TestRunPRCommandRunsARelativeProgramFromTheCheckout(t *testing.T) {
	checkout := t.TempDir()
	writeScript(t, filepath.Join(checkout, "script.sh"), "echo ran")
	t.Chdir(checkout)

	var out bytes.Buffer
	code, err := RunPRCommand([]string{"./script.sh"}, nil, nil, &out, &out)
	if err != nil || code != 0 || strings.TrimSpace(out.String()) != "ran" {
		t.Errorf("code=%d err=%v output=%q, want ran", code, err, out.String())
	}
}

// Private module settings saved by "go env -w" live under HOME. Without them
// private module paths go to the public proxy and checksum database.
func TestPRCommandKeepsPrivateModuleSettings(t *testing.T) {
	bin := t.TempDir()
	writeScript(t, filepath.Join(bin, "go"),
		`echo '{"GOPRIVATE":"a.example","GONOPROXY":"b.example","GONOSUMDB":"c.example","GOINSECURE":"d.example"}'`)
	t.Setenv("PATH", bin)

	env := prCommandEnv(withGoEnv([]string{"PATH=/usr/bin"}, nil, bin), nil, bin, "/checkout")
	for _, want := range []string{"GOPRIVATE=a.example", "GONOPROXY=b.example", "GONOSUMDB=c.example", "GOINSECURE=d.example"} {
		if !slices.Contains(env, want) {
			t.Errorf("%s is missing", want)
		}
	}
}

// A version manager's "go" shim finds its toolchain through HOME, so the
// toolchain it picks now must come first on the PR command's PATH.
func TestWithGoEnvKeepsTheToolchainInUse(t *testing.T) {
	bin := t.TempDir()
	shim := "#!/bin/sh\necho '{\"GOROOT\":\"/opt/go-1\",\"GOPATH\":\"/real/go\"}'\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(shim), 0o700); err != nil { //nolint:gosec // a test script
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	got := map[string]string{}
	for _, entry := range prCommandEnv(withGoEnv([]string{"PATH=/usr/bin"}, nil, bin), nil, bin, "/checkout") {
		name, value, _ := strings.Cut(entry, "=")
		got[name] = value
	}
	if want := "/opt/go-1/bin" + string(os.PathListSeparator) + "/usr/bin"; got["PATH"] != want {
		t.Errorf("PATH = %q, want %q", got["PATH"], want)
	}
	if got["GOPATH"] != "/real/go" {
		t.Errorf("GOPATH = %q, want /real/go", got["GOPATH"])
	}
}

// "go env" must not see the caller's secrets or its settings that name a
// toolchain to fetch: GOTOOLCHAIN=go1.99 or GOPROXY would fetch and run one
// with the token in its environment, and GOENV would read a settings file of
// the caller's choosing.
func TestWithGoEnvProbesGoWithAScrubbedEnvironment(t *testing.T) {
	bin, seen := t.TempDir(), filepath.Join(t.TempDir(), "env")
	writeScript(t, filepath.Join(bin, "go"), `/usr/bin/env > `+seen+`; echo '{}'`)
	t.Setenv("PATH", bin)

	withGoEnv([]string{
		"PATH=" + bin, "HOME=/real/home",
		"GOTOOLCHAIN=go1.99.0", "GOPROXY=file:///x", "GOENV=./go.env", "GITHUB_TOKEN=secret",
	}, nil, bin)

	data, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	for _, want := range []string{"HOME=/real/home\n", "GOTOOLCHAIN=local\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("go env ran without %q", want)
		}
	}
	for _, unwanted := range []string{"go1.99.0", "GOPROXY=", "GOENV=", "GITHUB_TOKEN", "secret"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("go env ran with %q in its environment", unwanted)
		}
	}
}

// A rig's extra variables reach the command, and the "go env" probe: cgo flags
// the host needs are reported by go env, and used by the build.
func TestRunPRCommandWithEnvPassesTheExtraVariables(t *testing.T) {
	bin, seen := t.TempDir(), filepath.Join(t.TempDir(), "env")
	writeScript(t, filepath.Join(bin, "go"), `/usr/bin/env > `+seen+`; echo '{}'`)
	t.Setenv("PATH", bin)
	t.Setenv("CGO_CPPFLAGS", "-I/callers")

	var out bytes.Buffer
	extra := []string{"CGO_CPPFLAGS=-I/icu", "CGO_CXXFLAGS=-I/icu", "CGO_FOO=bar"}
	code, err := RunPRCommandWithEnv([]string{"/usr/bin/env"}, nil, extra, nil, &out, &out)
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	for _, want := range append(extra, "HOME=") {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the command's environment lacks %q", want)
		}
	}
	if strings.Contains(out.String(), "-I/callers") {
		t.Error("the caller's CGO_CPPFLAGS survived the setting")
	}
	probe, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(probe), "CGO_CPPFLAGS=-I/icu\n") {
		t.Errorf("go env did not see the setting:\n%s", probe)
	}
}
