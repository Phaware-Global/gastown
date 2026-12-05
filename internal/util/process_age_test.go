//go:build !windows

package util

import (
	"os"
	"testing"
	"time"
)

func TestProcessAge(t *testing.T) {
	age, err := ProcessAge(os.Getpid())
	if err != nil {
		t.Fatalf("ProcessAge(self): %v", err)
	}
	if age < 0 || age > time.Hour {
		t.Errorf("ProcessAge(self) = %v, want a recent start", age)
	}
	if _, err := ProcessAge(1 << 30); err == nil {
		t.Error("ProcessAge of a nonexistent PID: want error")
	}
}
