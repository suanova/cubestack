package store

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"unicode/utf8"

	"github.com/suanova/cubestack/fileservice/internal/vfs"
)

var (
	ErrTooLarge = errors.New("file is too large to preview")
	ErrNotText  = errors.New("file is not utf-8 text")
)

// Preview reads a text file whole, up to maxBytes. It reads one byte past the
// limit so the caller's limit is exact, and refuses anything that is not UTF-8
// text: the page renders the source, so anything else is a download (design §8).
func Preview(fsys *vfs.FS, rel string, maxBytes int64) ([]byte, error) {
	info, err := fsys.Stat(rel)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%w: %s is a directory", vfs.ErrBadPath, rel)
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("%w: %d bytes", ErrTooLarge, info.Size())
	}

	file, err := fsys.OpenFile(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()

	// Read one byte past the limit so an over-limit file is detected exactly,
	// without overflowing to a negative limit when maxBytes is MaxInt64.
	limit := maxBytes
	if limit < math.MaxInt64 {
		limit++
	}
	data, err := io.ReadAll(io.LimitReader(file, limit))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: more than %d bytes", ErrTooLarge, maxBytes)
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return nil, ErrNotText
	}
	return data, nil
}
