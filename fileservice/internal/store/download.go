package store

import (
	"io"
	"os"
)

// DownloadFile streams an open regular file as it is: no whole-body buffering,
// so a large file costs one copy buffer (design §8). The caller opens, sizes and
// advertises the descriptor; copying exactly size bytes keeps the body within
// the declared Content-Length even if a concurrent write grows the inode.
func DownloadFile(file *os.File, size int64, w io.Writer) error {
	_, err := io.CopyN(w, file, size)
	return err
}
