package util

import (
	"fmt"
	"regexp"
	"strings"
)

// Bounds on how much of one failure's output reaches a log. The head keeps
// early warnings; the tail, which is longer, keeps the error.
const (
	failureLogHead = 20
	failureLogTail = 60
)

var ansiEscapeRE = regexp.MustCompile("\x1b\\[[0-9;]*[A-Za-z]")

// FailureLog renders a failed command for a line-oriented log. summary is the
// exit status and the last error, joined with its continuation lines. lines is the command's output with each
// line tagged "error:", "warning:" or "output:", without cobra's usage text.
//
// The first line of a command's output is often an unrelated warning, so no
// single leading line can stand for the failure.
func FailureLog(err error, output string) (summary string, lines []string) {
	raw := strings.Split(stripCobraUsage(ansiEscapeRE.ReplaceAllString(output, "")), "\n")

	var lastError, lastOutput, lastWarning string
	inError := false
	for _, line := range raw {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		switch {
		case hasAnyPrefix(line, "error:", "fatal:", "critical:", "panic:", "✖", "✗"):
			// Cobra prints "Error:" last, so what follows it continues the error.
			inError = inError || hasAnyPrefix(line, "error:")
			lastError = line
			lines = append(lines, "error: "+trimLabel(line, "error:"))
		case hasAnyPrefix(line, "warning:", "⚠"):
			lastWarning = line
			lines = append(lines, "warning: "+trimLabel(line, "warning:"))
		case inError:
			// The cause may be this line or an earlier one, with this a hint.
			lastError += " " + line
			lines = append(lines, "error: "+line)
		default:
			lastOutput = line
			lines = append(lines, "output: "+line)
		}
	}

	if n := len(lines); n > failureLogHead+failureLogTail {
		omitted := fmt.Sprintf("output: ... %d lines omitted ...", n-failureLogHead-failureLogTail)
		kept := append(append([]string{}, lines[:failureLogHead]...), omitted)
		lines = append(kept, lines[n-failureLogTail:]...)
	}

	summary = "command failed"
	if err != nil {
		summary = err.Error()
	}
	for _, cause := range []string{lastError, lastOutput, lastWarning} {
		if cause != "" {
			summary += ": " + cause
			break
		}
	}
	return summary, lines
}

// stripCobraUsage drops the usage block cobra prints after a command error.
func stripCobraUsage(s string) string {
	start := strings.LastIndex("\n"+s, "\nUsage:\n")
	if start < 0 || !strings.Contains(s[start:], "Flags:\n") {
		return s
	}
	return s[:start]
}

func hasAnyPrefix(line string, prefixes ...string) bool {
	lower := strings.ToLower(line)
	for _, p := range prefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}

// trimLabel removes a leading label so the severity tag does not repeat it.
func trimLabel(line, label string) string {
	if hasAnyPrefix(line, label) {
		return strings.TrimSpace(line[len(label):])
	}
	return line
}
