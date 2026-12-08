package store

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/suanova/cubestack/fileservice/internal/vfs"
)

// ErrArchiveTooLarge reports that the tree does not fit in Limits.MaxEntries.
var ErrArchiveTooLarge = errors.New("archive has too many entries")

// ErrUnsafeArchiveName reports an entry name that an extractor treating a
// backslash as a separator would read as a traversal.
var ErrUnsafeArchiveName = errors.New("archive entry name contains a backslash")

// Limits bounds what one archive may contain. MaxDepth and ScanBudget bound the
// walk; MaxEntries bounds the archive as a whole. All are enforced rather than
// truncating: a short archive that looks complete is worse than an error.
type Limits struct {
	MaxDepth   int // handed to the walker
	MaxEntries int // total entries in the archive, directories included
	ScanBudget int // per directory, handed to the walker
}

// Zip writes rel (a directory or a file) as a STORE-only archive: nothing is
// compressed, so the bytes on the wire are the bytes on disk, and the archive is
// streamed straight to w (design §8.2). ZIP64 records are emitted by archive/zip
// where an entry needs them.
//
// On any failure the archive is left truncated and is not finalised, so an
// extractor sees a broken zip rather than a valid one quietly missing files.
func Zip(ctx context.Context, fsys *vfs.FS, rel string, w io.Writer, limits Limits) error {
	if limits.MaxEntries < 1 {
		return fmt.Errorf("%w: MaxEntries must be positive", ErrArchiveTooLarge)
	}

	zw := zip.NewWriter(w)

	// Entries are named relative to rel: a download of "dir" yields "dir/",
	// "dir/sub/", "dir/a.txt"; a download of the space root yields "a.txt" with
	// no leading directory, and no entry for the root itself.
	base := ""
	if rel != "." {
		base = path.Base(rel)
	}
	name := func(p string) string {
		if p == rel {
			return base
		}
		return path.Join(base, strings.TrimPrefix(p, rel+"/"))
	}

	count := 0
	err := fsys.Walk(ctx, rel, vfs.WalkOptions{MaxDepth: limits.MaxDepth, ScanBudget: limits.ScanBudget},
		func(p string, info os.FileInfo) error {
			entryName := name(p)
			if entryName == "" {
				return nil // the space root itself has no entry
			}
			// A backslash is an ordinary Linux name byte, so the tree can carry
			// "dir/..\..\x"; extractors that treat it as a separator would see a
			// traversal. Refuse rather than encode and let the client guess.
			if strings.Contains(entryName, `\`) {
				return fmt.Errorf("%w: %q", ErrUnsafeArchiveName, entryName)
			}
			count++
			if count > limits.MaxEntries {
				return fmt.Errorf("%w: more than %d entries", ErrArchiveTooLarge, limits.MaxEntries)
			}

			header := &zip.FileHeader{Name: entryName, Method: zip.Store, Modified: info.ModTime()}
			header.SetMode(info.Mode())
			if info.IsDir() {
				header.Name = entryName + "/"
				_, err := zw.CreateHeader(header)
				return err
			}

			entry, err := zw.CreateHeader(header)
			if err != nil {
				return err
			}
			file, err := fsys.OpenFile(p)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(entry, file)
			if closeErr := file.Close(); copyErr == nil {
				copyErr = closeErr
			}
			return copyErr
		})
	if err != nil {
		// Deliberately no zw.Close(): writing the central directory here would
		// turn the truncated bytes into a valid archive silently missing files.
		return err
	}
	return zw.Close()
}
