// The write side of one space directory: the same os.Root and the same
// per-component symlink check as the read side, so a write cannot reach a path
// a read would refuse. The commit is Link, not renameat2 — see docs/probes.
package vfs

import (
	"context"
	"errors"
	"fmt"
	"io"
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

// openParent validates rel and opens its parent directory one component at a
// time. Operations then run against that descriptor, so a parent swapped for a
// symlink after a check cannot redirect them inside the space.
func (f *FS) openParent(rel string) (*os.File, string, error) {
	if rel == "." {
		return nil, "", fmt.Errorf("%w: %q names the space root", ErrBadPath, rel)
	}
	dir, base := splitRel(rel)
	if base == "" || base == "." || base == ".." || strings.ContainsRune(base, 0) || strings.ContainsRune(base, '/') {
		return nil, "", fmt.Errorf("%w: %q does not name an entry", ErrBadPath, rel)
	}
	parent, err := f.openDirAt(dir)
	if err != nil {
		return nil, "", err
	}
	return parent, base, nil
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
	parent, base, err := f.openParent(rel)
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
	parent, base, err := f.openParent(rel)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	if err := unix.Mkdirat(int(parent.Fd()), base, uint32(perm.Perm())); err != nil {
		if errors.Is(err, syscall.EEXIST) {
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
	parent, base, err := f.openParent(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = parent.Close() }()
	fd, err := unix.Openat(int(parent.Fd()), base, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(perm.Perm()))
	if err != nil {
		if errors.Is(err, syscall.EEXIST) {
			return nil, fmt.Errorf("%w: %s", ErrExists, rel)
		}
		return nil, err
	}
	return os.NewFile(uintptr(fd), rel), nil
}

// Link creates newRel as a second name for oldRel, and is the commit step of an
// upload: it either takes the name or fails with ErrExists, and an entry that is
// already there is never touched. Both parents are opened without following
// symlinks and linkat runs relative to those descriptors.
func (f *FS) Link(oldRel, newRel string) error {
	srcParent, srcBase, err := f.openParent(oldRel)
	if err != nil {
		return err
	}
	defer func() { _ = srcParent.Close() }()
	dstParent, dstBase, err := f.openParent(newRel)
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
	oldParent, oldBase, err := f.openParent(oldRel)
	if err != nil {
		return err
	}
	defer func() { _ = oldParent.Close() }()
	newParent, newBase, err := f.openParent(newRel)
	if err != nil {
		return err
	}
	defer func() { _ = newParent.Close() }()
	return unix.Renameat(int(oldParent.Fd()), oldBase, int(newParent.Fd()), newBase)
}

// Remove deletes one entry: a file, a symlink, a special file, or an empty
// directory. Only the components above it are checked, never the target's own
// type — unlink and rmdir do not follow a symlink, so removing one deletes the
// link and nothing else.
func (f *FS) Remove(rel string) error {
	parent, base, err := f.openParent(rel)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	var st unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	flag := 0
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		flag = unix.AT_REMOVEDIR
	}
	if err := unix.Unlinkat(int(parent.Fd()), base, flag); err != nil {
		if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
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
	parent, base, err := f.openParent(rel)
	if err != nil {
		return 0, err
	}
	defer func() { _ = parent.Close() }()
	return f.removeAt(ctx, parent, base, rel, limits)
}

// ScanNames calls fn for up to maxNames raw names directly under rel, counting
// every name read from the directory regardless of type, so a caller like the
// staging sweep can bound its own work. openDirAt refuses a symlinked path;
// what each name is belongs to the caller, checked on its own descriptor.
func (f *FS) ScanNames(ctx context.Context, rel string, maxNames int, fn func(name string) error) error {
	if maxNames < 1 {
		return fmt.Errorf("vfs: maxNames must be positive")
	}
	dir, err := f.openDirAt(rel)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	scanned := 0
	for scanned < maxNames {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := maxNames - scanned
		if n > readdirBatch {
			n = readdirBatch
		}
		batch, err := dir.ReadDir(n)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}
			scanned++
			if err := fn(entry.Name()); err != nil {
				return err
			}
		}
	}
	return nil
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
			// O_DIRECTORY|O_NOFOLLOW reports ENOTDIR (not ELOOP) on a symlink;
			// tell a symlink apart from a regular file so callers keep ErrSymlink.
			var st unix.Stat_t
			isSymlink := errors.Is(err, syscall.ELOOP)
			if errors.Is(err, syscall.ENOTDIR) {
				isSymlink = unix.Fstatat(int(cur.Fd()), comp, &st, unix.AT_SYMLINK_NOFOLLOW) == nil &&
					st.Mode&unix.S_IFMT == unix.S_IFLNK
			}
			_ = cur.Close()
			if isSymlink {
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
