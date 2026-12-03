package cmd

import "testing"

func TestRunsPRCode(t *testing.T) {
	blocked := []string{
		"go test ./...",
		"cd internal && go test -run X .",
		"CGO_CPPFLAGS=-I/x go test ./...",
		"env -u TMUX go test ./...",
		"timeout 600 go test ./...",
		"go -C tools run .",
		"/usr/local/go/bin/go generate ./...",
		"git diff HEAD; make test",
		"npm test",
		"npm --prefix web run build",
		"pytest -q",
		"python3 -m pytest",
		"cargo test",
		"./scripts/check.sh",
		"bash -c 'go test ./...'",
		"echo $(go test ./...)",
		"go test ./... | tee out.log",
		"sh ./scripts/check.sh",
		"bash scripts/check.sh",
		"bash -eu -o pipefail scripts/check.sh",
		"source ./env.sh",
		". ./env.sh",
		"sh -c '. ./env.sh'",
		"bash <<'EOF'\ngo test ./...\nEOF",
		"sh <<EOF\n./x.sh\nEOF",
		"bash <<< 'go test ./...'",
		"sh < scripts/check.sh",
		"cat scripts/check.sh | sh",
		"cat scripts/check.sh |\n bash -s",
		"npm i",
		"npm add left-pad",
		"pnpm i",
		"pnpm add left-pad",
		"yarn add left-pad",
		"yarn",
		"yarn --frozen-lockfile",
		"bun add left-pad",
		// Interpreters.
		"python x.py",
		"python3 -c 'print(1)'",
		"python3.12 -m http.server",
		"python3",
		"echo 'print(1)' | python3",
		"node x.js",
		"node -e 1",
		"node -p 1",
		"ruby x.rb",
		"ruby -e 1",
		"perl x.pl",
		"perl -e 1",
		"php x.php",
		"php -r 'echo 1;'",
		"env -S 'go test ./...'",
		"env -S'python3 x.py'",
		"env -i --split-string='make test'",
		"env -u X -S 'npm test'",
		"env -iS 'sh -c \"go test ./...\"'",
		"eval 'go test ./...'",
		// Options between -c and the string a shell runs.
		"bash -c -- 'go test ./...'",
		"sh -c -e 'go test ./...'",
		"sh -ce 'go test ./...'",
		"bash -c -o pipefail 'go test ./...'",
		"bash -c --norc 'make'",
		"bash -c --unheard-of 'echo hi'",
		"sh -c -Z 'echo hi'",
	}
	allowed := []string{
		"go vet ./...",
		"go list ./...",
		"git diff abc..HEAD -- Makefile",
		"grep -rn 'go test' .",
		"echo \"run go test later\"",
		"codegraph explore 'make test'",
		"gt reviewer post --pr 1 --findings f.json",
		"bash --version",
		"bash <<'EOF'\necho hi\nEOF",
		"cat <<'EOF' > notes\ngo test ./...\nEOF",
		"yarn --version",
		"npm view left-pad",
		`go -C "$PWD" list ./...`,
		`npm --prefix "$PWD" view left-pad`,
		"gt reviewer checkout 12",
		"python3 --version",
		"node --version",
		"bash -c -e 'echo hi'",
		"sh -c -- 'echo hi'",
		"env -S 'echo hi'",
		"eval 'echo hi'",
	}
	for _, command := range blocked {
		if _, found := runsPRCode(command); !found {
			t.Errorf("allowed %q", command)
		}
	}
	for _, command := range allowed {
		if what, found := runsPRCode(command); found {
			t.Errorf("blocked %q (as %q)", command, what)
		}
	}
}
