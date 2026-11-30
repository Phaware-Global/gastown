package reviewer

import (
	"os"
	"strings"
	"testing"
)

// The pass contract and the reviewer role each send PR tests through the
// wrapper and keep the rest of PR code forbidden.
func TestPromptsRunPRCodeOnlyThroughTheWrapper(t *testing.T) {
	for _, file := range []string{"prompt/execution.md.tmpl", "../templates/roles/reviewer.md.tmpl"} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Join(strings.Fields(string(data)), " ")
		for _, want := range []string{
			"only through `",
			"reviewer exec -- ",
			"installs, lifecycle scripts",
			"`make`",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q", file, want)
			}
		}
		if strings.Contains(text, "Never run PR code") || strings.Contains(text, "never run it") {
			t.Errorf("%s still forbids running PR code outright", file)
		}
	}
}
