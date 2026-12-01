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
// base. It is the patch-id of that diff taken without context lines, so a base
// change next to the PR's lines does not move it. It is whitespace-sensitive because
// indentation is meaning in YAML, Python and Makefiles, plus a digest of each
// path's status and mode, which patch-id ignores.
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

// CommitsNotMergedFromBase describes each commit on head's first-parent line
// after since that is anything other than a merge of commits already in base.
// since must be a first-parent ancestor of head.
func (g *Git) CommitsNotMergedFromBase(since, head, base string) ([]string, error) {
	out, err := g.run("log", "--first-parent", "--format=%H%x09%P%x09%h %s", since+".."+head)
	if err != nil {
		return nil, err
	}
	var offending []string
	for _, line := range strings.Split(out, "\n") {
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		parents := strings.Fields(parts[1])
		fromBase := len(parents) > 1
		for i := 1; fromBase && i < len(parents); i++ {
			if fromBase, err = g.IsAncestor(parents[i], base); err != nil {
				return nil, err
			}
		}
		if !fromBase {
			offending = append(offending, parts[2])
		}
	}
	return offending, nil
}
