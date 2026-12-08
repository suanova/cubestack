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
	if err := DownloadFile(file, int64(len("hello world")), &buf); err != nil {
		t.Fatalf("DownloadFile: %v", err)
	}
	if buf.String() != "hello world" {
		t.Errorf("body = %q", buf.String())
	}
}

func TestDownloadStopsAtAdvertisedSize(t *testing.T) {
	space := openSpace(t, map[string][]byte{"a.txt": []byte("hello")})

	file, err := space.OpenFile("a.txt")
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	defer func() { _ = file.Close() }()

	// Grow the inode after the caller sized it: the copy must still send only
	// the advertised bytes, never the newly appended ones.
	path := filepath.Join(spaceRoot(space), "a.txt")
	appendFile, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open for append: %v", err)
	}
	if _, err := appendFile.WriteString("EXTRA"); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := appendFile.Close(); err != nil {
		t.Fatalf("close append: %v", err)
	}

	var buf bytes.Buffer
	if err := DownloadFile(file, int64(len("hello")), &buf); err != nil {
		t.Fatalf("DownloadFile: %v", err)
	}
	if buf.String() != "hello" {
		t.Errorf("body = %q, want exactly the advertised size", buf.String())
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
