package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/atomicfile"
	"github.com/steveyegge/gastown/internal/git"
	"github.com/steveyegge/gastown/internal/polecat"
	"github.com/steveyegge/gastown/internal/style"
)

// reviewDispatchTTL is how long a record authorizes a publish.
const reviewDispatchTTL = 24 * time.Hour

// reviewPRHead reads a PR from the rig's clone. A seam for tests.
var reviewPRHead = func(rigPath string, pr int) (git.PRHead, error) {
	return git.NewGit(filepath.Join(rigPath, "mayor", "rig")).GhPrHead(pr)
}

// reviewDispatch is the host's record of the review fix gt sling last
// dispatched to a polecat. gt done takes a remote polecat's push target from
// it, not from the agent-editable bead, for one publish of that bead by that
// polecat onto that PR head. The field names are distinct from an issue's, so
// that an exported issue never parses as one.
type reviewDispatch struct {
	Bead    string    `json:"review_bead"`
	PR      int       `json:"review_pr"`
	Branch  string    `json:"review_branch"`
	Polecat string    `json:"review_polecat"` // rig/name
	Head    string    `json:"review_head"`    // the PR's head at dispatch
	Issued  time.Time `json:"review_issued"`
}

func reviewDispatchPath(townRoot, rigName, name string) (string, error) {
	for _, c := range []string{rigName, name} {
		if c == "" || c == "." || c == ".." || strings.ContainsAny(c, `/\`) {
			return "", fmt.Errorf("no review dispatch record for rig %q polecat %q", rigName, name)
		}
	}
	return polecat.ReviewDispatchPath(filepath.Join(townRoot, rigName), name), nil
}

// storeDispatchFields stores a dispatch's fields on its bead, after writing
// targetAgent's review-dispatch record or, for anything but a review fix,
// clearing it. Every dispatch path goes through it.
func storeDispatchFields(townRoot, targetAgent, beadID string, updates beadFieldUpdates) error {
	if err := recordReviewDispatch(townRoot, targetAgent, beadID, updates.ReviewPR, updates.ReviewBranch); err != nil {
		style.PrintWarning("could not record the review dispatch (a remote polecat's fix will not be published): %v", err)
	}
	return storeFieldsInBeadFn(beadID, updates)
}

// recordReviewDispatch revokes every earlier grant for the bead and for the
// target, then records what was dispatched to targetAgent, if it is a polecat.
// A proxied caller may revoke, which only removes authority, but is refused a
// new record: that is what the proxied agent must not be able to write.
func recordReviewDispatch(townRoot, targetAgent, beadID string, pr int, branch string) error {
	// The bead may be leaving another polecat, in any rig.
	pattern := filepath.ToSlash(polecat.ReviewDispatchPath("*", "*"))
	held, _ := fs.Glob(os.DirFS(townRoot), pattern) // fails only on a bad pattern
	for _, p := range held {
		rigName, _, _ := strings.Cut(p, "/")
		dropReviewDispatchFor(townRoot, rigName, strings.TrimSuffix(path.Base(p), ".json"), beadID)
	}
	parts := strings.Split(targetAgent, "/")
	if len(parts) != 3 || parts[1] != "polecats" {
		return nil
	}
	file, err := reviewDispatchPath(townRoot, parts[0], parts[2])
	if err != nil {
		return err
	}
	rigPath := filepath.Join(townRoot, parts[0])
	if err := polecat.DropReviewDispatch(rigPath, parts[2]); err != nil {
		return err
	}
	if pr <= 0 || branch == "" {
		return nil
	}
	if id := os.Getenv("GT_PROXY_IDENTITY"); id != "" {
		return fmt.Errorf("a review dispatch cannot be recorded through the proxy (caller %s)", id)
	}
	head, err := reviewPRHead(rigPath, pr)
	if err != nil {
		return fmt.Errorf("reading PR #%d: %w", pr, err)
	}
	rec := reviewDispatch{Bead: beadID, PR: pr, Branch: branch, Polecat: parts[0] + "/" + parts[2], Head: head.SHA, Issued: time.Now().UTC()}
	return atomicfile.EnsureDirAndWriteJSONWithPerm(file, rec, 0o600)
}

// dropReviewDispatchFor removes the polecat's record if it is for issueID, so
// that it authorizes no further publish of it.
func dropReviewDispatchFor(townRoot, rigName, name, issueID string) {
	rec, err := readReviewDispatch(townRoot, rigName, name)
	if err == nil && rec != nil && rec.Bead == issueID {
		err = polecat.DropReviewDispatch(filepath.Join(townRoot, rigName), name)
	}
	if err != nil {
		style.PrintWarning("could not drop the review dispatch record of %s: %v", name, err)
	}
}

// readReviewDispatch returns the record for a polecat, or nil when there is
// none.
func readReviewDispatch(townRoot, rigName, name string) (*reviewDispatch, error) {
	path, err := reviewDispatchPath(townRoot, rigName, name)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: built from validated names under the town root
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rec reviewDispatch
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("reading %s: more than one record", path)
	}
	if rec.Bead == "" || rec.PR <= 0 || rec.Branch == "" || rec.Head == "" || rec.Issued.IsZero() {
		return nil, fmt.Errorf("reading %s: incomplete record", path)
	}
	if rec.Polecat != rigName+"/"+name {
		return nil, fmt.Errorf("reading %s: the record was issued for %q", path, rec.Polecat)
	}
	return &rec, nil
}
