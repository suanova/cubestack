// The write path. Upload is the one operation with a staging phase; the single
// filesystem calls the rest of the mutations need are in mutate.go, and the
// staging sweep is in sweep.go.
package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"syscall"

	"github.com/suanova/cubestack/fileservice/internal/vfs"
)

// ErrStagingReplaced reports that the staging path no longer names the file the
// lock was taken on. It should never happen (nothing else writes there), so it
// is an internal fault rather than a client mistake.
var ErrStagingReplaced = errors.New("staging file was replaced")

// uploadMode is what a committed file gets. The write is a fresh inode, so there
// is nothing to preserve, and the owner the caller sets is what matters.
const uploadMode = 0o644

// UploadOptions is what the caller knows and the protocol needs.
type UploadOptions struct {
	// UID and GID own the committed file: the space type's identity (design §5.4).
	UID, GID int
	// MaxBytes caps the real bytes written, counted by the service rather than
	// read off a header the client controls.
	MaxBytes int64
	// Recheck runs after the data is durable and before the commit — the last
	// moment the caller can refuse (design §8.1: the PVC's deletion state is
	// re-verified there, not only at the start of the request).
	Recheck func() error
}

// Upload writes one file into dir and commits it under name, in the order design
// §8.1 asks for. Every failure before the commit removes the staging file; the
// one failure after it (the link landed, the response did not) is reported.
func Upload(ctx context.Context, fsys *vfs.FS, dir, name string, body io.Reader, opts UploadOptions) (int64, error) {
	if err := ensureStaging(fsys); err != nil {
		return 0, err
	}
	temp, err := stagingName()
	if err != nil {
		return 0, err
	}
	tempRel := vfs.TempDirName + "/" + temp

	file, err := fsys.CreateExclusive(tempRel, 0o600)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			// Remove the staging name only while it still names this file: a
			// replacement is not ours, and the sweep exists for what is left.
			if atPath, err := fsys.Stat(tempRel); err == nil {
				if mine, err := file.Stat(); err == nil && os.SameFile(atPath, mine) {
					_ = fsys.Remove(tempRel)
				}
			}
		}
		// Closing releases the lock. Nothing unlocks early: until here the lock
		// has covered the write, the sync, the recheck and the commit.
		_ = file.Close()
	}()

	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		return 0, fmt.Errorf("lock the staging file: %w", err)
	}
	if err := sameFile(fsys, tempRel, file); err != nil {
		return 0, err
	}

	// One byte past the cap so an over-limit body is detected exactly; a
	// MaxInt64 cap would overflow to a negative limit and read nothing at all.
	limit := opts.MaxBytes
	if limit < math.MaxInt64 {
		limit++
	}
	written, err := io.Copy(file, io.LimitReader(body, limit))
	if err != nil {
		return written, err
	}
	if written > opts.MaxBytes {
		return written, fmt.Errorf("%w: more than %d bytes", ErrTooLarge, opts.MaxBytes)
	}
	if err := ctx.Err(); err != nil {
		return written, err
	}
	if err := file.Sync(); err != nil {
		return written, err
	}
	if opts.Recheck != nil {
		if err := opts.Recheck(); err != nil {
			return written, err
		}
	}
	// A deadline that fired during Sync or the recheck must stop the commit,
	// not leave a file behind that the client's retry then finds as 409.
	if err := ctx.Err(); err != nil {
		return written, err
	}
	// Mode before owner, and both before the commit. The order matters on the
	// real deployment: the service is root without CAP_FOWNER, so once the file
	// belongs to the space's user it may no longer chmod it.
	if err := file.Chmod(uploadMode); err != nil {
		return written, fmt.Errorf("set the file mode: %w", err)
	}
	if err := file.Chown(opts.UID, opts.GID); err != nil {
		return written, fmt.Errorf("set the file owner: %w", err)
	}

	// The path was checked at the start; check again at the commit, because the
	// staging directory is on a volume the environment can also modify.
	if err := sameFile(fsys, tempRel, file); err != nil {
		return written, err
	}
	target := join(dir, name)
	if err := fsys.Link(tempRel, target); err != nil {
		return written, err
	}
	committed = true
	// The committed name keeps the data; the staging name is only a second link
	// to it. A sweep that gets there first would remove that second link, which
	// is exactly what this does — so a failure here is not worth reporting.
	_ = fsys.Remove(tempRel)
	return written, nil
}

// ensureStaging creates the staging directory. Two uploads racing to create it
// is normal: one wins, and the other's ErrExists describes the same state.
func ensureStaging(fsys *vfs.FS) error {
	err := fsys.Mkdir(vfs.TempDirName, 0o700)
	if err != nil && !errors.Is(err, vfs.ErrExists) {
		return err
	}
	return nil
}

// stagingName is a fresh name for one staging file: the design asks for a name
// that cannot be reused, so two uploads can never share one.
func stagingName() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "up-" + hex.EncodeToString(b[:]), nil
}

// sameFile ties the staging path to the descriptor the lock was taken on. The
// lock protects an inode; without this, a path swapped between the exclusive
// create and the lock would have the lock covering a different file than the one
// being written.
func sameFile(fsys *vfs.FS, rel string, file *os.File) error {
	byPath, err := fsys.Stat(rel)
	if err != nil {
		return err
	}
	byFD, err := file.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(byPath, byFD) {
		return fmt.Errorf("%w: %s", ErrStagingReplaced, rel)
	}
	return nil
}

// join builds a space-relative path without path.Clean, which would turn the
// space root "." into an empty string.
func join(dir, name string) string {
	if dir == "." {
		return name
	}
	return dir + "/" + name
}
