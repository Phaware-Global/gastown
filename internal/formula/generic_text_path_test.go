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
		`BODY_FILE=$(mktemp `,
		`cat > "$BODY_FILE"`,
		`[ -s "$BODY_FILE" ] ||`,
		`--body-file "$BODY_FILE"`,
	} {
		at := strings.Index(desc, want)
		if at <= last {
			t.Fatalf("merge-push step: %q missing or out of order", want)
		}
		last = at
	}
}
