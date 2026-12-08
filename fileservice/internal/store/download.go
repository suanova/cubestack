package store

import (
	"io"
	"os"
)

// DownloadFile streams an open regular file as it is: no whole-body buffering,
// so a large file costs one copy buffer (design §8). The caller opens and sizes
// the descriptor, so the bytes sent are the bytes of the same file the response
// described, even if the path is replaced meanwhile.
func DownloadFile(file *os.File, w io.Writer) error {
	_, err := io.Copy(w, file)
	return err
}
