package git

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// FetchPRForCoverage updates remote's tracking ref for base and fetches the
// PR's head commits, so both can be inspected locally.
func (g *Git) FetchPRForCoverage(remote, base string, prNumber int) error {
	_, err := g.run("fetch", "--no-tags", remote,
		fmt.Sprintf("+refs/heads/%s:refs/remotes/%s/%s", base, remote, base),
		fmt.Sprintf("refs/pull/%d/head", prNumber))
	return err
}

// OwnDiffID fingerprints what head changes relative to its merge base with
// base: the patch-id of that diff taken without context lines, plus a digest of
// each path's status and mode, which patch-id ignores.
//
// It detects a change to which lines are added or removed in which file,
// including whitespace, because indentation is meaning in YAML, Python and
// Makefiles. It does not detect where in a file a hunk sits: moving an added
// line, or removing the same lines from a different function, gives the same
// ID. So equal IDs do not show that two commits make the same change; a caller
// that needs that must also constrain how one commit follows from the other. In
// exchange, a base change next to the PR's lines does not move the ID.
func (g *Git) OwnDiffID(base, head string) (string, error) {
	mergeBase, err := g.MergeBase(base, head)
	if err != nil {
		return "", err
	}
	diffArgs := func(format ...string) []string {
		args := []string{"-c", "core.quotePath=true", "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames"}
		return append(append(args, format...), mergeBase, head, "--")
	}
	patch, err := g.runRaw(nil, diffArgs("-U0", "--inter-hunk-context=0", "--full-index", "--src-prefix=a/", "--dst-prefix=b/")...)
	if err != nil {
		return "", err
	}
	out, err := g.runRaw(strings.NewReader(patch), "patch-id", "--verbatim")
	if err != nil {
		return "", err
	}
	id := "empty"
	if fields := strings.Fields(out); len(fields) > 0 {
		id = fields[0]
	}
	raw, err := g.runRaw(nil, diffArgs("--raw", "-z")...)
	if err != nil {
		return "", err
	}
	// -z raw output alternates ":oldmode newmode oldoid newoid status" and path.
	// Blob IDs are left out: they move when the base changes the same file.
	var shape strings.Builder
	for _, field := range strings.Split(raw, "\x00") {
		if meta := strings.Fields(field); strings.HasPrefix(field, ":") && len(meta) == 5 {
			field = meta[0] + " " + meta[1] + " " + meta[4]
		}
		shape.WriteString(field + "\x00")
	}
	return fmt.Sprintf("%s.%x", id, sha256.Sum256([]byte(shape.String()))), nil
}

// IsFirstParentAncestor reports whether following first parents from head
// reaches ancestor. A commit that is missing locally is not an ancestor.
func (g *Git) IsFirstParentAncestor(ancestor, head string) (bool, error) {
	out, err := g.run("rev-list", "--first-parent", head)
	if err != nil {
		return false, err
	}
	for _, sha := range strings.Fields(out) {
		if sha == ancestor {
			return true, nil
		}
	}
	return false, nil
}

// CommitsNotCleanlyMergedFromBase names, by abbreviated SHA only, each commit
// on head's first-parent line after since that is anything other than an
// untouched merge of commits already in base: a commit with other than two
// parents, a merge whose second parent is not in base, or a merge whose tree
// differs from what git itself merges its parents to (a conflict resolved by
// hand, or content changed in the merge). Commit subjects are PR-authored
// text and are never returned. since must be a first-parent ancestor of head.
func (g *Git) CommitsNotCleanlyMergedFromBase(since, head, base string) ([]string, error) {
	out, err := g.run("log", "--first-parent", "--format=%H%x09%P%x09%T%x09%h", since+".."+head)
	if err != nil {
		return nil, err
	}
	var offending []string
	for _, line := range strings.Split(out, "\n") {
		parts := strings.SplitN(line, "\t", 4)
		if len(parts) != 4 {
			continue
		}
		parents := strings.Fields(parts[1])
		clean := len(parents) == 2
		if clean {
			if clean, err = g.IsAncestor(parents[1], base); err != nil {
				return nil, err
			}
		}
		if clean {
			if clean, err = g.mergeTreeIs(parents[0], parents[1], parts[2]); err != nil {
				return nil, err
			}
		}
		if !clean {
			offending = append(offending, parts[3])
		}
	}
	return offending, nil
}

// mergeTreeIs reports whether merging b into a without conflicts yields tree.
// A merge that conflicts cannot match: whatever was committed was resolved by
// hand.
func (g *Git) mergeTreeIs(a, b, tree string) (bool, error) {
	out, err := g.run("merge-tree", "--write-tree", a, b)
	if err != nil {
		// Exit status 1 is a conflicted merge; anything else is a failure.
		if strings.Contains(err.Error(), "exit status 1") {
			return false, nil
		}
		return false, err
	}
	return strings.TrimSpace(out) == tree, nil
}

// HasCommit reports whether sha names a commit present locally.
func (g *Git) HasCommit(sha string) (bool, error) {
	out, err := g.runRaw(strings.NewReader(sha+"\n"), "cat-file", "--batch-check=%(objecttype)")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) == "commit", nil
}

// EnsureCommit makes sure sha is present locally, fetching it from remote when
// it is not. A fetch failure is returned for the caller to treat as "cannot
// inspect".
func (g *Git) EnsureCommit(remote, sha string) error {
	if _, err := g.run("cat-file", "-e", sha+"^{commit}"); err == nil {
		return nil
	}
	_, err := g.run("fetch", "--no-tags", remote, sha)
	if err != nil {
		return err
	}
	_, err = g.run("cat-file", "-e", sha+"^{commit}")
	return err
}
