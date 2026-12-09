package store

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/suanova/cubestack/fileservice/internal/vfs"
)

// testScanBudget is a value the walker will not hit for these small trees; the
// per-directory cap is exercised by the vfs tests.
const testScanBudget = 1000

func readZip(t *testing.T, body []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	out := map[string]string{}
	for _, f := range zr.File {
		if f.Method != zip.Store {
			t.Errorf("%s uses method %d, want STORE", f.Name, f.Method)
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open %s: %v", f.Name, err)
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read %s: %v", f.Name, err)
		}
		out[f.Name] = string(data)
	}
	return out
}

func TestZipKeepsStructureAndEmptyDirectories(t *testing.T) {
	space := openSpace(t, map[string][]byte{
		"dir/a.txt":     []byte("A"),
		"dir/sub/b.txt": []byte("B"),
	})
	if err := mkdir(t, spaceRoot(space), "dir/empty"); err != nil {
		t.Fatalf("mkdir empty: %v", err)
	}

	var buf bytes.Buffer
	if err := Zip(context.Background(), space, "dir", &buf, Limits{MaxDepth: 8, MaxEntries: 100, ScanBudget: testScanBudget}); err != nil {
		t.Fatalf("Zip: %v", err)
	}

	entries := readZip(t, buf.Bytes())
	for _, want := range []string{"dir/", "dir/a.txt", "dir/sub/", "dir/sub/b.txt", "dir/empty/"} {
		if _, ok := entries[want]; !ok {
			t.Errorf("missing %q in %v", want, keys(entries))
		}
	}
	if entries["dir/a.txt"] != "A" || entries["dir/sub/b.txt"] != "B" {
		t.Errorf("contents = %v", entries)
	}
	if len(entries) != 5 {
		t.Errorf("entries = %v, want exactly 5", keys(entries))
	}
}

// TestZipOfSpaceRootHasNoLeadingDirectory pins the naming of a space-root
// archive: entries are relative to the root, and there is no entry for the root
// itself (a "." or "/" name would be meaningless in an extractor).
func TestZipOfSpaceRootHasNoLeadingDirectory(t *testing.T) {
	space := openSpace(t, map[string][]byte{
		"a.txt":     []byte("A"),
		"sub/b.txt": []byte("B"),
	})

	var buf bytes.Buffer
	if err := Zip(context.Background(), space, ".", &buf, Limits{MaxDepth: 8, MaxEntries: 100, ScanBudget: testScanBudget}); err != nil {
		t.Fatalf("Zip: %v", err)
	}
	want := map[string]string{"a.txt": "A", "sub/": "", "sub/b.txt": "B"}
	if got := readZip(t, buf.Bytes()); !maps.Equal(got, want) {
		t.Errorf("entries = %v, want %v", keys(got), keys(want))
	}
}

func TestZipSkipsSymlinks(t *testing.T) {
	space := openSpace(t, map[string][]byte{"dir/real.txt": []byte("R")})
	if err := symlink(t, spaceRoot(space), "/etc/passwd", "dir/escape"); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	var buf bytes.Buffer
	if err := Zip(context.Background(), space, "dir", &buf, Limits{MaxDepth: 8, MaxEntries: 100, ScanBudget: testScanBudget}); err != nil {
		t.Fatalf("Zip: %v", err)
	}
	entries := readZip(t, buf.Bytes())
	if _, ok := entries["dir/escape"]; ok {
		t.Error("symlink was archived")
	}
	if entries["dir/real.txt"] != "R" {
		t.Errorf("real file missing from %v", keys(entries))
	}
}

func TestZipSkipsSpecialFiles(t *testing.T) {
	space := openSpace(t, map[string][]byte{"dir/real.txt": []byte("R")})
	if err := syscall.Mkfifo(filepath.Join(spaceRoot(space), "dir/pipe"), 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}

	var buf bytes.Buffer
	if err := Zip(context.Background(), space, "dir", &buf, Limits{MaxDepth: 8, MaxEntries: 100, ScanBudget: testScanBudget}); err != nil {
		t.Fatalf("Zip: %v", err)
	}
	entries := readZip(t, buf.Bytes())
	if _, ok := entries["dir/pipe"]; ok {
		t.Error("special file was archived")
	}
}

// TestZipEnforcesEntryLimit: exceeding the total entry cap is the archive's own
// failure, distinct from the walker's depth/scan refusal, so the HTTP layer can
// tell "too many files to archive" from "tree too big to walk".
func TestZipEnforcesEntryLimit(t *testing.T) {
	files := map[string][]byte{}
	for _, n := range []string{"a", "b", "c"} {
		files["dir/"+n+".txt"] = []byte("x")
	}
	space := openSpace(t, files)

	err := Zip(context.Background(), space, "dir", &bytes.Buffer{}, Limits{MaxDepth: 8, MaxEntries: 2, ScanBudget: testScanBudget})
	if !errors.Is(err, ErrArchiveTooLarge) {
		t.Errorf("err = %v, want ErrArchiveTooLarge", err)
	}
}

// TestZipRefusesNonPositiveEntryCap: the zero value must not read as "no cap".
func TestZipRefusesNonPositiveEntryCap(t *testing.T) {
	space := openSpace(t, map[string][]byte{"dir/a.txt": []byte("x")})

	err := Zip(context.Background(), space, "dir", &bytes.Buffer{}, Limits{MaxDepth: 8, MaxEntries: 0, ScanBudget: testScanBudget})
	if !errors.Is(err, ErrArchiveTooLarge) {
		t.Errorf("err = %v, want ErrArchiveTooLarge", err)
	}
}

// TestZipTruncatedArchiveIsNotValidZip is the property that matters most: an
// archive that failed partway must not be finalised. Writing the central
// directory would turn the truncated bytes into a structurally valid archive
// that silently omits files, which is the worst outcome for a download.
//
// The first file is large enough to overflow archive/zip's internal writer
// buffer, so bytes really reach w on the error path; a regression that called
// zw.Close() would flush them into a parseable archive.
func TestZipTruncatedArchiveIsNotValidZip(t *testing.T) {
	big := bytes.Repeat([]byte("A"), 1<<16)
	space := openSpace(t, map[string][]byte{
		"dir/a.bin": big,
		"dir/b.bin": []byte("B"),
		"dir/c.bin": []byte("C"),
	})

	var buf bytes.Buffer
	err := Zip(context.Background(), space, "dir", &buf, Limits{MaxDepth: 8, MaxEntries: 2, ScanBudget: testScanBudget})
	if !errors.Is(err, ErrArchiveTooLarge) {
		t.Fatalf("err = %v, want ErrArchiveTooLarge", err)
	}
	if buf.Len() == 0 {
		t.Fatal("no bytes reached the writer; the truncation property is not exercised")
	}
	if _, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len())); err == nil {
		t.Fatal("truncated archive parsed as a valid zip; Zip finalised the writer on an error path")
	}
}

// TestZipIncludesNonUTF8Names: a name JSON cannot carry is left out of the
// listing, but an archive must never drop data — a ZIP entry name is bytes, so
// the entry travels through the walk untouched.
func TestZipIncludesNonUTF8Names(t *testing.T) {
	const rawFile = "dir/bad\xff.txt"
	const rawDir = "dir/sub\xfe"
	space := openSpace(t, map[string][]byte{
		"dir/ok.txt":          []byte("ok"),
		rawFile:               []byte("bad"),
		rawDir + "/child.txt": []byte("child"),
	})

	var buf bytes.Buffer
	if err := Zip(context.Background(), space, "dir", &buf, Limits{MaxDepth: 8, MaxEntries: 100, ScanBudget: testScanBudget}); err != nil {
		t.Fatalf("Zip: %v", err)
	}

	entries := readZip(t, buf.Bytes())
	for _, want := range []string{"dir/", "dir/ok.txt", rawFile, rawDir + "/", rawDir + "/child.txt"} {
		if _, ok := entries[want]; !ok {
			t.Errorf("archive is missing %q (entries: %v)", want, entries)
		}
	}
	if got := entries[rawFile]; got != "bad" {
		t.Errorf("entry %q body = %q, want %q", rawFile, got, "bad")
	}
}

// TestZipRefusesBackslashInEntryName: on Linux a backslash is an ordinary name
// byte, so a tenant can create "dir/..\..\x". Extractors that treat it as a
// separator would read that as a traversal, so the archive must fail rather than
// carry the name.
func TestZipRefusesBackslashInEntryName(t *testing.T) {
	space := openSpace(t, map[string][]byte{`dir/..\..\x`: []byte("x")})

	var buf bytes.Buffer
	err := Zip(context.Background(), space, "dir", &buf, Limits{MaxDepth: 8, MaxEntries: 100, ScanBudget: testScanBudget})
	if !errors.Is(err, ErrUnsafeArchiveName) {
		t.Fatalf("err = %v, want ErrUnsafeArchiveName", err)
	}
	if _, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len())); err == nil {
		t.Fatal("an archive carrying a backslash name was finalised")
	}
}

func TestZipEnforcesDepthLimit(t *testing.T) {
	space := openSpace(t, map[string][]byte{"dir/a/b/c.txt": []byte("deep")})

	err := Zip(context.Background(), space, "dir", &bytes.Buffer{}, Limits{MaxDepth: 1, MaxEntries: 100, ScanBudget: testScanBudget})
	if !errors.Is(err, vfs.ErrTooManyEntries) {
		t.Errorf("err = %v, want ErrTooManyEntries", err)
	}
}

func TestZipRefusesNonPositiveScanBudget(t *testing.T) {
	space := openSpace(t, map[string][]byte{"dir/a.txt": []byte("x")})

	err := Zip(context.Background(), space, "dir", &bytes.Buffer{}, Limits{MaxDepth: 8, MaxEntries: 100, ScanBudget: 0})
	if err == nil {
		t.Error("expected an error for a non-positive scan budget")
	}
}

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
