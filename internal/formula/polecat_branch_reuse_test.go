package formula

import (
	"regexp"
	"strings"
	"testing"
)

// The branch-setup step tells a polecat which current branch it may keep. A name
// that merely contains the issue id (a subtask or a longer id) carries other
// work, so the listed forms must be exact.
func TestPolecatWorkBranchReuseForms(t *testing.T) {
	const issue = "ab-xyz"
	cases := map[string]bool{
		"polecat/nux-ab-xyz":        true,
		"polecat/nux/ab-xyz@k3j9":   true,
		"polecat/nux-ab-xyz.1":      false,
		"polecat/nux/ab-xyz.1@k3j9": false,
		"polecat/nux-ab-xyzd":       false,
		"polecat/nux/ab-xyzd@k3j9":  false,
	}
	formLine := regexp.MustCompile("(?m)^- `(polecat/[^`]+)`$")

	for _, name := range []string{"mol-polecat-work", "mol-polecat-work-monorepo"} {
		content, err := formulasFS.ReadFile("formulas/" + name + ".formula.toml")
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		f, err := Parse(content)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		var forms []*regexp.Regexp
		for _, step := range f.Steps {
			if step.ID != "branch-setup" {
				continue
			}
			for _, m := range formLine.FindAllStringSubmatch(step.Description, -1) {
				pattern := regexp.QuoteMeta(strings.NewReplacer("<your-name>", "nux", "{{issue}}", issue).Replace(m[1]))
				pattern = strings.ReplaceAll(pattern, "<suffix>", "[^/@]+")
				forms = append(forms, regexp.MustCompile("^"+pattern+"$"))
			}
		}
		if len(forms) != 2 {
			t.Fatalf("%s: found %d branch forms in branch-setup, want 2", name, len(forms))
		}
		for branch, want := range cases {
			got := false
			for _, form := range forms {
				got = got || form.MatchString(branch)
			}
			if got != want {
				t.Errorf("%s: keep branch %q = %v, want %v", name, branch, got, want)
			}
		}
	}
}
