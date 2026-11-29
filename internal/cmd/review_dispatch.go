package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/steveyegge/gastown/internal/atomicfile"
	"github.com/steveyegge/gastown/internal/constants"
)

// reviewDispatch is the host's record of the review fix gt sling last
// dispatched to a polecat. gt done takes a remote polecat's push target from
// it: the same facts on the bead can be edited by the agent. The field names
// are distinct from an issue's, so that an exported issue never parses as one.
type reviewDispatch struct {
	Bead   string `json:"review_bead"`
	PR     int    `json:"review_pr"`
	Branch string `json:"review_branch"`
}

func reviewDispatchPath(townRoot, rigName, polecat string) (string, error) {
	for _, c := range []string{rigName, polecat} {
		if c == "" || c == "." || c == ".." || strings.ContainsAny(c, `/\`) {
			return "", fmt.Errorf("no review dispatch record for rig %q polecat %q", rigName, polecat)
		}
	}
	return filepath.Join(townRoot, rigName, constants.DirRuntime, "review-dispatch", polecat+".json"), nil
}

// recordReviewDispatch records what gt sling dispatched to targetAgent, if it
// is a polecat. A dispatch that is not a review fix with both its PR and branch
// named drops any record, so an older one never outlives it. A proxied caller
// is refused: the record is what the proxied agent must not be able to write.
func recordReviewDispatch(townRoot, targetAgent, beadID string, pr int, branch string) error {
	parts := strings.Split(targetAgent, "/")
	if len(parts) != 3 || parts[1] != "polecats" {
		return nil
	}
	if id := os.Getenv("GT_PROXY_IDENTITY"); id != "" {
		return fmt.Errorf("a review dispatch cannot be recorded through the proxy (caller %s)", id)
	}
	path, err := reviewDispatchPath(townRoot, parts[0], parts[2])
	if err != nil {
		return err
	}
	if pr <= 0 || branch == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	return atomicfile.EnsureDirAndWriteJSONWithPerm(path, reviewDispatch{Bead: beadID, PR: pr, Branch: branch}, 0o600)
}

// readReviewDispatch returns the record for a polecat, or nil when there is
// none.
func readReviewDispatch(townRoot, rigName, polecat string) (*reviewDispatch, error) {
	path, err := reviewDispatchPath(townRoot, rigName, polecat)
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
	if rec.Bead == "" || rec.PR <= 0 || rec.Branch == "" {
		return nil, fmt.Errorf("reading %s: incomplete record", path)
	}
	return &rec, nil
}
