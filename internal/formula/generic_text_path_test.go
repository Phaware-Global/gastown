package formula

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A generic file name in a shared temp directory lets one agent publish
// another's text when its own write is refused. Per-item names such as
// pr-body-<id>.XXXXXX or <id>-design.md do not match.
var genericTextPath = regexp.MustCompile(`(?:^|[^A-Za-z0-9_.>}-])((?:pr|body|pr[-_]body|design|notes|description)\.(?:md|txt))\b`)

// A literal .json or .txt name directly under the temp directory is shared by
// every run on the host, whatever the name says.
var fixedTempPath = regexp.MustCompile(`((?:/tmp|\$TMPDIR|\$\{TMPDIR[^}]*\})/[A-Za-z0-9_.-]+\.(?:json|txt))\b`)

// A PR body is agent-composed: inside a heredoc, a body line equal to the
// delimiter ends it and the rest of the body runs as shell.
var (
	heredocOpener = regexp.MustCompile(`<<-?\s*\\?["']?[A-Za-z_]`)
	prBodyTarget  = regexp.MustCompile(`(?i)--body(-file)?\b|body_?file|pr[-_]body`)
)

// prBodyHeredocLines returns the 1-based numbers of the lines that open a
// heredoc around a PR body, reading backslash-continued lines as one command.
func prBodyHeredocLines(text string) []int {
	var found []int
	command := ""
	for i, line := range strings.Split(text, "\n") {
		command += strings.TrimRight(line, `\`)
		if strings.HasSuffix(line, `\`) {
			continue
		}
		if heredocOpener.MatchString(command) && prBodyTarget.MatchString(command) {
			found = append(found, i+1)
		}
		command = ""
	}
	return found
}

func TestPRBodyHeredocDetection(t *testing.T) {
	for _, text := range []string{
		`cat > "$BODY_FILE" <<'EOF'`,
		`cat <<EOF > $TMPDIR/pr-body-<id>.XXXXXX`,
		`  --body "$(cat <<'EOF'`,
		`tool --body-file - <<-"END"`,
		"tool --body \\\n  \"$(cat <<'EOF'",
	} {
		if len(prBodyHeredocLines(text)) == 0 {
			t.Errorf("PR body heredoc not detected: %q", text)
		}
	}
	for _, text := range []string{
		`gt mail send x --stdin <<'BODY'`,
		`tool --body-file "$BODY_FILE"`,
		`cat > "$MSG" <<'EOF'`,
	} {
		if len(prBodyHeredocLines(text)) != 0 {
			t.Errorf("wrongly detected as a PR body heredoc: %q", text)
		}
	}
}

func TestFixedTempPathPattern(t *testing.T) {
	for _, line := range []string{
		`> /tmp/open-prs.json`,
		`done < /tmp/patrol-findings.txt`,
		`$TMPDIR/findings.txt`,
		`"${TMPDIR:-/tmp}/open-prs.json"`,
	} {
		if !fixedTempPath.MatchString(line) {
			t.Errorf("fixed temp path not detected: %s", line)
		}
	}
	for _, line := range []string{
		`"$PATROL_DIR/open-prs.json"`,
		`/tmp/<run-id>-findings.txt`,
		`/tmp/dolt-hang-$(date +%s).txt`,
		`mktemp -d "${TMPDIR:-/tmp}/pr-patrol.XXXXXX"`,
	} {
		if fixedTempPath.MatchString(line) {
			t.Errorf("unique path wrongly detected: %s", line)
		}
	}
}

func TestGenericTextPathPattern(t *testing.T) {
	for _, line := range []string{
		`cat > $TMPDIR/pr.md`,
		`cat > "${TMPDIR}/body.md"`,
		`--body-file /tmp/pr.md`,
		`--body-file /tmp/pr-body.md`,
		`--design-file design.md`,
		`bd update x --design-file=design.txt`,
		`notes.md`,
	} {
		if !genericTextPath.MatchString(line) {
			t.Errorf("generic path not detected: %s", line)
		}
	}
	for _, line := range []string{
		`mktemp "${TMPDIR:-/tmp}/pr-body-<issue-id>.XXXXXX"`,
		`$TMPDIR/<bead-id>-design.md`,
		`$TMPDIR/${ISSUE}-body.md`,
		`.designs/<id>/design-doc.md`,
	} {
		if genericTextPath.MatchString(line) {
			t.Errorf("per-item path wrongly detected: %s", line)
		}
	}
}

func TestNoGenericTextPathsInAgentInstructions(t *testing.T) {
	// Where the text agents run or read lives: formulas, role templates,
	// command help and guard messages, skills and plugins.
	roots := []string{
		"internal/formula",
		"internal/templates",
		"internal/cmd",
		"internal/hooks",
		"internal/reviewer",
		"templates",
		"plugins",
		".claude/skills",
	}
	for _, root := range roots {
		err := filepath.WalkDir(filepath.Join("..", "..", root), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.Type().IsRegular() || strings.Contains(d.Name(), "_test.") {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for i, line := range strings.Split(string(data), "\n") {
				if m := genericTextPath.FindStringSubmatch(line); m != nil {
					t.Errorf("%s:%d: generic file name %q; use mktemp or a name that includes the work item ID", path, i+1, m[1])
				}
				if m := fixedTempPath.FindStringSubmatch(line); m != nil {
					t.Errorf("%s:%d: fixed temp path %q; use a mktemp directory", path, i+1, m[1])
				}
			}
			for _, n := range prBodyHeredocLines(string(data)) {
				t.Errorf("%s:%d: heredoc around a PR body; write it with the file-writing tool", path, n)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("scanning %s: %v", root, err)
		}
	}
}

func TestRefineryPatrolChecksPRBodyFileBeforeUse(t *testing.T) {
	desc := refineryStepDescription(t, "merge-push")
	last := -1
	for _, want := range []string{
		`BODY_DIR=$(mktemp -d `,
		`with your file-writing tool`,
		`BODY_FILE='<path printed by call 1>'`,
		`[ -n "$(find "$BODY_FILE" -type f -size +0 -mmin -10 2>/dev/null)" ] ||`,
		`--body-file "$BODY_FILE"`,
	} {
		at := strings.Index(desc, want)
		if at <= last {
			t.Fatalf("merge-push step: %q missing or out of order", want)
		}
		last = at
	}
}
