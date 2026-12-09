package vfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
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

func mustFiles(t *testing.T, root string, names ...string) {
	t.Helper()
	for _, n := range names {
		mustWrite(t, filepath.Join(root, n), n)
	}
}

func entryNames(entries []Entry) []string {
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name
	}
	return names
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
	defer func() { _ = f.Close() }()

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

// TestReadDirSkipsSymlinksAndSpecialFiles re-aimed from the old "directories
// first" contract: order is now name only, so a.txt precedes dir.
func TestReadDirSkipsSymlinksAndSpecialFiles(t *testing.T) {
	f := openTree(t)
	defer func() { _ = f.Close() }()

	pg, err := f.ReadDir(context.Background(), ".", "", 100, 1000)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if got, want := entryNames(pg.Entries), []string{"a.txt", "dir"}; !slices.Equal(got, want) {
		t.Errorf("names = %v, want %v (no symlinks, no fifo)", got, want)
	}
	if pg.Status != StatusComplete {
		t.Errorf("status = %v, want StatusComplete", pg.Status)
	}
	for _, e := range pg.Entries {
		if e.IsDir && e.Size != 0 {
			t.Errorf("%s: directory size = %d, want 0", e.Name, e.Size)
		}
	}
}

// TestReadDirSkipsNonUTF8Names: such a name cannot survive JSON encoding, so
// listing it would report a file whose name does not exist. It stays reachable
// by an explicit path, which is bytes end to end.
func TestReadDirSkipsNonUTF8Names(t *testing.T) {
	f := openTree(t)
	defer func() { _ = f.Close() }()

	const raw = "bad\xffname"
	if err := os.WriteFile(filepath.Join(f.Name(), raw), []byte("x"), 0o644); err != nil {
		t.Fatalf("write non-utf8 name: %v", err)
	}

	pg, err := f.ReadDir(context.Background(), ".", "", 100, 1000)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if got, want := entryNames(pg.Entries), []string{"a.txt", "dir"}; !slices.Equal(got, want) {
		t.Errorf("names = %v, want %v (no non-utf8 name listed)", got, want)
	}
	if _, err := f.Stat(raw); err != nil {
		t.Errorf("explicit path to the non-utf8 name: %v", err)
	}
}

// TestReadDirReportsWindowLimitedPaging re-aims the old window-exhaustion test:
// a clipped window that still holds entries past the page is a paging status,
// not a terminal one — the service has scanned, sorted and can serve them.
//
// Which names land in the window depends on the directory's raw readdir order,
// which the filesystem decides, so the window's content is not asserted
// literally; its size and ordering are.
func TestReadDirReportsWindowLimitedPaging(t *testing.T) {
	f := openDir(t, t.TempDir())
	defer func() { _ = f.Close() }()
	mustFiles(t, f.Name(), "a", "b", "c", "d", "e", "f")

	pg, err := f.ReadDir(context.Background(), ".", "", 2, 3)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if pg.Status != StatusMoreWindowLimited {
		t.Errorf("status = %v, want StatusMoreWindowLimited", pg.Status)
	}
	if len(pg.Entries) != 2 {
		t.Fatalf("entries = %v, want the full page of 2", entryNames(pg.Entries))
	}
	if names := entryNames(pg.Entries); !slices.IsSorted(names) {
		t.Errorf("entries = %v, want name order", names)
	}
	if want := pg.Entries[len(pg.Entries)-1].Name; pg.Next != want {
		t.Errorf("next = %q, want the last returned name %q", pg.Next, want)
	}
}

// TestReadDirTerminalPageWhenWindowClipped covers the terminal page the API
// layer relies on: when the window holds nothing past `after`, the page is empty
// and still reports StatusWindowExhausted.
func TestReadDirTerminalPageWhenWindowClipped(t *testing.T) {
	f := openDir(t, t.TempDir())
	defer func() { _ = f.Close() }()
	mustFiles(t, f.Name(), "a", "b", "c", "d", "e", "f")

	// page == scanBudget: the whole window is returned, but it was clipped, so
	// nothing further is reachable from this call.
	pg, err := f.ReadDir(context.Background(), ".", "", 3, 3)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if pg.Status != StatusWindowExhausted {
		t.Errorf("status = %v, want StatusWindowExhausted", pg.Status)
	}
	if len(pg.Entries) != 3 {
		t.Fatalf("entries = %v, want the whole window of 3", entryNames(pg.Entries))
	}
	if names := entryNames(pg.Entries); !slices.IsSorted(names) {
		t.Errorf("entries = %v, want name order", names)
	}
	if want := pg.Entries[len(pg.Entries)-1].Name; pg.Next != want {
		t.Errorf("next = %q, want the last returned name %q", pg.Next, want)
	}

	// Re-scanning from the window's last name spends the budget on names at or
	// before `after`, so the window is empty yet still clipped: the terminal page.
	empty, err := f.ReadDir(context.Background(), ".", pg.Next, 3, 3)
	if err != nil {
		t.Fatalf("ReadDir terminal: %v", err)
	}
	if len(empty.Entries) != 0 || empty.Status != StatusWindowExhausted {
		t.Errorf("terminal page = %v, status %v; want empty + StatusWindowExhausted", entryNames(empty.Entries), empty.Status)
	}
	if empty.Next != "" {
		t.Errorf("terminal next = %q, want empty", empty.Next)
	}
}

func TestReadDirPagesThroughDirectoryInNameOrder(t *testing.T) {
	f := openDir(t, t.TempDir())
	defer func() { _ = f.Close() }()
	mustFiles(t, f.Name(), "a", "b", "c", "d", "e")

	wantPages := [][]string{{"a", "b"}, {"c", "d"}, {"e"}}
	wantStatus := []Status{StatusMore, StatusMore, StatusComplete}

	seen := map[string]bool{}
	var union []string
	after := ""
	for i, want := range wantPages {
		pg, err := f.ReadDir(context.Background(), ".", after, 2, 100)
		if err != nil {
			t.Fatalf("ReadDir page %d: %v", i, err)
		}
		if got := entryNames(pg.Entries); !slices.Equal(got, want) {
			t.Errorf("page %d = %v, want %v", i, got, want)
		}
		if pg.Status != wantStatus[i] {
			t.Errorf("page %d status = %v, want %v", i, pg.Status, wantStatus[i])
		}
		for _, e := range pg.Entries {
			if seen[e.Name] {
				t.Errorf("page %d repeats %q", i, e.Name)
			}
			seen[e.Name] = true
			union = append(union, e.Name)
		}
		after = pg.Next
	}
	if got, want := union, []string{"a", "b", "c", "d", "e"}; !slices.Equal(got, want) {
		t.Errorf("union = %v, want the whole set %v", got, want)
	}

	// The page after the final entry is empty and complete.
	pg, err := f.ReadDir(context.Background(), ".", "e", 2, 100)
	if err != nil {
		t.Fatalf("ReadDir terminal: %v", err)
	}
	if len(pg.Entries) != 0 || pg.Status != StatusComplete {
		t.Errorf("terminal page = %v, status %v; want empty + StatusComplete", entryNames(pg.Entries), pg.Status)
	}
}

func TestReadDirOrdersByNameNotDirectoryFirst(t *testing.T) {
	f := openDir(t, t.TempDir())
	defer func() { _ = f.Close() }()
	mustWrite(t, filepath.Join(f.Name(), "zzz", "inner"), "x") // directory zzz
	mustWrite(t, filepath.Join(f.Name(), "aaa"), "x")          // file aaa

	pg, err := f.ReadDir(context.Background(), ".", "", 10, 100)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if got, want := entryNames(pg.Entries), []string{"aaa", "zzz"}; !slices.Equal(got, want) {
		t.Errorf("names = %v, want %v", got, want)
	}
	if pg.Status != StatusComplete {
		t.Errorf("status = %v, want StatusComplete", pg.Status)
	}
	if pg.Entries[0].IsDir {
		t.Error("aaa should be a file")
	}
	if !pg.Entries[1].IsDir {
		t.Error("zzz should be a directory")
	}
}

func TestReadDirExactBudgetCompletes(t *testing.T) {
	f := openDir(t, t.TempDir())
	defer func() { _ = f.Close() }()
	mustFiles(t, f.Name(), "a", "b", "c", "d", "e")

	const budget = 5
	pg, err := f.ReadDir(context.Background(), ".", "", 10, budget)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if pg.Status != StatusComplete {
		t.Errorf("status = %v, want StatusComplete (the EOF probe buys this)", pg.Status)
	}
	if len(pg.Entries) != budget {
		t.Errorf("entries = %d, want %d", len(pg.Entries), budget)
	}
}

func TestReadDirHonoursContextCancellation(t *testing.T) {
	f := openTree(t)
	defer func() { _ = f.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.ReadDir(ctx, ".", "", 10, 100); err == nil {
		t.Error("ReadDir with a cancelled context: want an error, got nil")
	}
}

func TestReadDirAfterMissingNameStartsAtNext(t *testing.T) {
	f := openDir(t, t.TempDir())
	defer func() { _ = f.Close() }()
	mustFiles(t, f.Name(), "a", "b", "d", "e") // "c" is absent

	pg, err := f.ReadDir(context.Background(), ".", "c", 10, 100)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if got, want := entryNames(pg.Entries), []string{"d", "e"}; !slices.Equal(got, want) {
		t.Errorf("names = %v, want %v", got, want)
	}
	if pg.Status != StatusComplete {
		t.Errorf("status = %v, want StatusComplete", pg.Status)
	}
}

// TestProbeEOFRefusesToSwallowStorageErrors: a non-EOF read error after the
// scan budget must fail the listing rather than pass as "not EOF", which would
// report a failed scan as a successfully clipped window. The synthetic read
// makes this deterministic; a real directory cannot be made to fail on demand.
func TestProbeEOFRefusesToSwallowStorageErrors(t *testing.T) {
	want := errors.New("storage failed")
	eof, err := probeEOF(func(int) ([]os.DirEntry, error) { return nil, want })
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
	if eof {
		t.Error("eof = true on a storage error")
	}

	eof, err = probeEOF(func(int) ([]os.DirEntry, error) { return nil, io.EOF })
	if err != nil || !eof {
		t.Errorf("EOF probe = (%v, %v), want (true, nil)", eof, err)
	}
}

func TestReadDirRejectsNonPositiveParameters(t *testing.T) {
	f := openTree(t)
	defer func() { _ = f.Close() }()

	for _, tc := range []struct{ page, budget int }{{0, 10}, {-1, 10}, {10, 0}, {10, -1}} {
		if _, err := f.ReadDir(context.Background(), ".", "", tc.page, tc.budget); err == nil {
			t.Errorf("page=%d budget=%d: want an error, got nil", tc.page, tc.budget)
		}
	}
}

func TestOpenFileRejectsDirectoriesAndSymlinks(t *testing.T) {
	f := openTree(t)
	defer func() { _ = f.Close() }()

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
	defer func() { _ = file.Close() }()
	buf := make([]byte, 5)
	if _, err := file.Read(buf); err != nil || string(buf) != "hello" {
		t.Errorf("read = %q, %v", buf, err)
	}
}

// TestOpenFileRefusesFIFOWithoutBlocking: opening a FIFO read-only waits for a
// writer forever, so the refusal must not depend on the open returning. The
// goroutine plus timeout turns a regression into a failure instead of a hang.
func TestOpenFileRefusesFIFOWithoutBlocking(t *testing.T) {
	f := openTree(t)
	defer func() { _ = f.Close() }()

	done := make(chan error, 1)
	go func() {
		file, err := f.OpenFile("pipe")
		if file != nil {
			_ = file.Close()
		}
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, ErrUnsupportedType) {
			t.Errorf("err = %v, want ErrUnsupportedType", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OpenFile blocked on a FIFO instead of refusing it")
	}
}

// TestReadDirRefusesFIFOWithoutBlocking: a FIFO is refused by the stat pre-check
// before any open, so this pins the refusal and its promptness — not the
// non-blocking open, which only matters in the rename race the pre-check cannot
// see (that is OpenFile's test to catch).
func TestReadDirRefusesFIFOWithoutBlocking(t *testing.T) {
	f := openTree(t)
	defer func() { _ = f.Close() }()

	done := make(chan error, 1)
	go func() {
		_, err := f.ReadDir(context.Background(), "pipe", "", 10, 100)
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, ErrUnsupportedType) {
			t.Errorf("err = %v, want ErrUnsupportedType", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadDir blocked on a FIFO instead of refusing it")
	}
}

func TestWalkRespectsDepthAndSkipsSymlinks(t *testing.T) {
	f := openTree(t)
	defer func() { _ = f.Close() }()

	var seen []string
	walk := func(rel string, depth int) error {
		return f.Walk(context.Background(), rel, WalkOptions{MaxDepth: depth, ScanBudget: 1000},
			func(rel string, _ os.FileInfo) error {
				seen = append(seen, rel)
				return nil
			})
	}

	if err := walk(".", 8); err != nil {
		t.Fatalf("Walk: %v", err)
	}
	// Depth-first, name order; the start node is visited first; symlinks and the
	// fifo are skipped.
	if got, want := seen, []string{".", "a.txt", "dir", "dir/b.txt"}; !slices.Equal(got, want) {
		t.Errorf("seen = %v, want %v", got, want)
	}

	if err := walk("dir", 1); err != nil {
		t.Errorf("shallow walk: %v", err)
	}

	// The depth limit is still enforced, with its original error.
	if err := walk(".", 1); !errors.Is(err, ErrTooManyEntries) {
		t.Errorf("depth overflow: err = %v, want ErrTooManyEntries", err)
	}
}

func TestWalkAbortsWhenScanBudgetExceeded(t *testing.T) {
	f := openDir(t, t.TempDir())
	defer func() { _ = f.Close() }()
	mustFiles(t, f.Name(), "big/a", "big/b", "big/c", "big/d", "big/e", "big/f")

	err := f.Walk(context.Background(), ".", WalkOptions{MaxDepth: 8, ScanBudget: 3},
		func(string, os.FileInfo) error { return nil })
	if !errors.Is(err, ErrTooManyEntries) {
		t.Errorf("err = %v, want ErrTooManyEntries", err)
	}
}

// TestWalkAbortsOnPagedWindowLimited: with a scan budget above one batch the
// clipped window still holds entries to page through (StatusMoreWindowLimited);
// Walk must treat that as over budget too rather than paging into a directory it
// cannot prove it saw whole.
func TestWalkAbortsOnPagedWindowLimited(t *testing.T) {
	f := openDir(t, t.TempDir())
	defer func() { _ = f.Close() }()
	names := make([]string, 1200)
	for i := range names {
		names[i] = filepath.Join("big", fmt.Sprintf("f%04d", i))
	}
	mustFiles(t, f.Name(), names...)

	err := f.Walk(context.Background(), ".", WalkOptions{MaxDepth: 8, ScanBudget: 1100},
		func(string, os.FileInfo) error { return nil })
	if !errors.Is(err, ErrTooManyEntries) {
		t.Errorf("err = %v, want ErrTooManyEntries", err)
	}
}

func TestWalkCompletesWithinScanBudget(t *testing.T) {
	f := openDir(t, t.TempDir())
	defer func() { _ = f.Close() }()
	mustFiles(t, f.Name(), "big/a", "big/b", "big/c", "big/d", "big/e", "big/f")

	var seen []string
	err := f.Walk(context.Background(), "big", WalkOptions{MaxDepth: 8, ScanBudget: 6},
		func(rel string, _ os.FileInfo) error {
			seen = append(seen, rel)
			return nil
		})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	want := []string{"big", "big/a", "big/b", "big/c", "big/d", "big/e", "big/f"}
	if !slices.Equal(seen, want) {
		t.Errorf("seen = %v, want %v", seen, want)
	}
}

func openTree(t *testing.T) *FS {
	t.Helper()
	return openDir(t, newTree(t))
}

func openDir(t *testing.T, root string) *FS {
	t.Helper()
	f, err := Open(root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return f
}
