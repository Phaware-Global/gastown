package cmd

import (
	"context"
	"testing"
	"time"
)

func TestAwaitHealthResponse(t *testing.T) {
	sentAt := time.Unix(1_000_000, 0)
	echoedBy := sentAt.Add(healthCheckEchoSettle)

	tests := []struct {
		name        string
		beadUpdated bool
		// output is the last-output time seen on each successive read.
		output []time.Time
		want   bool
	}{
		{"nothing at all", false, []time.Time{sentAt}, false},
		{"only the nudge echo", false, []time.Time{sentAt, sentAt.Add(time.Second), echoedBy}, false},
		{"output after the echo", false, []time.Time{sentAt, echoedBy.Add(time.Second)}, true},
		{"bead update without output", true, []time.Time{sentAt}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			reads := 0
			lastOutput := func() (time.Time, error) {
				at := tt.output[min(reads, len(tt.output)-1)]
				reads++
				return at, nil
			}
			got := awaitHealthResponse(ctx, time.Millisecond, func() bool { return tt.beadUpdated }, lastOutput, echoedBy)
			if got != tt.want {
				t.Errorf("awaitHealthResponse = %v, want %v", got, tt.want)
			}
		})
	}
}
