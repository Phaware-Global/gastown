package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/refinery"
)

func TestRecordHandoffWhenReviewable(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name         string
		holdErr      error
		recordErr    error
		wantRecorded bool
		wantWarning  bool
	}{
		{name: "records", wantRecorded: true},
		{name: "held PR is left alone", holdErr: &refinery.PRHeldError{PRNumber: 1, Reason: "draft"}},
		{name: "failed hold check records nothing and warns", holdErr: boom, wantWarning: true},
		{name: "failed record warns", recordErr: boom, wantRecorded: true, wantWarning: true},
		{name: "provider that cannot record is silent", recordErr: fmt.Errorf("no: %w", refinery.ErrUnsupported), wantRecorded: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorded := false
			var warn bytes.Buffer
			recordHandoffWhenReviewable(1,
				func() error { return tt.holdErr },
				func() error { recorded = true; return tt.recordErr },
				&warn)
			if recorded != tt.wantRecorded {
				t.Errorf("recorded = %v, want %v", recorded, tt.wantRecorded)
			}
			if got := strings.Contains(warn.String(), "boom"); got != tt.wantWarning || (!tt.wantWarning && warn.Len() != 0) {
				t.Errorf("warning = %q, want warning %v", warn.String(), tt.wantWarning)
			}
		})
	}
}
