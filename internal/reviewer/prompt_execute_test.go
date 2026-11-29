package reviewer

import (
	"os"
	"strings"
	"testing"
)

// A pass is told to read PR code and never to run it.
func TestPassContractForbidsRunningPRCode(t *testing.T) {
	data, err := os.ReadFile("prompt/execution.md.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	contract := string(data)
	if !strings.Contains(contract, "Never run PR code") {
		t.Error("the pass contract does not forbid running PR code")
	}
}
