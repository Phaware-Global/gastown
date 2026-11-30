package execution

import "context"

// UnlimitedSlots is Slots.Free for a worker with no session limit.
const UnlimitedSlots = -1

// Slots describes the session capacity of a worker, as seen for one session.
type Slots struct {
	Free  int  // free session slots, or UnlimitedSlots
	Holds bool // the session asked about already occupies a slot
}

// SlotReporter is implemented by backends whose workers limit sessions.
type SlotReporter interface {
	// Worker identifies the worker, so rigs that share one can be matched.
	Worker() string
	Slots(ctx context.Context, session string) (Slots, error)
}
