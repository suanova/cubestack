// Package vfs serves one data space directory. os.Root holds the directory open,
// so a path cannot be swapped for something outside it between the check and the
// open; symlinks and device/FIFO/socket files are refused here (design §7.1).
package vfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"syscall"
	"time"
)

var (
	ErrBadPath         = errors.New("invalid path")
	ErrSymlink         = errors.New("symbolic links are not supported")
	ErrUnsupportedType = errors.New("unsupported file type")

	// ErrTooManyEntries is Walk's refusal to list a directory that outgrew its
	// scan budget. ReadDir never returns it: a bounded listing reports a status.
	ErrTooManyEntries = errors.New("directory has too many entries")
)

type FS struct {
	root *os.Root
	name string
	// afterOpenDir, when set by a test, runs once a directory handle is open
	// and before its entries are read: a seam for substituting a name mid-delete.
	afterOpenDir func(rel string)
}

func Open(dir string) (*FS, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &FS{root: r, name: dir}, nil
}

func (f *FS) Close() error { return f.root.Close() }
func (f *FS) Name() string { return f.name }

// Rel validates a client-supplied path and returns it relative to the space
// root. "." is the root itself; absolute paths and any ".." are refused.
func Rel(p string) (string, error) {
	if p == "" || p == "." {
		return ".", nil
	}
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: %q is absolute", ErrBadPath, p)
	}
	// Refuse any ".." before cleaning: a/../b would otherwise be accepted as b,
	// while the contract says a traversal is refused.
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return "", fmt.Errorf("%w: %q escapes the space", ErrBadPath, p)
		}
	}
	clean := path.Clean(p)
	if clean == "." || clean == "/" {
		return ".", nil
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%w: %q escapes the space", ErrBadPath, p)
	}
	for _, part := range strings.Split(clean, "/") {
		// A NUL cannot appear in a path the kernel will take: refusing it here
		// keeps a malformed path a 400 instead of an EINVAL that reads as a fault.
		if part == "" || part == "." || part == ".." || strings.ContainsRune(part, 0) {
			return "", fmt.Errorf("%w: %q", ErrBadPath, p)
		}
	}
	return clean, nil
}

// Name validates a single file name: the last component of anything the API
// creates, and the newName of a rename. One component, so a separator is
// refused rather than followed — "a/b" would otherwise be a move into a
// subdirectory, and design §8 keeps a rename inside its own directory.
func Name(name string) error {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") || strings.ContainsRune(name, 0) {
		return fmt.Errorf("%w: %q is not a file name", ErrBadPath, name)
	}
	return nil
}

type Entry struct {
	Name    string
	IsDir   bool
	Size    int64
	ModTime time.Time
}

// check rejects a symlink in any component of the path, including intermediate
// ones: os.Root refuses to leave itself, but it does follow links that stay
// inside, and this API serves none.
func (f *FS) check(rel string) error {
	if rel == "." {
		return nil
	}
	parts := strings.Split(rel, "/")
	for i := range parts {
		prefix := strings.Join(parts[:i+1], "/")
		info, err := f.root.Lstat(prefix)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s", ErrSymlink, prefix)
		}
	}
	return nil
}

func checkKind(info os.FileInfo) error {
	mode := info.Mode()
	if mode&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s", ErrSymlink, info.Name())
	}
	if mode.IsRegular() || mode.IsDir() {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrUnsupportedType, info.Name())
}

func (f *FS) Stat(rel string) (os.FileInfo, error) {
	if err := f.check(rel); err != nil {
		return nil, err
	}
	info, err := f.root.Lstat(rel)
	if err != nil {
		return nil, err
	}
	return info, checkKind(info)
}

// Status says how far a bounded listing got: whether another page is available,
// and whether the scan window was clipped before the directory's end (so the
// listing cannot prove it saw everything).
type Status int

const (
	// StatusComplete: the whole directory was read to its end.
	StatusComplete Status = iota
	// StatusMore: more entries follow Next, and the directory was read to its end.
	StatusMore
	// StatusMoreWindowLimited: more entries follow Next within the scanned window,
	// but the window was clipped before the end of the directory.
	StatusMoreWindowLimited
	// StatusWindowExhausted: the window is used up; nothing more is reachable from
	// this call.
	StatusWindowExhausted
)

// clipped reports whether the scan window was cut short by the budget, so the
// listing cannot prove it covered the whole directory.
func (s Status) clipped() bool {
	return s == StatusMoreWindowLimited || s == StatusWindowExhausted
}

// Page is one bounded slice of a directory listing: at most `page` servable
// entries, ordered by name (byte order), plus the cursor for the next call.
type Page struct {
	Entries []Entry // at most `page`, ordered by name (byte order)
	Next    string  // name of the last returned entry; "" when Entries is empty
	Status  Status
}

// readdirBatch caps how many directory entries one read materializes at once,
// so a single batch is the largest slice alive during a listing.
const readdirBatch = 1024

// ReadDir returns at most `page` servable entries whose names sort strictly after
// `after`, in name order: a name cursor, so successive pages never repeat. It reads
// at most `scanBudget` names (names only, no lstat) and lstats just what it returns.
// Status separates paging from a clipped window; an empty page reports the terminal
// StatusWindowExhausted.
func (f *FS) ReadDir(ctx context.Context, rel, after string, page, scanBudget int) (Page, error) {
	if page < 1 || scanBudget < 1 {
		return Page{}, fmt.Errorf("vfs: page and scanBudget must be positive (page=%d, scanBudget=%d)", page, scanBudget)
	}
	if err := ctx.Err(); err != nil {
		return Page{}, err
	}

	info, err := f.Stat(rel)
	if err != nil {
		return Page{}, err
	}
	if !info.IsDir() {
		return Page{}, fmt.Errorf("%w: %s is not a directory", ErrBadPath, rel)
	}
	// O_NONBLOCK so a path swapped for a FIFO cannot make the open wait for a
	// writer that never comes; a directory ignores it.
	dir, err := f.root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return Page{}, err
	}
	defer func() { _ = dir.Close() }()
	// The pre-check is Lstat-based; re-check the descriptor that was actually
	// opened so a path replaced after the check is refused, not read.
	di, err := dir.Stat()
	if err != nil {
		return Page{}, err
	}
	if !di.IsDir() {
		return Page{}, fmt.Errorf("%w: %s is not a directory", ErrBadPath, rel)
	}

	// Scan pass: collect names only. The window holds at most scanBudget names,
	// so a pathological directory is never materialized in memory.
	var window []string
	scanned := 0
	eofSeen := false
	for !eofSeen && scanned < scanBudget {
		if err := ctx.Err(); err != nil {
			return Page{}, err
		}
		n := scanBudget - scanned
		if n > readdirBatch {
			n = readdirBatch
		}
		batch, err := dir.ReadDir(n)
		if errors.Is(err, io.EOF) {
			eofSeen = true
			break
		}
		if err != nil {
			return Page{}, err
		}
		for _, de := range batch {
			scanned++
			// The staging directory sits at the space root and is hidden from
			// every listing of it — which is what keeps it out of archives too,
			// since a walk lists through here. Only there: a name a tenant gives
			// one of their own subdirectories is theirs to see.
			if name := de.Name(); name > after && (rel != "." || name != TempDirName) {
				window = append(window, name)
			}
		}
	}
	// A fallible ReadDir does not signal EOF alongside the final entries, so one
	// extra read observes the end. This distinguishes "read exactly the budget"
	// from "clipped before the end" — a directory of exactly scanBudget entries
	// must still report StatusComplete.
	if !eofSeen {
		done, err := probeEOF(dir.ReadDir)
		if err != nil {
			return Page{}, err
		}
		eofSeen = done
	}
	clipped := scanned >= scanBudget && !eofSeen

	sort.Strings(window)

	capacity := len(window)
	if page < capacity {
		capacity = page
	}
	entries := make([]Entry, 0, capacity)
	consumed := 0
	for _, name := range window {
		if len(entries) == page {
			break
		}
		// A cancelled request stops doing metadata calls instead of finishing the
		// page first.
		if err := ctx.Err(); err != nil {
			return Page{}, err
		}
		consumed++
		child := name
		if rel != "." {
			child = rel + "/" + name
		}
		ei, err := f.root.Lstat(child)
		if err != nil {
			// Only a child that vanished between readdir and lstat is skipped.
			// Any other error is a real fault (e.g. I/O): returning it aborts the
			// archive instead of finalizing one that is silently missing a file.
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return Page{}, err
		}
		if checkKind(ei) != nil {
			continue // symlink or special file: not servable
		}
		size := ei.Size()
		if ei.IsDir() {
			size = 0 // a directory's inode size is meaningless to a client
		}
		entries = append(entries, Entry{
			Name:    name,
			IsDir:   ei.IsDir(),
			Size:    size,
			ModTime: ei.ModTime(),
		})
	}

	p := Page{Entries: entries}
	if len(entries) > 0 {
		p.Next = entries[len(entries)-1].Name
	}
	leftOver := consumed < len(window)
	switch {
	case clipped && leftOver:
		p.Status = StatusMoreWindowLimited
	case clipped:
		p.Status = StatusWindowExhausted
	case leftOver:
		p.Status = StatusMore
	default:
		p.Status = StatusComplete
	}
	return p, nil
}

// probeEOF performs the one-entry read that observes a directory's end after a
// budget-bounded scan. A non-EOF error is a storage fault and must surface, not
// be read as "not EOF", which would turn a failed scan into a successful clipped
// listing.
func probeEOF(read func(int) ([]os.DirEntry, error)) (bool, error) {
	_, err := read(1)
	switch {
	case errors.Is(err, io.EOF):
		return true, nil
	case err != nil:
		return false, err
	}
	return false, nil
}

// OpenFile opens a regular file for reading. The type is re-checked on the open
// descriptor, so a path replaced after the check is still not served.
func (f *FS) OpenFile(rel string) (*os.File, error) {
	if err := f.check(rel); err != nil {
		return nil, err
	}
	// O_NONBLOCK so a FIFO cannot make the open wait for a writer that never
	// comes; a regular file ignores it.
	file, err := f.root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ENXIO) {
			// A socket refuses the open before its type can be checked: the
			// entry is not servable, not a server fault.
			return nil, fmt.Errorf("%w: %s", ErrUnsupportedType, rel)
		}
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	switch {
	case info.IsDir():
		_ = file.Close()
		return nil, fmt.Errorf("%w: %s is a directory", ErrBadPath, rel)
	case !info.Mode().IsRegular():
		_ = file.Close()
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedType, rel)
	}
	return file, nil
}

// WalkOptions bounds a Walk. ScanBudget is per directory.
type WalkOptions struct {
	MaxDepth   int
	ScanBudget int
}

// Walk visits rel and everything under it, depth-first, in name order. It pages
// through each directory with ReadDir, so memory stays bounded; when a
// directory's scan budget is exhausted before the directory ends, Walk stops
// with ErrTooManyEntries rather than silently skipping entries — a directory
// archive must never omit files silently.
func (f *FS) Walk(ctx context.Context, rel string, opts WalkOptions, fn func(rel string, info os.FileInfo) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := f.Stat(rel)
	if err != nil {
		return err
	}
	if err := fn(rel, info); err != nil {
		return err
	}
	if !info.IsDir() {
		return nil
	}
	if opts.MaxDepth <= 0 {
		return fmt.Errorf("%w: %s exceeds the depth limit", ErrTooManyEntries, rel)
	}

	after := ""
	for {
		pg, err := f.ReadDir(ctx, rel, after, readdirBatch, opts.ScanBudget)
		if err != nil {
			return err
		}
		if pg.Status.clipped() {
			return fmt.Errorf("%w: %s exceeds the scan budget of %d", ErrTooManyEntries, rel, opts.ScanBudget)
		}
		for _, e := range pg.Entries {
			child := e.Name
			if rel != "." {
				child = rel + "/" + e.Name
			}
			if err := f.Walk(ctx, child, WalkOptions{MaxDepth: opts.MaxDepth - 1, ScanBudget: opts.ScanBudget}, fn); err != nil {
				return err
			}
		}
		if pg.Status == StatusComplete || pg.Next == "" {
			return nil
		}
		after = pg.Next
	}
}
