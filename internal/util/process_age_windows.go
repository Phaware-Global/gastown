//go:build windows

package util

import (
	"errors"
	"time"
)

// ProcessAge is not available on Windows.
func ProcessAge(int) (time.Duration, error) {
	return 0, errors.ErrUnsupported
}
