package socket

import (
	"context"
	"math"
	"testing"

	"github.com/steveyegge/gastown/internal/execution"
	"github.com/steveyegge/gastown/internal/sockproto"
	"github.com/stretchr/testify/require"
)

func TestSlots(t *testing.T) {
	for _, tt := range []struct {
		name     string
		max      int
		sessions []sockproto.SessionSummary
		want     execution.Slots
	}{
		{name: "empty", max: 4, want: execution.Slots{Free: 4}},
		{name: "orphans hold no slot", max: 2,
			sessions: []sockproto.SessionSummary{{Session: "a", State: "running"}, {Session: "mine", State: "orphaned"}},
			want:     execution.Slots{Free: 1}},
		{name: "holds its own", max: 1,
			sessions: []sockproto.SessionSummary{{Session: "mine", State: "running"}},
			want:     execution.Slots{Holds: true}},
		{name: "unlimited", max: 0, want: execution.Slots{Free: execution.UnlimitedSlots}},
		// Boundaries of the advertised limit, which agree with the provision
		// gate: only a positive limit caps sessions.
		{name: "negative limit", max: -1, want: execution.Slots{Free: execution.UnlimitedSlots}},
		{name: "smallest limit", max: math.MinInt, want: execution.Slots{Free: execution.UnlimitedSlots}},
		{name: "over the limit", max: 1,
			sessions: []sockproto.SessionSummary{{Session: "a", State: "running"}, {Session: "b", State: "running"}},
			want:     execution.Slots{}},
		{name: "largest limit", max: math.MaxInt,
			sessions: []sockproto.SessionSummary{{Session: "a", State: "running"}},
			want:     execution.Slots{Free: math.MaxInt - 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := newFakeWorker(t)
			w.maxSessions = tt.max
			for _, sess := range tt.sessions {
				w.preload(sess)
			}
			b, _ := testBackend(t, w)

			got, err := b.Slots(context.Background(), "mine")

			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}
