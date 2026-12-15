// The mutations that are a single filesystem call, plus the policy the API needs
// and vfs deliberately does not carry: what an existing name means, what "not
// empty" means, and how a rename refuses to replace what is already there.
package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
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
		// Dropping the old name is only safe while it still names the file that
		// was linked: a concurrent delete-and-upload can replace it in between,
		// and unlinking then would delete the new file. No filesystem here has
		// an unlink-if-same-inode, so this narrows the window rather than closing
		// it — the check is one stat away from the unlink.
		same, err := fsys.SameFile(rel, target)
		if err != nil {
			return err
		}
		if !same {
			// Take back the name we added: the rename is not happening, and the
			// file that appeared at the old name is not ours to remove.
			_ = fsys.Remove(target)
			return fmt.Errorf("%w: %s", ErrSourceReplaced, rel)
		}
		if err := fsys.Remove(rel); err != nil {
			// The new name is already the file's; failing to drop the old one
			// leaves one file with two names. Worth reporting, not worth undoing
			// (undoing could itself fail, and the client refreshes either way).
			return err
		}
		return nil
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
