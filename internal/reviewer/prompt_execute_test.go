package reviewer

import (
	"os"
	"strings"
	"testing"
)

// A pass is told to read PR code and never to run it, wrapper or not.
func TestPassContractForbidsRunningPRCode(t *testing.T) {
	data, err := os.ReadFile("prompt/execution.md.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	contract := string(data)
	if !strings.Contains(contract, "Never run PR code") {
		t.Error("the pass contract does not forbid running PR code")
	}
	if strings.Contains(contract, "reviewer exec -- ") {
		t.Error("the pass contract shows how to run PR code")
	}
}
