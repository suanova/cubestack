package store

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/suanova/cubestack/fileservice/internal/vfs"
)

func openSpace(t *testing.T, files map[string][]byte) *vfs.FS {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, body, 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	f, err := vfs.Open(root)
	if err != nil {
		t.Fatalf("vfs.Open: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func TestListReturnsOnePageInNameOrder(t *testing.T) {
	space := openSpace(t, map[string][]byte{
		"zeta.txt":    []byte("z"),
		"alpha.txt":   []byte("a"),
		"mydir/x.txt": []byte("x"),
	})

	page, err := List(context.Background(), space, ".", "", 100, 1000)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	got := []string{}
	for _, e := range page.Entries {
		got = append(got, e.Name)
	}
	// Name order only: the service does not float directories; the page does.
	want := []string{"alpha.txt", "mydir", "zeta.txt"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if page.Status != vfs.StatusComplete {
		t.Errorf("status = %v, want StatusComplete", page.Status)
	}
}

func TestPreviewReadsText(t *testing.T) {
	space := openSpace(t, map[string][]byte{"note.md": []byte("# 标题\n正文")})

	data, err := Preview(space, "note.md", 1024)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if string(data) != "# 标题\n正文" {
		t.Errorf("data = %q", data)
	}
}

func TestPreviewAcceptsExactlyAtTheLimit(t *testing.T) {
	body := bytes.Repeat([]byte("a"), 100)
	space := openSpace(t, map[string][]byte{"exact.txt": body})

	if _, err := Preview(space, "exact.txt", 100); err != nil {
		t.Errorf("exactly at the limit should be served: %v", err)
	}
}

func TestPreviewRejectsOverTheLimit(t *testing.T) {
	space := openSpace(t, map[string][]byte{"big.txt": bytes.Repeat([]byte("a"), 101)})

	if _, err := Preview(space, "big.txt", 100); !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
}

func TestPreviewRejectsBinaryAndBadEncoding(t *testing.T) {
	space := openSpace(t, map[string][]byte{
		"bin.dat":  {0x00, 0x01, 0x02},
		"latin.md": {0xff, 0xfe, 0x41},
	})

	if _, err := Preview(space, "bin.dat", 1024); !errors.Is(err, ErrNotText) {
		t.Errorf("bin.dat: err = %v, want ErrNotText", err)
	}
	if _, err := Preview(space, "latin.md", 1024); !errors.Is(err, ErrNotText) {
		t.Errorf("latin.md: err = %v, want ErrNotText", err)
	}
}

func TestPreviewRejectsDirectories(t *testing.T) {
	space := openSpace(t, map[string][]byte{"dir/x.txt": []byte("x")})

	if _, err := Preview(space, "dir", 1024); !errors.Is(err, vfs.ErrBadPath) {
		t.Errorf("err = %v, want ErrBadPath", err)
	}
}

// The look-ahead byte must not overflow to a negative limit at MaxInt64, which
// would make LimitReader return EOF and preview a small file as empty.
func TestPreviewAtMaxInt64Limit(t *testing.T) {
	space := openSpace(t, map[string][]byte{"note.md": []byte("content")})

	data, err := Preview(space, "note.md", math.MaxInt64)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if string(data) != "content" {
		t.Errorf("data = %q, want the file content", data)
	}
}
