package store

import (
	"io"

	"github.com/suanova/cubestack/fileservice/internal/vfs"
)

// Download streams a regular file as it is: no whole-body buffering, so a large
// file costs one copy buffer (design §8). OpenFile already refuses directories
// and special files, so the check is not repeated here.
func Download(fsys *vfs.FS, rel string, w io.Writer) error {
	file, err := fsys.OpenFile(rel)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()

	_, err = io.Copy(w, file)
	return err
}
