package polecat

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/steveyegge/gastown/internal/constants"
	"github.com/steveyegge/gastown/internal/style"
)

// ReviewDispatchPath is the host's record of the review fix dispatched to the
// polecat name in the rig at rigPath.
func ReviewDispatchPath(rigPath, name string) string {
	return filepath.Join(rigPath, constants.DirRuntime, "review-dispatch", name+".json")
}

// DropReviewDispatch removes that record.
func DropReviewDispatch(rigPath, name string) error {
	if err := os.Remove(ReviewDispatchPath(rigPath, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// A record must not outlive the polecat or pass to the name's next user.
func (m *Manager) dropReviewDispatch(name string) {
	if err := DropReviewDispatch(m.rig.Path, name); err != nil {
		style.PrintWarning("could not drop the review dispatch record of %s: %v", name, err)
	}
}
