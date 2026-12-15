// The mutations that are a single filesystem call, plus the policy the API needs
// and vfs deliberately does not carry: what an existing name means, what "not
// empty" means, and how a rename refuses to replace what is already there.
package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"

	"github.com/suanova/cubestack/fileservice/internal/vfs"
)

// dirMode is what a directory the API creates gets; the owner comes from the
// space type, not from this.
const dirMode = 0o755

// ErrNotADirectory reports a create whose name is taken by something that is not
// a directory — a conflict the caller answers as one, not an internal fault.
var ErrNotADirectory = errors.New("not a directory")

// ErrSourceReplaced reports a rename whose source stopped being the file that
// was linked: the rename did not happen, and the caller should re-read.
var ErrSourceReplaced = errors.New("the source was replaced during the rename")

// CreateDirectory makes one directory and gives it to the space's owner: one
// level per call, as a directory upload walks down a tree, with an existing
// directory reused and anything else at that name a conflict (§8.2).
func CreateDirectory(fsys *vfs.FS, rel string, uid, gid int) error {
	err := fsys.Mkdir(rel, dirMode)
	switch {
	case err == nil:
		if err := fsys.ChownNoFollow(rel, uid, gid); err != nil {
			// A directory the space's user cannot write to is worse than none:
			// take back the name we just created, as an upload does.
			_ = fsys.Remove(rel)
			return err
		}
		return nil
	case errors.Is(err, vfs.ErrExists):
		info, statErr := fsys.Stat(rel)
		if statErr != nil {
			return statErr
		}
		if info.IsDir() {
			return nil
		}
		return fmt.Errorf("%w: %s", ErrNotADirectory, rel)
	default:
		return err
	}
}

// Rename moves one entry within its own directory and refuses to replace a name
// that is taken. A file is moved atomically (link + unlink); a directory only
// after a check, because link refuses directories and this filesystem has no
// renameat2 — the window that leaves is stated under vfs.Rename.
func Rename(fsys *vfs.FS, rel, newName string) error {
	if err := vfs.Name(newName); err != nil {
		return err
	}
	dir := path.Dir(rel)
	if dir == "" {
		dir = "."
	}
	target := join(dir, newName)
	if target == rel {
		// The name asked for is the name it has: nothing to do, and not a
		// conflict with itself.
		return nil
	}
	info, err := fsys.Stat(rel)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		if err := fsys.Link(rel, target); err != nil {
			return err
		}
		return finishFileRename(fsys, rel, target, info)
	}
	switch _, err := fsys.Stat(target); {
	case err == nil:
		return fmt.Errorf("%w: %s", vfs.ErrExists, target)
	case errors.Is(err, fs.ErrNotExist):
	default:
		return err
	}
	return fsys.Rename(rel, target)
}

// finishFileRename is the second half of a file rename, after the link: both
// names identify `linked` at that moment. Dropping the old name is safe only
// while it is still `linked`, and taking back the new name is safe only while
// it is too — a concurrent delete-and-upload can replace either name in
// between. Each check is a stat before its unlink; no filesystem here has an
// unlink-if-same-inode, so the window is narrowed, not closed.
func finishFileRename(fsys *vfs.FS, rel, target string, linked os.FileInfo) error {
	dst, err := fsys.Stat(target)
	if err != nil {
		return err
	}
	src, err := fsys.Stat(rel)
	if err != nil {
		return err
	}
	switch {
	case os.SameFile(linked, src) && os.SameFile(linked, dst):
		if err := fsys.Remove(rel); err != nil {
			// The new name is already the file's; failing to drop the old one
			// leaves one file with two names. Worth reporting, not worth undoing
			// (undoing could itself fail, and the client refreshes either way).
			return err
		}
		return nil
	case os.SameFile(linked, dst):
		// The old name was replaced after the link. Do not unlink the destination
		// even though it is still the linked file: a replacement could arrive
		// between this check and the unlink, and a name left over is recoverable
		// where a deleted replacement is not.
		return fmt.Errorf("%w: %s", ErrSourceReplaced, rel)
	case os.SameFile(linked, src):
		// The new name was replaced by another file: leave it alone — it is
		// not ours to remove.
		return fmt.Errorf("%w: %s", vfs.ErrExists, target)
	default:
		return fmt.Errorf("%w: %s", ErrSourceReplaced, rel)
	}
}

// Delete removes one entry, or a whole subtree when the caller says so, and
// answers how many entries it removed. The count is how a caller tells a partial
// delete from a refused one: the API reports it alongside the error (§8.2).
func Delete(ctx context.Context, fsys *vfs.FS, rel string, recursive bool, limits vfs.RemoveLimits) (int, error) {
	if !recursive {
		if err := fsys.Remove(rel); err != nil {
			return 0, err
		}
		return 1, nil
	}
	return fsys.RemoveTree(ctx, rel, limits)
}
