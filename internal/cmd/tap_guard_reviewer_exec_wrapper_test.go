package cmd

import "testing"

// Tests and builds of PR code are allowed through the wrapper.
func TestReviewerGuardAllowsTestsAndBuildsThroughReviewerExec(t *testing.T) {
	for _, command := range []string{
		`gt reviewer exec -- go -C "$PWD" test ./...`,
		`gt reviewer exec -- go test -C "$PWD" -run TestX -v ./internal/...`,
		`gt reviewer exec go -C "$PWD" build ./...`,
		`gt rev ex -- go -C "$PWD" vet ./...`,
		`gt reviewer exec -- npm --prefix "$PWD" test`,
		`gt reviewer exec -- npm test --prefix "$PWD"`,
		`gt reviewer exec -- npm --prefix "$PWD" run build`,
		`gt reviewer exec -- pnpm -C "$PWD" run test:unit`,
		`gt reviewer exec -- yarn --cwd "$PWD" build`,
		`gt reviewer exec -- cargo test --manifest-path "$PWD/Cargo.toml"`,
		`gt reviewer exec -- pytest "$PWD"`,
		`gt reviewer exec -- python3 -m pytest "$PWD"`,
		`gt reviewer exec --help`,
		`CGO_CPPFLAGS=-I/x timeout 600 gt reviewer exec -- go -C "$PWD" test ./... 2>&1 | tail -50`,
	} {
		if what, found := runsPRCode(command); found {
			t.Errorf("blocked %q (as %q)", command, what)
		}
	}
}

// Installs, lifecycle scripts, make, scripts and anything that could hide them
// stay forbidden, wrapped or not.
func TestReviewerGuardRefusesOtherCommandsThroughReviewerExec(t *testing.T) {
	for _, command := range []string{
		"gt reviewer exec -- make test",
		"gt reviewer exec -- npm install",
		"gt reviewer exec -- npm ci",
		"gt reviewer exec -- npm --prefix web i",
		"gt reviewer exec -- npm run postinstall",
		"gt reviewer exec -- npm run prepare",
		"gt reviewer exec -- npm run",
		"gt reviewer exec -- pnpm add left-pad",
		"gt reviewer exec -- yarn",
		"gt reviewer exec -- bun install",
		"gt reviewer exec -- npx jest",
		"gt reviewer exec -- go run .",
		"gt reviewer exec -- go generate ./...",
		"gt reviewer exec -- go install ./...",
		"gt reviewer exec -- cargo run",
		"gt reviewer exec -- sh -c 'go test ./...'",
		"gt reviewer exec -- sh scripts/check.sh",
		"gt reviewer exec -- python3 x.py",
		"gt reviewer exec -- ./scripts/check.sh",
		"gt reviewer exec -- ./go test",
		"gt reviewer exec -- /tmp/pr/go test",
		"gt reviewer exec -- env go test ./...",
		"gt reviewer exec -- gt reviewer exec -- make",
		"gt reviewer exec ls",
		"gt reviewer exec -- go test ./... && make",
		"gt reviewer exec -- go test $(make)",
		// Only the installed gt is the wrapper, not a file by that name.
		"./gt reviewer exec -- go test ./...",
		"/tmp/pr/gt reviewer exec -- go test ./...",
		"sh -c 'gt reviewer exec -- make'",
		// A PATH-style assignment lets the shell find a gt from the PR checkout.
		"PATH=. gt reviewer exec -- go test ./...",
		"PATH=$PWD:$PATH gt reviewer exec -- go test ./...",
		"env PATH=. gt reviewer exec -- go test ./...",
		"env -i PATH=. gt reviewer exec -- go test ./...",
		"timeout 60 env DYLD_INSERT_LIBRARIES=x gt reviewer exec -- go test ./...",
		"LD_PRELOAD=x gt reviewer exec -- go test ./...",
		"BASH_ENV=x.sh gt reviewer exec -- go test ./...",
		"ENV=x.sh gt reviewer exec -- go test ./...",
		"GT_ROLE=mayor gt reviewer exec -- go test ./...",
		"CGO_CPPFLAGS=-I/x PATH=. gt reviewer exec -- go test ./...",
		"env -S 'PATH=. gt reviewer exec -- go test ./...'",
		// A flag before the subcommand takes its value from the per-tool table, so
		// its value cannot be read as the subcommand and an unknown flag is refused.
		"gt reviewer exec -- pnpm --filter test install",
		"gt reviewer exec -- pnpm -F x install",
		"gt reviewer exec -- pnpm --filter=x install",
		"gt reviewer exec -- npm -w pkg install",
		"gt reviewer exec -- npm --workspace pkg install",
		"gt reviewer exec -- pnpm --unknown test",
		"gt reviewer exec -- pnpm --unknown x test",
		"gt reviewer exec -- npm --silent test",
		"gt reviewer exec -- go -x test ./...",
		"gt reviewer exec -- go -C=x test ./...",
		"gt reviewer exec -- npm run --if-present build",
		"gt reviewer exec -- pnpm --dir",
		"gt reviewer exec -- pnpm -- test",
		"pnpm --filter x install",
		"npm -w pkg i",
	} {
		if _, found := runsPRCode(command); !found {
			t.Errorf("allowed %q", command)
		}
	}
}

// Wrapping a command must not hide it from the memory-write guard.
func TestMemoryWriteGuardSeesThroughReviewerExec(t *testing.T) {
	const mem = "/home/a/.claude/projects/-x/memory/evil.md"
	for _, command := range []string{
		"gt reviewer exec -- cp /tmp/a " + mem,
		"gt reviewer exec tee " + mem,
		"gt rev ex -- touch " + mem,
		"gt reviewer exec -- gt reviewer exec -- sh -c 'echo hi > " + mem + "'",
	} {
		if _, ok := bashMemoryWrite(command, "/w"); !ok {
			t.Errorf("allowed %q", command)
		}
	}
}
