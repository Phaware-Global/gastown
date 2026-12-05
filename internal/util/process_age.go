//go:build !windows

package util

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// ProcessAge returns how long the process has been running, from ps(1).
func ProcessAge(pid int) (time.Duration, error) {
	cmd := exec.Command("ps", "-o", "etime=", "-p", strconv.Itoa(pid))
	SetDetachedProcessGroup(cmd)
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("ps for PID %d: %w", pid, err)
	}
	seconds, err := parseEtime(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, err
	}
	return time.Duration(seconds) * time.Second, nil
}
