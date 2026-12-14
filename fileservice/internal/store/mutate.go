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

// CreateDirectory makes one directory and gives it to the space's owner.
//
// One level per call, which is how a directory upload walks down a tree (§8.2):
// a missing parent is an error rather than something this creates silently.
// An existing name is not an error when it is already a directory — the caller
// reuses it — and a conflict when it is anything else.
func CreateDirectory(fsys *vfs.FS, rel string, uid, gid int) error {
	err := fsys.Mkdir(rel, dirMode)
	switch {
	case err == nil:
		return fsys.ChownNoFollow(rel, uid, gid)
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
// that is already taken.
//
// A file is moved with the atomic no-overwrite primitive: the new name is taken
// or the call fails with vfs.ErrExists, and nothing already there is touched. A
// directory gets that promise only from a check first — link refuses directories,
// and this filesystem has no renameat2 to refuse with (measured: EINVAL on
// CephFS, see vfs). The window that leaves is stated rather than hidden: two
// callers renaming different entries onto one name at the same instant can have
// the later one win. That is the one gap in this API's no-overwrite promise.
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
