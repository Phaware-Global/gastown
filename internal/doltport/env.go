package doltport

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Host is where a forced port is served. The town's recorded host may be
// remote, where the forced port number would reach another server.
const Host = "127.0.0.1"

// Env returns the Dolt client variables that point gt, bd and the beads
// library at a forced port, or nil if no port is forced.
func Env() map[string]string {
	port, ok := Forced()
	if !ok {
		return nil
	}
	value := strconv.Itoa(port)
	return map[string]string{
		"GT_DOLT_PORT":           value,
		"BEADS_DOLT_PORT":        value,
		"BEADS_DOLT_SERVER_PORT": value,
		"GT_DOLT_HOST":           Host,
		"BEADS_DOLT_SERVER_HOST": Host,
		// A socket would be used in place of the host and port.
		"BEADS_DOLT_SERVER_SOCKET": "",
		"BEADS_DOLT_AUTO_START":    "0",
	}
}

// Apply returns env with the variables of Env replacing any it already holds.
// Without a forced port it returns env unchanged.
func Apply(env []string) []string {
	forced := Env()
	if forced == nil {
		return env
	}
	out := make([]string, 0, len(env)+len(forced))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if _, replaced := forced[key]; !replaced {
			out = append(out, entry)
		}
	}
	for key, value := range forced {
		out = append(out, key+"="+value)
	}
	return out
}

// Setenv puts the variables of Env in the process environment, which in-process
// stores and subprocesses read. Call it again after loading configuration into
// the environment. It does nothing without a forced port.
func Setenv() {
	for key, value := range Env() {
		_ = os.Setenv(key, value)
	}
}

// Refuse returns an error naming action if a port is forced. It guards what
// acts on the town's Dolt data or server, which a forced port does not cover.
func Refuse(action string) error {
	if _, ok := Forced(); ok {
		return fmt.Errorf("%s is refused while %s is set", action, ForceEnv)
	}
	return nil
}
