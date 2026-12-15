// The write side of one space directory: the same os.Root and the same
// per-component symlink check as the read side, so a write cannot reach a path
// a read would refuse. The commit is Link, not renameat2 — see docs/probes.
package vfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

var (
	ErrExists   = errors.New("already exists")
	ErrNotEmpty = errors.New("directory is not empty")
)

// TempDirName is the per-space staging directory an upload is written through
// before it is committed. It is hidden from the file API: listings omit it (so
// archives omit it too), and no request may name it.
const TempDirName = ".cubestack-tmp"

// Reserved reports whether a space-relative path names the staging directory or
// something inside it: the API hides and refuses it, while a mounted dev
// environment can still see it.
func Reserved(rel string) bool {
	return rel == TempDirName || strings.HasPrefix(rel, TempDirName+"/")
}

// ownRootMode is what a platform-created space's root gets on first write: the
// environment's own user owns it, and 0755 leaves the service (root) and the
// owner both able to write.
const ownRootMode = 0o755

// checkParent verifies every component above the last one. The last component is
// the name being created or looked up, so it is deliberately not checked here:
// whether it may exist is the operation's own question, and the kernel answers
// that one atomically.
func (f *FS) checkParent(rel string) error {
	if rel == "." {
		return fmt.Errorf("%w: %q names the space root", ErrBadPath, rel)
	}
	dir, base := path.Split(rel)
	if dir == "" {
		dir = "."
	}
	if base == "" || base == "." || base == ".." {
		return fmt.Errorf("%w: %q does not name an entry", ErrBadPath, rel)
	}
	return f.check(dir)
}

// join is the space-relative join the rest of the package uses.
func join(dir, name string) string {
	if dir == "." {
		return name
	}
	return dir + "/" + name
}

// InitRoot gives the space root to the owner its type implies, but only while
// CSI's root-owned one is still there: the design asks for this once, and a
// tenant's own chown is theirs to keep (design §5.4).
func (f *FS) InitRoot(uid, gid int) error {
	info, err := f.root.Stat(".")
	if err != nil {
		return err
	}
	if !ownedByRoot(info) {
		return nil
	}
	// Mode before owner: the service is root without CAP_FOWNER, so once the
	// directory belongs to the space's user it may no longer chmod it.
	if err := f.root.Chmod(".", ownRootMode); err != nil {
		if f.rootHandedOver() {
			return nil
		}
		return err
	}
	if err := f.root.Chown(".", uid, gid); err != nil {
		if f.rootHandedOver() {
			return nil
		}
		return err
	}
	return nil
}

// rootHandedOver reports whether a concurrent first write has already given the
// root to the space's owner: the losing chmod/chown is then a harmless race.
func (f *FS) rootHandedOver() bool {
	info, err := f.root.Stat(".")
	return err == nil && !ownedByRoot(info)
}

// ownedByRoot reports whether a directory is still the root-owned one CSI
// provisioned. A platform whose Stat does not carry a uid is treated as "not
// ours to initialize" rather than as an error.
func ownedByRoot(info os.FileInfo) bool {
	sys, ok := info.Sys().(*syscall.Stat_t)
	return ok && sys.Uid == 0 && sys.Gid == 0
}

// splitRel splits a space-relative path into its parent directory and leaf name.
func splitRel(rel string) (string, string) {
	dir, base := path.Split(rel)
	dir = strings.TrimSuffix(dir, "/")
	if dir == "" {
		dir = "."
	}
	return dir, base
}

// ChownNoFollow gives the entry at rel to uid/gid on its own descriptor, and
// only while it still names expected — a symlink or a replacement is refused.
func (f *FS) ChownNoFollow(rel string, expected os.FileInfo, uid, gid int) error {
	if err := f.checkParent(rel); err != nil {
		return err
	}
	dir, base := splitRel(rel)
	parent, err := f.openDirAt(dir)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	fd, err := unix.Openat(int(parent.Fd()), base, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), base)
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if expected != nil && !os.SameFile(expected, info) {
		return fmt.Errorf("chown %s: the entry is no longer the one created", rel)
	}
	return unix.Fchown(int(file.Fd()), uid, gid)
}

// Mkdir creates one directory. Its parent must already exist: the API creates a
// tree one level at a time (design §8.2). An existing name is ErrExists, which
// the caller turns into "fine" or "conflict" depending on what it found there.
func (f *FS) Mkdir(rel string, perm os.FileMode) error {
	if err := f.checkParent(rel); err != nil {
		return err
	}
	if err := f.root.Mkdir(rel, perm); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%w: %s", ErrExists, rel)
		}
		return err
	}
	return nil
}

// CreateExclusive creates a file that must not already exist, which is how an
// upload's staging file is made: a name that cannot be reused, so two uploads
// can never share one.
func (f *FS) CreateExclusive(rel string, perm os.FileMode) (*os.File, error) {
	if err := f.checkParent(rel); err != nil {
		return nil, err
	}
	file, err := f.root.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("%w: %s", ErrExists, rel)
		}
		return nil, err
	}
	return file, nil
}

// Link creates newRel as a second name for oldRel, and is the commit step of an
// upload: it either takes the name or fails with ErrExists, and an entry that is
// already there is never touched. Both parents are opened without following
// symlinks and linkat runs relative to those descriptors.
func (f *FS) Link(oldRel, newRel string) error {
	if err := f.check(oldRel); err != nil {
		return err
	}
	if err := f.checkParent(newRel); err != nil {
		return err
	}
	srcDir, srcBase := splitRel(oldRel)
	dstDir, dstBase := splitRel(newRel)
	srcParent, err := f.openDirAt(srcDir)
	if err != nil {
		return err
	}
	defer func() { _ = srcParent.Close() }()
	dstParent, err := f.openDirAt(dstDir)
	if err != nil {
		return err
	}
	defer func() { _ = dstParent.Close() }()
	var st unix.Stat_t
	if err := unix.Fstatat(int(srcParent.Fd()), srcBase, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return fmt.Errorf("%w: %s", ErrSymlink, oldRel)
	}
	if err := unix.Linkat(int(srcParent.Fd()), srcBase, int(dstParent.Fd()), dstBase, 0); err != nil {
		if errors.Is(err, syscall.EEXIST) {
			return fmt.Errorf("%w: %s", ErrExists, newRel)
		}
		return err
	}
	return nil
}

// Rename moves one entry within the space, with no no-overwrite promise:
// rename(2) replaces a target and nothing here can refuse atomically. A caller
// that needs the promise moves files with Link+Remove, and must check first for
// a directory — where two callers racing onto one name can have the later win.
func (f *FS) Rename(oldRel, newRel string) error {
	if oldRel == "." {
		return fmt.Errorf("%w: the space root cannot be renamed", ErrBadPath)
	}
	if err := f.check(oldRel); err != nil {
		return err
	}
	if err := f.checkParent(newRel); err != nil {
		return err
	}
	return f.root.Rename(oldRel, newRel)
}

// Remove deletes one entry: a file, a symlink, a special file, or an empty
// directory. Only the components above it are checked, never the target's own
// type — unlink and rmdir do not follow a symlink, so removing one deletes the
// link and nothing else.
func (f *FS) Remove(rel string) error {
	if err := f.checkParent(rel); err != nil {
		return err
	}
	if err := f.root.Remove(rel); err != nil {
		if errors.Is(err, syscall.ENOTEMPTY) {
			return fmt.Errorf("%w: %s", ErrNotEmpty, rel)
		}
		return err
	}
	return nil
}

// RemoveLimits bounds a recursive delete. Entries counts every entry the call
// removes, across the whole tree; MaxEntries bounds it the way a listing's scan
// budget bounds a page.
type RemoveLimits struct {
	MaxDepth   int
	MaxEntries int
}

// RemoveTree deletes rel and everything under it, depth-first, and answers how
// many entries it removed. Every step goes relative to an open directory
// handle, so a name swapped for a symlink after it is listed cannot redirect
// the delete into another directory.
func (f *FS) RemoveTree(ctx context.Context, rel string, limits RemoveLimits) (int, error) {
	if rel == "." {
		return 0, fmt.Errorf("%w: the space root cannot be deleted", ErrBadPath)
	}
	if err := f.checkParent(rel); err != nil {
		return 0, err
	}
	dir, base := splitRel(rel)
	parent, err := f.openDirAt(dir)
	if err != nil {
		return 0, err
	}
	defer func() { _ = parent.Close() }()
	return f.removeAt(ctx, parent, base, rel, limits)
}

// openDirAt opens rel under the space root one component at a time, refusing a
// symlink at every step: the per-component check can go stale before an
// operation, whereas this walk opens each step from the last descriptor.
func (f *FS) openDirAt(rel string) (*os.File, error) {
	cur, err := f.root.OpenFile(".", os.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	prefix := ""
	for _, comp := range strings.Split(rel, "/") {
		if comp == "" || comp == "." {
			continue
		}
		if prefix == "" {
			prefix = comp
		} else {
			prefix = prefix + "/" + comp
		}
		fd, err := unix.Openat(int(cur.Fd()), comp, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			_ = cur.Close()
			if errors.Is(err, syscall.ELOOP) {
				return nil, fmt.Errorf("%w: %s", ErrSymlink, prefix)
			}
			return nil, err
		}
		next := os.NewFile(uintptr(fd), comp)
		_ = cur.Close()
		cur = next
	}
	return cur, nil
}

// removeAt deletes name relative to the open directory parent. A directory is
// opened with O_NOFOLLOW|O_DIRECTORY and descended through its own descriptor;
// anything else is unlinked as a name, which never follows what it points at.
func (f *FS) removeAt(ctx context.Context, parent *os.File, name, rel string, limits RemoveLimits) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	dirFD, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
			// Not a directory: unlink the name itself (a symlink is deleted, not
			// followed).
			if err := unix.Unlinkat(int(parent.Fd()), name, 0); err != nil {
				return 0, err
			}
			return 1, nil
		}
		return 0, err
	}
	if limits.MaxDepth <= 0 {
		_ = unix.Close(dirFD)
		return 0, fmt.Errorf("%w: %s exceeds the depth limit", ErrTooManyEntries, rel)
	}
	dir := os.NewFile(uintptr(dirFD), rel)
	if f.afterOpenDir != nil {
		f.afterOpenDir(rel)
	}
	removed := 0
	for {
		batch, err := dir.ReadDir(readdirBatch)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = dir.Close()
			return removed, err
		}
		for _, entry := range batch {
			if removed >= limits.MaxEntries {
				_ = dir.Close()
				return removed, fmt.Errorf("%w: %s exceeds the entry limit of %d", ErrTooManyEntries, rel, limits.MaxEntries)
			}
			count, err := f.removeAt(ctx, dir, entry.Name(), join(rel, entry.Name()), RemoveLimits{
				MaxDepth:   limits.MaxDepth - 1,
				MaxEntries: limits.MaxEntries - removed,
			})
			removed += count
			if err != nil {
				_ = dir.Close()
				return removed, err
			}
		}
	}
	var opened unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &opened); err != nil {
		_ = dir.Close()
		return removed, err
	}
	if err := dir.Close(); err != nil {
		return removed, err
	}
	if err := ctx.Err(); err != nil {
		return removed, err
	}
	// The entry itself comes out of the same budget as the children, or a tree
	// of n directories spends n more removals than the caller allowed.
	if removed >= limits.MaxEntries {
		return removed, fmt.Errorf("%w: %s exceeds the entry limit of %d", ErrTooManyEntries, rel, limits.MaxEntries)
	}
	// Revalidate that the name still names the directory that was traversed.
	var now unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), name, &now, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return removed, err
	}
	if now.Dev != opened.Dev || now.Ino != opened.Ino {
		return removed, fmt.Errorf("remove %s: the name no longer names the directory that was listed", rel)
	}
	if err := unix.Unlinkat(int(parent.Fd()), name, unix.AT_REMOVEDIR); err != nil {
		if errors.Is(err, syscall.ENOTEMPTY) {
			return removed, fmt.Errorf("%w: %s", ErrNotEmpty, rel)
		}
		return removed, err
	}
	return removed + 1, nil
}
