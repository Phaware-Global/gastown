package cmd

import "testing"

func TestUnwrappedPRCode(t *testing.T) {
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
		"gt reviewer exec -- true && go test ./...",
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
		// The wrapper passes the reviewer's GitHub token on, so it is no way in.
		"gt reviewer exec -- true",
		"gt reviewer exec go test ./...",
		"gt reviewer exec",
		"gt rev ex -- true", // cobra runs subcommands by prefix
		"CGO_CPPFLAGS=-I/x gt reviewer exec -- go test ./...",
		"/usr/local/bin/gt reviewer exec true",
		"env X=1 gt reviewer exec -- true",
		"cd x && gt reviewer exec -- make test | tail -5",
		"sh -c 'gt reviewer exec -- true'",
		"echo x | xargs gt reviewer exec",
		"gt reviewer exec -- sudo true",
		"gt reviewer exec -- git push --force origin x",
		"gt reviewer exec -- dolt sql-server",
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
		"gt reviewer checkout 12",
		"gt rev post --pr 1 --findings f.json",
		"python3 --version",
		"node --version",
		"bash -c -e 'echo hi'",
		"sh -c -- 'echo hi'",
		"env -S 'echo hi'",
		"eval 'echo hi'",
	}
	for _, command := range blocked {
		if _, found := unwrappedPRCode(command); !found {
			t.Errorf("allowed %q", command)
		}
	}
	for _, command := range allowed {
		if what, found := unwrappedPRCode(command); found {
			t.Errorf("blocked %q (as %q)", command, what)
		}
	}
}
