// The write side of one space directory.
//
// Every primitive here goes through the same os.Root and the same per-component
// symlink check as the read side, so a write cannot reach a path a read would
// refuse. Two properties are worth stating up front because they are not what a
// POSIX-flavoured intuition expects:
//
//   - The no-overwrite commit is Link, not renameat2. Measured on this cluster's
//     CephFS, renameat2(RENAME_NOREPLACE) answers EINVAL for any rename that
//     would actually happen — the kernel client registers no rename2 — while
//     link(2) either creates the name or fails with EEXIST, and never touches an
//     existing entry (design §8 asks for exactly that and requires it measured).
//
//   - Directories have no atomic no-overwrite rename here, so Rename carries no
//     such promise and its caller checks first. See Rename.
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
// something inside it. Every mutating and reading route refuses such a path, so
// the directory stays invisible to the API even though a dev environment that
// mounts the same volume can see and modify it.
func Reserved(rel string) bool {
	return rel == TempDirName || strings.HasPrefix(rel, TempDirName+"/")
}

// ownRootMode is what a platform-created space's root gets on first write: the
// environment's own user owns it, and 0755 leaves the service (root) and the
// owner both able to write.
const ownRootMode = 0o755

// checkParent verifies every component above the last one, and returns the
// parent directory and the entry name. The last component is the name being
// created or looked up, so it is deliberately not checked here: whether it may
// exist is the operation's own question (and the kernel answers it atomically).
func (f *FS) checkParent(rel string) (string, string, error) {
	if rel == "." {
		return "", "", fmt.Errorf("%w: %q names the space root", ErrBadPath, rel)
	}
	dir, base := path.Split(rel)
	dir = strings.TrimSuffix(dir, "/")
	if dir == "" {
		dir = "."
	}
	if base == "" || base == "." || base == ".." {
		return "", "", fmt.Errorf("%w: %q does not name an entry", ErrBadPath, rel)
	}
	if err := f.check(dir); err != nil {
		return "", "", err
	}
	return dir, base, nil
}

// join is the space-relative join the rest of the package uses.
func join(dir, name string) string {
	if dir == "." {
		return name
	}
	return dir + "/" + name
}

// InitRoot gives the space root to the owner its type implies, but only while
// the root is still root-owned — which is how the CSI driver leaves a fresh
// subvolume. A root that has since been given to someone else is left as it is:
// the design asks for this once, before first use, not for every request to
// re-impose it, and a tenant who changed it themselves should keep their change
// (design §5.4).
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
		return err
	}
	return f.root.Chown(".", uid, gid)
}

// ownedByRoot reports whether a directory is still the root-owned one CSI
// provisioned. A platform whose Stat does not carry a uid is treated as "not
// ours to initialize" rather than as an error.
func ownedByRoot(info os.FileInfo) bool {
	sys, ok := info.Sys().(*syscall.Stat_t)
	return ok && sys.Uid == 0 && sys.Gid == 0
}

// ChownNoFollow gives rel to uid/gid without following it. The write path uses
// it on a directory it has just created: if that name was swapped for a symlink
// in between, this changes the link — which is inert — instead of whatever it
// ends up pointing at.
func (f *FS) ChownNoFollow(rel string, uid, gid int) error {
	if _, _, err := f.checkParent(rel); err != nil {
		return err
	}
	return f.root.Lchown(rel, uid, gid)
}

// Mkdir creates one directory. Its parent must already exist: the API creates a
// tree one level at a time (design §8.2). An existing name is ErrExists, which
// the caller turns into "fine" or "conflict" depending on what it found there.
func (f *FS) Mkdir(rel string, perm os.FileMode) error {
	if _, _, err := f.checkParent(rel); err != nil {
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
	if _, _, err := f.checkParent(rel); err != nil {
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
// already there is never touched. Both names are checked first, so a symlink
// anywhere above either one is refused as it would be on the read side.
func (f *FS) Link(oldRel, newRel string) error {
	if err := f.check(oldRel); err != nil {
		return err
	}
	if _, _, err := f.checkParent(newRel); err != nil {
		return err
	}
	if err := f.root.Link(oldRel, newRel); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%w: %s", ErrExists, newRel)
		}
		return err
	}
	return nil
}

// Rename moves one entry within the space, and carries no no-overwrite promise:
// rename(2) replaces an existing target, and this backend offers nothing atomic
// to refuse with (renameat2 answers EINVAL here — see the package comment).
// The caller decides what that costs: files are moved with Link+Remove instead,
// which is atomic, and a directory is checked first and the window accepted.
func (f *FS) Rename(oldRel, newRel string) error {
	if err := f.check(oldRel); err != nil {
		return err
	}
	if _, _, err := f.checkParent(newRel); err != nil {
		return err
	}
	return f.root.Rename(oldRel, newRel)
}

// Remove deletes one entry: a file, a symlink, a special file, or an empty
// directory. Only the components above it are checked, never the target's own
// type — unlink and rmdir do not follow a symlink, so removing one deletes the
// link and nothing else, and a directory holding entries the read side would not
// serve stays deletable. A directory with anything in it is ErrNotEmpty rather
// than a partial delete: recursion is the caller's decision, made explicitly in
// the API, and its own operation.
func (f *FS) Remove(rel string) error {
	if _, _, err := f.checkParent(rel); err != nil {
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
// many entries it removed.
//
// It enumerates each directory through the directory handle rather than through
// ReadDir: ReadDir returns only what the API can serve, and a delete must not be
// blocked by an entry that is merely unserveable — a symlink or a FIFO inside a
// directory would otherwise leave that directory undeletable forever. What it
// removes is the entry itself (never what a symlink points at), and each entry
// is classified with Lstat, so the descent never follows a link out of the space.
//
// It stops at the first error and reports what it removed before it: a partial
// delete is never rolled back (design §8.2). A directory written to while it is
// being emptied can outlive the call — that is the documented "not guaranteed to
// delete it all in one pass", not a fault.
func (f *FS) RemoveTree(ctx context.Context, rel string, limits RemoveLimits) (int, error) {
	if rel == "." {
		return 0, fmt.Errorf("%w: the space root cannot be deleted", ErrBadPath)
	}
	if _, _, err := f.checkParent(rel); err != nil {
		return 0, err
	}
	return f.removeTree(ctx, rel, limits)
}

func (f *FS) removeTree(ctx context.Context, rel string, limits RemoveLimits) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	info, err := f.root.Lstat(rel)
	if err != nil {
		return 0, err
	}
	removed := 0
	if info.IsDir() {
		if limits.MaxDepth <= 0 {
			return 0, fmt.Errorf("%w: %s exceeds the depth limit", ErrTooManyEntries, rel)
		}
		dir, err := f.root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return 0, err
		}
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
				count, err := f.removeTree(ctx, join(rel, entry.Name()), RemoveLimits{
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
		if err := dir.Close(); err != nil {
			return removed, err
		}
	}
	if err := ctx.Err(); err != nil {
		return removed, err
	}
	if err := f.root.Remove(rel); err != nil {
		if errors.Is(err, syscall.ENOTEMPTY) {
			return removed, fmt.Errorf("%w: %s", ErrNotEmpty, rel)
		}
		return removed, err
	}
	return removed + 1, nil
}
