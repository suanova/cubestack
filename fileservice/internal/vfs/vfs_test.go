package vfs

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func newTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, "a.txt"), "hello")
	mustWrite(t, filepath.Join(root, "dir", "b.txt"), "world")
	if err := os.Symlink("/etc/passwd", filepath.Join(root, "escape")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := os.Symlink("a.txt", filepath.Join(root, "inside")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	return root
}

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func TestRel(t *testing.T) {
	ok := map[string]string{"": ".", ".": ".", "a.txt": "a.txt", "./a.txt": "a.txt", "dir/b.txt": "dir/b.txt", "a//b": "a/b"}
	for in, want := range ok {
		got, err := Rel(in)
		if err != nil || got != want {
			t.Errorf("Rel(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{"/etc/passwd", "../x", "a/../../b", "..", "dir/../../x"}
	for _, in := range bad {
		if _, err := Rel(in); !errors.Is(err, ErrBadPath) {
			t.Errorf("Rel(%q) err = %v, want ErrBadPath", in, err)
		}
	}
}

func TestStatRejectsSymlinkAndSpecialFile(t *testing.T) {
	f := openTree(t)
	defer f.Close()

	if _, err := f.Stat("escape"); !errors.Is(err, ErrSymlink) {
		t.Errorf("escape: err = %v, want ErrSymlink", err)
	}
	if _, err := f.Stat("inside"); !errors.Is(err, ErrSymlink) {
		t.Errorf("inside: err = %v, want ErrSymlink", err)
	}
	if _, err := f.Stat("pipe"); !errors.Is(err, ErrUnsupportedType) {
		t.Errorf("pipe: err = %v, want ErrUnsupportedType", err)
	}
	info, err := f.Stat("a.txt")
	if err != nil || info.Size() != 5 {
		t.Errorf("a.txt: info = %v, err = %v", info, err)
	}
}

func TestReadDirSkipsSymlinksAndSpecialFiles(t *testing.T) {
	f := openTree(t)
	defer f.Close()

	entries, err := f.ReadDir(".", 100)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name)
	}
	want := []string{"dir", "a.txt"} // directories first, then files; no symlinks, no fifo
	if len(names) != len(want) || names[0] != want[0] || names[1] != want[1] {
		t.Errorf("names = %v, want %v", names, want)
	}
}

func TestReadDirRefusesOversizedDirectory(t *testing.T) {
	f := openTree(t)
	defer f.Close()

	if _, err := f.ReadDir(".", 1); !errors.Is(err, ErrTooManyEntries) {
		t.Errorf("err = %v, want ErrTooManyEntries", err)
	}
}

func TestOpenFileRejectsDirectoriesAndSymlinks(t *testing.T) {
	f := openTree(t)
	defer f.Close()

	if _, err := f.OpenFile("dir"); !errors.Is(err, ErrBadPath) {
		t.Errorf("dir: err = %v, want ErrBadPath", err)
	}
	if _, err := f.OpenFile("inside"); !errors.Is(err, ErrSymlink) {
		t.Errorf("inside: err = %v, want ErrSymlink", err)
	}
	file, err := f.OpenFile("a.txt")
	if err != nil {
		t.Fatalf("a.txt: %v", err)
	}
	defer file.Close()
	buf := make([]byte, 5)
	if _, err := file.Read(buf); err != nil || string(buf) != "hello" {
		t.Errorf("read = %q, %v", buf, err)
	}
}

func TestWalkRespectsDepthAndSkipsSymlinks(t *testing.T) {
	f := openTree(t)
	defer f.Close()

	var seen []string
	if err := f.Walk(".", 8, func(rel string, info os.FileInfo) error {
		seen = append(seen, rel)
		return nil
	}); err != nil {
		t.Fatalf("Walk: %v", err)
	}
	want := map[string]bool{".": true, "a.txt": true, "dir": true, "dir/b.txt": true}
	if len(seen) != len(want) {
		t.Fatalf("seen = %v, want %v", seen, want)
	}
	for _, p := range seen {
		if !want[p] {
			t.Errorf("unexpected walk entry %q", p)
		}
	}

	if err := f.Walk("dir", 1, func(string, os.FileInfo) error { return nil }); err != nil {
		t.Errorf("shallow walk: %v", err)
	}
}

func openTree(t *testing.T) *FS {
	t.Helper()
	f, err := Open(newTree(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return f
}
