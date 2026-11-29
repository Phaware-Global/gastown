// Package doltport holds the override that outranks every configured Dolt
// server port. Each resolver of that port has to consult it.
package doltport

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// ForceEnv names a port that wins over config.yaml, daemon.json, a beads
// directory's metadata and the other port variables. It is how a process tree
// is kept off the town's Dolt server even when it can still find the town.
const ForceEnv = "GT_DOLT_FORCE_PORT"

// unusable stands in for a ForceEnv value that names no port. Nothing serves
// it, so a mistyped override cannot fall back to the town's server.
const unusable = 1

// Forced reports whether ForceEnv is set, and the port to use if it is.
func Forced() (int, bool) {
	value := os.Getenv(ForceEnv)
	if value == "" {
		return 0, false
	}
	port, err := parse(value)
	if err != nil {
		return unusable, true
	}
	return port, true
}

// Check returns an error if ForceEnv is set to something other than a port.
func Check() error {
	if value := os.Getenv(ForceEnv); value != "" {
		_, err := parse(value)
		return err
	}
	return nil
}

func parse(value string) (int, error) {
	port, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("%s=%q is not a port (1-65535); fix or unset it", ForceEnv, value)
	}
	return port, nil
}
