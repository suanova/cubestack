package store

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"syscall"
	"time"

	"github.com/suanova/cubestack/fileservice/internal/vfs"
)

// The staging sweep (design §8.1). It scans only the staging directory, considers
// only files older than the retention, and takes an exclusive lock on each
// candidate before removing it — so a live upload is never interrupted, and a
// lock or I/O error means "leave it", never "force it". Nothing here needs list
// or watch access to Kubernetes, and a space that is never visited is simply
// swept later: the retention is a threshold, not a deadline.
type SweepOptions struct {
	// Retention is how long a staging file may sit unused before it is a
	// candidate. A file a live upload holds is skipped whatever its age.
	Retention time.Duration
	// MaxEntries bounds how many entries one sweep walks, and MaxDepth how deep
	// it will look: the staging directory is flat, so anything deeper is not
	// ours and is left alone rather than followed.
	MaxEntries int
}

// SweepResult is what one sweep did, so the caller can log it without the store
// growing a logger.
type SweepResult struct {
	// Removed counts staging files that are gone.
	Removed int
	// Failed counts candidates this sweep could not remove. It never aborts the
	// sweep; a later visit retries them.
	Failed int
}

// Sweep removes the staging files that no upload is holding and that have been
// idle for longer than the retention. `now` is a parameter so a test can move
// the clock.
//
// A missing staging directory is not an error: it means nothing has been
// uploaded into this space yet. The returned error is only for a failure that
// stops the scan itself — a cancelled request, or a directory that cannot be
// read — because skipping a single file is the designed behaviour, not a fault.
func Sweep(ctx context.Context, fsys *vfs.FS, now time.Time, opts SweepOptions) (SweepResult, error) {
	var result SweepResult
	cutoff := now.Add(-opts.Retention)

	after := ""
	for result.Removed+result.Failed < opts.MaxEntries {
		page, err := fsys.ReadDir(ctx, vfs.TempDirName, after, sweepPage, opts.MaxEntries)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return result, nil
			}
			return result, err
		}
		for _, entry := range page.Entries {
			if entry.IsDir || entry.ModTime.After(cutoff) {
				continue
			}
			removed, err := sweepOne(fsys, vfs.TempDirName+"/"+entry.Name, cutoff)
			switch {
			case err != nil:
				result.Failed++
			case removed:
				result.Removed++
			}
		}
		if page.Status == vfs.StatusComplete || page.Next == "" {
			return result, nil
		}
		after = page.Next
	}
	return result, nil
}

// sweepPage is how many staging names one read materializes. The directory is
// ours and shallow, so a page is enough to walk it without holding it all.
const sweepPage = 256

// sweepOne removes one candidate, or reports that it is in use.
//
// The order the design asks for, and the reason for each step: open without
// creating, truncating or following anything; take the lock without waiting (a
// held lock is a live upload, not a fault); then, holding it, check the age
// again and confirm the path still names the descriptor the lock was taken on —
// both can have changed while this was waiting for the scan — and only then
// unlink. A file that has already been committed or removed is simply gone.
func sweepOne(fsys *vfs.FS, rel string, cutoff time.Time) (bool, error) {
	file, err := fsys.OpenFile(rel)
	if err != nil {
		return false, err
	}
	defer func() { _ = file.Close() }()

	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			// An upload holds it. Leave it entirely alone.
			return false, nil
		}
		return false, err
	}

	byFD, err := file.Stat()
	if err != nil {
		return false, err
	}
	if !byFD.Mode().IsRegular() || byFD.ModTime().After(cutoff) {
		return false, nil
	}
	byPath, err := fsys.Stat(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if !os.SameFile(byPath, byFD) {
		return false, nil
	}
	if err := fsys.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return true, nil
}
