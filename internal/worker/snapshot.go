package worker

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // G505: git's own object format, not a security check
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

// Git opens work tree paths by name some time after it has looked at them, so
// an agent that swaps one for a link in between has the host read a file of the
// agent's choosing. Git is therefore given no work tree: the host reads the
// tracked files itself, through an os.Root and openPlain, and hands git only
// their bytes.

const (
	modeFile       = "100644"
	modeExecutable = "100755"
	modeSymlink    = "120000"
	modeSubmodule  = "160000"
)

// DefaultMaxFileBytes is the largest file a snapshot reads unless configured
// otherwise. git holds all of what it reads from stdin in memory, so this also
// bounds what a file can cost the host, however sparse it is.
const DefaultMaxFileBytes int64 = 100 << 20

// overLimitError says a tracked path was too large to read.
type overLimitError struct{ size, limit int64 }

func (e *overLimitError) Error() string {
	return fmt.Sprintf("%d bytes is over the %d byte file limit", e.size, e.limit)
}

// Snapshot writes the tree of HEAD with every tracked path replaced by what the
// worktree holds at it now, and returns its ID. A path HEAD does not have is
// not added, and a submodule stays at the commit HEAD records. A path over the
// size limit is not read and stays as HEAD records it. Contents are stored byte
// for byte: .gitattributes conversions are not applied.
func (g *HostGit) Snapshot(ctx context.Context) (string, error) {
	// The index lives in a private 0700 temp dir: git recreates index files
	// with umask perms at whatever path GIT_INDEX_FILE names, so the
	// directory provides the isolation a shared /tmp path would lose.
	tmpDir, err := os.MkdirTemp("", "gt-checkpoint-*")
	if err != nil {
		return "", fmt.Errorf("temp index dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmpDir, "index")}

	if _, err := g.Run(ctx, env, "read-tree", g.head); err != nil {
		return "", err
	}
	var staged bytes.Buffer
	// Not Run, which trims: a path may end in white space.
	if err := g.pipe(ctx, env, nil, &staged, "ls-files", "--stage", "-z"); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(g.worktree)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()

	var changes bytes.Buffer
	for entry := range strings.SplitSeq(staged.String(), "\x00") {
		meta, path, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || fields[0] == modeSubmodule {
			continue
		}
		mode, id, err := g.stageFile(ctx, root, path, fields[0], fields[1])
		// One large file, which may be an untouched asset whose HEAD blob is
		// only a filter's pointer, must not cost the rest of the checkpoint.
		var over *overLimitError
		if errors.As(err, &over) {
			if g.onSkip != nil {
				g.onSkip(path, over)
			}
			continue
		}
		if err != nil {
			return "", fmt.Errorf("snapshot of %q: %w", path, err)
		}
		if mode != fields[0] || id != fields[1] {
			// update-index takes mode 0 to mean removal.
			fmt.Fprintf(&changes, "%s %s\t%s\x00", mode, id, path)
		}
	}
	if changes.Len() > 0 {
		if err := g.pipe(ctx, env, &changes, io.Discard, "update-index", "-z", "--index-info"); err != nil {
			return "", err
		}
	}
	return g.Run(ctx, env, "write-tree")
}

// stageFile returns the mode and blob ID of what the worktree holds at the
// tracked path, storing the blob if it differs from id. Mode "0" means the
// path is gone.
func (g *HostGit) stageFile(ctx context.Context, root *os.Root, path, mode, id string) (string, string, error) {
	removed := strings.Repeat("0", len(id))
	fi, err := lstatTracked(root, path)
	if err != nil {
		return "", "", err
	}
	switch {
	case fi == nil || fi.IsDir():
		return "0", removed, nil
	case fi.Mode()&fs.ModeSymlink != 0:
		// The link itself is the content; nothing follows it.
		target, err := root.Readlink(path)
		if err != nil {
			return "", "", err
		}
		newID, err := g.storeBlob(ctx, strings.NewReader(target), int64(len(target)), id)
		return modeSymlink, newID, err
	}

	f, _, err := openPlain(root, path)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil {
		return "", "", err
	}
	newMode := modeFile
	switch {
	case runtime.GOOS == "windows":
		// No executable bit or links to read back: keep what HEAD records.
		newMode = mode
	case opened.Mode()&0100 != 0:
		newMode = modeExecutable
	}
	newID, err := g.storeBlob(ctx, f, opened.Size(), id)
	return newMode, newID, err
}

// lstatTracked describes what is at the slash-separated path, following no
// link. It returns nil if the path is gone, which includes a parent that is no
// longer a directory.
func lstatTracked(root *os.Root, path string) (fs.FileInfo, error) {
	for i := 0; ; i++ {
		if i < len(path) && path[i] != '/' {
			continue
		}
		fi, err := root.Lstat(path[:i])
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil, nil
		}
		if err != nil || i == len(path) {
			return fi, err
		}
		if !fi.IsDir() {
			return nil, nil
		}
	}
}

// storeBlob returns the ID of the first size bytes of content, writing the blob
// only if it is not have. Content over the size limit is not read: it returns an
// *overLimitError.
func (g *HostGit) storeBlob(ctx context.Context, content io.ReadSeeker, size int64, have string) (string, error) {
	limit := g.maxFileBytes
	if limit <= 0 {
		limit = DefaultMaxFileBytes
	}
	if size > limit {
		return "", &overLimitError{size: size, limit: limit}
	}
	var h hash.Hash = sha1.New() //nolint:gosec // G401: git's object ID
	if len(have) == 64 {
		h = sha256.New()
	}
	fmt.Fprintf(h, "blob %d\x00", size)
	if _, err := io.CopyN(h, ctxReader{ctx, content}, size); err != nil {
		return "", fmt.Errorf("reading: %w", err)
	}
	if fmt.Sprintf("%x", h.Sum(nil)) == have {
		return have, nil
	}
	if _, err := content.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	// LimitReader also hides the *os.File, so git gets a pipe and never a
	// descriptor on the worktree.
	var out bytes.Buffer
	err := g.pipe(ctx, nil, io.LimitReader(content, size), &out, "hash-object", "-w", "--no-filters", "--stdin")
	return strings.TrimSpace(out.String()), err
}

// ctxReader stops a long read once ctx is done.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
