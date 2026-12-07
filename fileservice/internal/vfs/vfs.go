// Package vfs serves one data space directory.
//
// os.Root is the base: it holds the directory open, so a path cannot be swapped
// for something outside it between the check and the open. Two things the
// standard library still allows must be refused here — symlinks that stay
// inside the root (they are followed) and device/FIFO/socket files (they are
// not "unsupported", they are served happily) — because the file API's contract
// is regular files and directories only (design §7.1).
package vfs

import (
	"errors"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"
	"time"
)

var (
	ErrBadPath         = errors.New("invalid path")
	ErrSymlink         = errors.New("symbolic links are not supported")
	ErrUnsupportedType = errors.New("unsupported file type")
	ErrTooManyEntries  = errors.New("directory has too many entries")
)

type FS struct {
	root *os.Root
	name string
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
	clean := path.Clean(p)
	if clean == "." || clean == "/" {
		return ".", nil
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%w: %q escapes the space", ErrBadPath, p)
	}
	for _, part := range strings.Split(clean, "/") {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("%w: %q", ErrBadPath, p)
		}
	}
	return clean, nil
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

// ReadDir lists one directory. Entries this API cannot serve are omitted, and a
// directory above the limit is an error rather than a truncated answer: a
// silently short listing reads as "the files are gone".
func (f *FS) ReadDir(rel string, limit int) ([]Entry, error) {
	info, err := f.Stat(rel)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: %s is not a directory", ErrBadPath, rel)
	}

	dir, err := f.root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	names, err := dir.ReadDir(-1)
	if err != nil {
		return nil, err
	}

	out := make([]Entry, 0, len(names))
	for _, n := range names {
		entryInfo, err := n.Info()
		if err != nil {
			continue // vanished between readdir and stat
		}
		if entryInfo.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if !entryInfo.IsDir() && !entryInfo.Mode().IsRegular() {
			continue
		}
		out = append(out, Entry{
			Name:    n.Name(),
			IsDir:   entryInfo.IsDir(),
			Size:    entryInfo.Size(),
			ModTime: entryInfo.ModTime(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > limit {
		return nil, fmt.Errorf("%w: %d entries exceed the limit of %d", ErrTooManyEntries, len(out), limit)
	}
	return out, nil
}

// OpenFile opens a regular file for reading. The type is re-checked on the open
// descriptor, so a path replaced after the check is still not served.
func (f *FS) OpenFile(rel string) (*os.File, error) {
	if err := f.check(rel); err != nil {
		return nil, err
	}
	file, err := f.root.Open(rel)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	switch {
	case info.IsDir():
		file.Close()
		return nil, fmt.Errorf("%w: %s is a directory", ErrBadPath, rel)
	case !info.Mode().IsRegular():
		file.Close()
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedType, rel)
	}
	return file, nil
}

// Walk visits rel and everything under it, depth-first and depth-limited, never
// following symlinks. It is what the directory archive is built from, so it
// reuses ReadDir's filtering rather than a second traversal rule.
func (f *FS) Walk(rel string, maxDepth int, fn func(rel string, info os.FileInfo) error) error {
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
	if maxDepth <= 0 {
		return fmt.Errorf("%w: %s exceeds the depth limit", ErrTooManyEntries, rel)
	}
	entries, err := f.ReadDir(rel, maxDirectoryEntries)
	if err != nil {
		return err
	}
	for _, e := range entries {
		child := e.Name
		if rel != "." {
			child = rel + "/" + e.Name
		}
		if err := f.Walk(child, maxDepth-1, fn); err != nil {
			return err
		}
	}
	return nil
}

// maxDirectoryEntries bounds the intermediate listings Walk performs. The
// caller's own limit (design §8.2) is applied by the API layer; this keeps a
// single pathological directory from being read into memory twice.
const maxDirectoryEntries = 100000
