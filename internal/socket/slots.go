package socket

import (
	"context"

	"github.com/steveyegge/gastown/internal/execution"
)

// Worker returns the address of the worker this backend provisions on.
func (b *SocketBackend) Worker() string { return b.settings.Address }

// Slots reports the worker's free session slots, from its handshake. Orphaned
// sessions hold none, as in the provision gate.
func (b *SocketBackend) Slots(ctx context.Context, session string) (execution.Slots, error) {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()

	c, err := b.dial(ctx)
	if err != nil {
		return execution.Slots{}, err
	}
	defer func() { _ = c.close() }()

	var slots execution.Slots
	live := 0
	for _, sess := range c.ack.Sessions {
		if sess.State == "orphaned" {
			continue
		}
		live++
		slots.Holds = slots.Holds || sess.Session == session
	}
	limit := 0
	if c.ack.Capabilities != nil {
		limit = int(c.ack.Capabilities.MaxSessions)
	}
	if limit <= 0 {
		slots.Free = execution.UnlimitedSlots
	} else {
		slots.Free = max(0, limit-live)
	}
	return slots, nil
}
