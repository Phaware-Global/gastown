package reviewer

import "os"

// There are no tmux servers to stop on Windows.
func ownedByCurrentUser(os.FileInfo) bool { return false }

// The sandbox cannot be checked on Windows, so it is never available there.
func ownedByRootOrCurrentUser(os.FileInfo) bool { return false }
