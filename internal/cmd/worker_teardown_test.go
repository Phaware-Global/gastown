package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/steveyegge/gastown/internal/execution"
)

type teardownRecorder struct {
	execution.LocalBackend
	ended []string
}

func (r *teardownRecorder) Teardown(_ context.Context, ep execution.Endpoint) error {
	r.ended = append(r.ended, ep.ID)
	return nil
}

// Teardown does not look for unsaved work, so it needs --force.
func TestForceWorkerTeardown(t *testing.T) {
	b := &teardownRecorder{}
	require.Error(t, forceWorkerTeardown(context.Background(), b, "gt-rig-amber", false))
	assert.Empty(t, b.ended)

	require.NoError(t, forceWorkerTeardown(context.Background(), b, "gt-rig-amber", true))
	assert.Equal(t, []string{"gt-rig-amber"}, b.ended)
}
