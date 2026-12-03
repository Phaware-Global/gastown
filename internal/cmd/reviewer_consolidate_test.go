package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/steveyegge/gastown/internal/reviewer"
)

// captureReviewerStderr runs fn with os.Stderr redirected and returns what it
// wrote. Named distinctly from status_test.go's helper to avoid a collision.
func captureReviewerStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	done := make(chan string, 1)
	go func() {
		var b strings.Builder
		buf := make([]byte, 4096)
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				b.Write(buf[:n])
			}
			if rerr != nil {
				break
			}
		}
		done <- b.String()
	}()
	// restore is both deferred and called explicitly on the happy path,
	// guarded by sync.Once. fn() may call t.Fatalf, which runs
	// runtime.Goexit and unwinds only through deferred calls — without the
	// defer, a Fatalf inside fn() skips the restore and leaves os.Stderr
	// pointed at this pipe for the rest of the test binary. But the restore
	// must also run BEFORE the blocking `<-done` receive below (which only
	// unblocks once w is closed), so the happy path can't rely on defer
	// alone or it would deadlock waiting on a pipe it never closed.
	var once sync.Once
	restore := func() {
		once.Do(func() {
			os.Stderr = orig
			_ = w.Close()
		})
	}
	defer restore()
	fn()
	restore()
	return <-done
}

const consolidateTestSHA = "0123456789abcdef"

func runResultPass(t *testing.T, dir string, r reviewer.PerspectiveResult) {
	t.Helper()
	if r.Findings == nil {
		r.Findings = []reviewer.Finding{}
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	runStubPass(t, dir, r.Perspective, consolidateTestSHA, string(data))
}

func setConsolidateFlags(t *testing.T, out string) {
	t.Helper()
	reviewerConsolidateOut, reviewerConsolidateSHA, reviewerConsolidatePR = out, consolidateTestSHA, 7
	t.Cleanup(func() { reviewerConsolidateOut, reviewerConsolidateSHA, reviewerConsolidatePR = "", "", 0 })
}

// The verdict notice must reach EVERY invocation, not just --out mode. Posting
// is irreversible and the Reviewer cannot clear its own review, so the
// sanctioned `consolidate | post --findings -` pipe (which has no --out) must
// still reveal the event at the last reversible step.
func TestRunReviewerConsolidate_AnnouncesTheEventInBothModes(t *testing.T) {
	dir := stubReviewerPasses(t, "adversarial")
	runResultPass(t, dir, reviewer.PerspectiveResult{Perspective: "adversarial", Verdict: "no findings"})

	for _, tc := range []struct{ name, out string }{
		{"stdout mode", ""},
		{"--out mode", filepath.Join(dir, "findings.json")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setConsolidateFlags(t, tc.out)

			stderr := captureReviewerStderr(t, func() {
				if err := runReviewerConsolidate(nil, nil); err != nil {
					t.Fatalf("consolidate: %v", err)
				}
			})
			if !strings.Contains(stderr, "will post as APPROVE") {
				t.Errorf("stderr did not announce the event: %q", stderr)
			}
		})
	}
}

func TestRunReviewerConsolidate_OnlyNamesADispositionThatActuallyRaisedTheVerdict(t *testing.T) {
	dir := stubReviewerPasses(t, "security")

	// A disposition that RAISES the verdict above the severity tally: say so.
	runResultPass(t, dir, reviewer.PerspectiveResult{
		Perspective: "security", Verdict: "BLOCK: architectural", Disposition: "request_changes",
	})
	setConsolidateFlags(t, "")
	stderr := captureReviewerStderr(t, func() {
		if err := runReviewerConsolidate(nil, nil); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(stderr, "raised from APPROVE") {
		t.Errorf("an escalating disposition must be named as the cause: %q", stderr)
	}

	// A disposition the floor ABSORBED (it agrees with, or is below, the tally)
	// changed nothing — naming it as the cause of a block sends the reader to the
	// wrong lens.
	runResultPass(t, dir, reviewer.PerspectiveResult{
		Perspective: "security", Verdict: "advisory", Disposition: "comment",
		Findings: []reviewer.Finding{{
			Path: "a.go", Line: 1, Priority: "high", Title: "boom", Body: "b", Perspective: "security",
		}},
	})
	stderr = captureReviewerStderr(t, func() {
		if err := runReviewerConsolidate(nil, nil); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(stderr, "will post as REQUEST_CHANGES") {
		t.Errorf("expected the severity-derived block: %q", stderr)
	}
	if strings.Contains(stderr, "raised from") {
		t.Errorf("a disposition the floor absorbed must not be named as the cause: %q", stderr)
	}
}

// stubConsolidateInputs is stubReviewerPasses with a fixed derived diff base.
func stubConsolidateInputs(t *testing.T, derivedBase string, enabled ...string) string {
	t.Helper()
	dir := stubReviewerPasses(t, enabled...)
	origBase := resolveConsolidateBaseSHA
	resolveConsolidateBaseSHA = func(int, string) string { return derivedBase }
	t.Cleanup(func() {
		resolveConsolidateBaseSHA = origBase
		reviewerConsolidateBaseSHA, reviewerConsolidateBaseReason = "", ""
	})
	return dir
}

func TestRunReviewerConsolidate_RequiresEveryEnabledPerspective(t *testing.T) {
	dir := stubConsolidateInputs(t, "", "adversarial", "security")
	runResultPass(t, dir, reviewer.PerspectiveResult{Perspective: "adversarial", Verdict: "no findings"})
	out := filepath.Join(dir, "findings.json")
	setConsolidateFlags(t, out)

	err := runReviewerConsolidate(nil, nil)
	if err == nil || !strings.Contains(err.Error(), `"security": no receipt`) {
		t.Fatalf("err = %v, want the missing perspective named", err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Error("findings written despite the refusal")
	}
	runResultPass(t, dir, reviewer.PerspectiveResult{Perspective: "security", Verdict: "no findings"})
	if err := runReviewerConsolidate(nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestRunReviewerConsolidate_BaseOverrideNeedsAShownReason(t *testing.T) {
	const derived, later = "aaaaaaaaaaaa", "bbbbbbbbbbbb"
	tests := []struct {
		name, derived, base, reason, wantErr, wantDisclosed string
	}{
		{name: "differs from the derived base", derived: derived, base: later, wantErr: "--base-reason"},
		{name: "derived base unknown", base: later, wantErr: "--base-reason"},
		{name: "not an object name", derived: derived, base: "HEAD^", reason: "r", wantErr: "commit"},
		{name: "reason without an override", derived: derived, reason: "r", wantErr: "--base-sha"},
		{name: "multi-line reason", derived: derived, base: later, reason: "a\nb", wantErr: "one line"},
		{name: "reason given", derived: derived, base: later, reason: "stacked on another branch",
			wantDisclosed: "set the diff base to bbbbbbbbbbbb, not the derived one: stacked on another branch"},
		{name: "same as the derived base", derived: derived, base: derived[:8]},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := stubConsolidateInputs(t, tc.derived, "adversarial")
			runResultPass(t, dir, reviewer.PerspectiveResult{Perspective: "adversarial", Verdict: "ok"})
			setConsolidateFlags(t, filepath.Join(dir, "findings.json"))
			reviewerConsolidateBaseSHA, reviewerConsolidateBaseReason = tc.base, tc.reason

			err := runReviewerConsolidate(nil, nil)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(reviewerConsolidateOut)
			if err != nil {
				t.Fatal(err)
			}
			fs, err := reviewer.ParseFindings(data)
			if err != nil {
				t.Fatal(err)
			}
			body := fs.SummaryBody(consolidateTestSHA)
			if tc.wantDisclosed == "" {
				if strings.Contains(body, "diff base") {
					t.Errorf("no override to disclose:\n%s", body)
				}
			} else if !strings.Contains(body, tc.wantDisclosed) {
				t.Errorf("missing %q in:\n%s", tc.wantDisclosed, body)
			}
		})
	}
}
