package cmd

import (
	"os"
	"path/filepath"
	"testing"
)

// The sandbox self-test takes no command, so there is nothing to wrap.
func TestReviewerGuardAllowsSandboxSelftest(t *testing.T) {
	for _, command := range []string{
		"gt reviewer exec --sandbox --selftest",
		"gt reviewer exec --selftest --sandbox 2>&1 | tail -5",
	} {
		if what, found := runsPRCode(command); found {
			t.Errorf("blocked %q (as %q)", command, what)
		}
	}
	for _, command := range []string{
		"gt reviewer exec --sandbox --no-such-flag",
		"gt reviewer exec --sandbox --selftest --no-such-flag",
		"gt reviewer exec --sandbox --selftest -- make",
		"gt reviewer exec --sandbox --selftest $ARGS",
		"gt reviewer exec --sandbox",
		"timeout 60 gt reviewer exec --sandbox --selftest",
	} {
		if _, found := runsPRCode(command); !found {
			t.Errorf("allowed %q", command)
		}
	}
}

// reviewerTown makes a town whose rig "web" has the given review settings, and
// puts the session in that rig.
func reviewerTown(t *testing.T, review string) {
	t.Helper()
	town := t.TempDir()
	for name, content := range map[string]string{
		"mayor/town.json":          `{"type":"town","version":2,"name":"test"}`,
		"web/settings/config.json": `{"type":"rig-settings","version":1,"review":` + review + `}`,
	} {
		file := filepath.Join(town, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GT_TOWN_ROOT", town)
	t.Setenv("GT_ROOT", town)
	t.Setenv("GT_RIG", "web")
}

func TestReviewerGuardAllowsTheRigsTestCommands(t *testing.T) {
	reviewerTown(t, `{"test_commands":["npx --no-install vitest run","npm run type-check","pnpm exec jest"]}`)
	for _, command := range []string{
		`gt reviewer exec -- npx --no-install --prefix "$PWD" vitest run --root "$PWD" src/a.test.ts 2>&1 | tail -15`,
		`gt reviewer exec -- npx --prefix=/p --no-install vitest run`,
		`gt reviewer exec -- npm --prefix "$PWD" run type-check`,
		`gt reviewer exec -- pnpm --dir "$PWD" exec jest src/a.spec.ts`,
	} {
		if what, found := runsPRCode(command); found {
			t.Errorf("blocked %q (as %q)", command, what)
		}
	}
	for _, command := range []string{
		// Without --no-install, npx may fetch a package.
		`gt reviewer exec -- npx --prefix "$PWD" vitest run`,
		`gt reviewer exec -- npx --no-install vitest`,
		`gt reviewer exec -- npx --no-install cucumber-js`,
		`gt reviewer exec -- npx --no-install -c 'make' vitest run`,
		`gt reviewer exec -- npx --no-install --prefix $DIR vitest run`,
		`gt reviewer exec -- npm run lint`,
		`gt reviewer exec -- npm install`,
		`gt reviewer exec -- ./npm run type-check`,
		`gt reviewer exec -- pnpm exec tsc`,
		`npx --no-install vitest run`,
		`timeout 60 gt reviewer exec -- npm run type-check`,
		`gt reviewer exec -- npm run type-check && make`,
	} {
		if _, found := runsPRCode(command); !found {
			t.Errorf("allowed %q", command)
		}
	}
}

// The commands are the session rig's alone, and settings that do not load add
// nothing.
func TestReviewerGuardRigTestCommandsAreScoped(t *testing.T) {
	const command = `gt reviewer exec -- npm run type-check`
	reviewerTown(t, `{"test_commands":["npm run type-check"]}`)
	for _, rig := range []string{"other", ""} {
		t.Setenv("GT_RIG", rig)
		if _, found := runsPRCode(command); !found {
			t.Errorf("allowed with GT_RIG=%q", rig)
		}
	}
	// A town found only from the working directory is not trusted.
	reviewerTown(t, `{"test_commands":["npm run type-check"]}`)
	t.Chdir(os.Getenv("GT_TOWN_ROOT"))
	t.Setenv("GT_TOWN_ROOT", "")
	t.Setenv("GT_ROOT", "")
	if _, found := runsPRCode(command); !found {
		t.Error("allowed from a town named only by the working directory")
	}
	reviewerTown(t, `{"test_commands":["npm run type-check","make test"]}`)
	if _, found := runsPRCode(command); !found {
		t.Error("allowed from settings with an invalid entry")
	}
}
