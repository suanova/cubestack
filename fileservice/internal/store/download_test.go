package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/suanova/cubestack/fileservice/internal/vfs"
)

func TestDownloadStreamsFileBytes(t *testing.T) {
	space := openSpace(t, map[string][]byte{"a.txt": []byte("hello world")})

	file, err := space.OpenFile("a.txt")
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	defer func() { _ = file.Close() }()

	var buf bytes.Buffer
	if err := DownloadFile(file, &buf); err != nil {
		t.Fatalf("DownloadFile: %v", err)
	}
	if buf.String() != "hello world" {
		t.Errorf("body = %q", buf.String())
	}
}

func TestDownloadRejectsDirectories(t *testing.T) {
	space := openSpace(t, map[string][]byte{"dir/x.txt": []byte("x")})

	if _, err := space.OpenFile("dir"); !errors.Is(err, vfs.ErrBadPath) {
		t.Errorf("err = %v, want ErrBadPath", err)
	}
}

// spaceRoot is the on-disk directory a space was opened over; the archive tests
// use it to drop in files the listing layer can see but openSpace cannot create.
func spaceRoot(f *vfs.FS) string { return f.Name() }

func mkdir(t *testing.T, root, rel string) error {
	t.Helper()
	return os.MkdirAll(filepath.Join(root, rel), 0o755)
}

func symlink(t *testing.T, root, target, rel string) error {
	t.Helper()
	return os.Symlink(target, filepath.Join(root, rel))
}
