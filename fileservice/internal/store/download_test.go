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

	var buf bytes.Buffer
	if err := Download(space, "a.txt", &buf); err != nil {
		t.Fatalf("Download: %v", err)
	}
	if buf.String() != "hello world" {
		t.Errorf("body = %q", buf.String())
	}
}

func TestDownloadRejectsDirectories(t *testing.T) {
	space := openSpace(t, map[string][]byte{"dir/x.txt": []byte("x")})

	if err := Download(space, "dir", &bytes.Buffer{}); !errors.Is(err, vfs.ErrBadPath) {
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
