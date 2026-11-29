//go:build !linux && !darwin

package workerclient

import "errors"

// awaitExitUnreaped is not implemented here: the worker reaps the agent as
// soon as it exits and sends no process-group signal afterwards.
func awaitExitUnreaped(int) error { return errors.ErrUnsupported }
