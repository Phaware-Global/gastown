package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"syscall"
)

// The agent can write its repository, so the host never lets git follow a path
// into it. Object files are copied out instead: through an os.Root, which no
// link can lead outside of whenever it is swapped in, and refusing links
// found in place. info/, and so any alternates file, is never read.

// maxBorrowedBytes bounds the copy, so a sparse file cannot fill the host's
// disk.
const maxBorrowedBytes = 8 << 30

var (
	looseDirName    = regexp.MustCompile(`^[0-9a-f]{2}$`)
	looseObjectName = regexp.MustCompile(`^([0-9a-f]{38}|[0-9a-f]{62})$`)
	packFileName    = regexp.MustCompile(`^pack-([0-9a-f]{40}|[0-9a-f]{64})\.(pack|idx)$`)
)

// borrowObjects makes dst hold the object files of the repository under root,
// and no others.
func borrowObjects(ctx context.Context, root *os.Root, dst string) error {
	const objects = ".git/objects"
	entries, err := readPlainDir(root, objects)
	if err != nil {
		return err
	}
	var dirs []string
	for _, e := range entries {
		if looseDirName.MatchString(e.Name()) {
			dirs = append(dirs, e.Name())
		}
	}
	// Packs last: git writes a pack before removing the loose objects it
	// holds, so an object moved during the copy is still picked up.
	dirs = append(dirs, "pack")

	keep := map[string]bool{}
	var total int64
	for _, dir := range dirs {
		files, err := readPlainDir(root, path.Join(objects, dir))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		name := looseObjectName
		if dir == "pack" {
			name = packFileName
		}
		for _, f := range files {
			if !name.MatchString(f.Name()) {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			rel := path.Join(dir, f.Name())
			target := filepath.Join(dst, filepath.FromSlash(rel))
			size, err := copyObject(root, path.Join(objects, rel), target, maxBorrowedBytes-total)
			if errors.Is(err, fs.ErrNotExist) {
				continue // repacked away since it was listed
			}
			if err != nil {
				return err
			}
			total += size
			keep[rel] = true
		}
	}
	return sweep(dst, keep)
}

// sweep removes what the worktree's repository no longer holds from dst.
// keep is keyed by slash-separated paths relative to dst.
func sweep(dst string, keep map[string]bool) error {
	root, err := os.OpenRoot(dst)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // nothing was copied
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || keep[p] {
			return err
		}
		return root.Remove(p)
	})
}

// copyObject copies one object file unless target already holds it (object
// files are named for their content and never change), and returns its size.
func copyObject(root *os.Root, src, target string, limit int64) (int64, error) {
	if fi, err := os.Stat(target); err == nil {
		return fi.Size(), nil
	}
	in, size, err := openPlain(root, src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	if size > limit {
		return 0, fmt.Errorf("worktree object store exceeds %d bytes", int64(maxBorrowedBytes))
	}
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return 0, err
	}
	// A leftover of an interrupted copy is not in keep, so it gets swept.
	tmp, err := os.CreateTemp(filepath.Dir(target), ".copy-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	_, err = io.CopyN(tmp, in, size)
	if err = errors.Join(err, tmp.Close()); err != nil {
		return 0, fmt.Errorf("copying %s: %w", src, err)
	}
	return size, os.Rename(tmp.Name(), target)
}

// checkPlain refuses a link anywhere along the slash-separated path name.
func checkPlain(root *os.Root, name string) error {
	for i := 0; i <= len(name); i++ {
		if i < len(name) && name[i] != '/' {
			continue
		}
		fi, err := root.Lstat(name[:i])
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink", name[:i])
		}
	}
	return nil
}

// openPlain opens a regular file reached through no link.
func openPlain(root *os.Root, name string) (*os.File, int64, error) {
	if err := checkPlain(root, name); err != nil {
		return nil, 0, err
	}
	// Non-blocking, so a pipe in the file's place cannot hang the open.
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", name)
	}
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, fi.Size(), nil
}

func readPlainDir(root *os.Root, name string) ([]fs.DirEntry, error) {
	if err := checkPlain(root, name); err != nil {
		return nil, err
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}
