package vfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func opened(t *testing.T, root string) *FS {
	t.Helper()
	f, err := Open(root)
	if err != nil {
		t.Fatalf("open %s: %v", root, err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func TestReservedCoversTheStagingDirectory(t *testing.T) {
	for _, rel := range []string{TempDirName, TempDirName + "/up-1", TempDirName + "/a/b"} {
		if !Reserved(rel) {
			t.Errorf("Reserved(%q) = false, want true", rel)
		}
	}
	// Only the directory itself: a name that merely starts with it is the
	// tenant's own file, and a nested one is just a directory they made.
	for _, rel := range []string{".cubestack-tmp-x", "x/.cubestack-tmp", "a.txt", "."} {
		if Reserved(rel) {
			t.Errorf("Reserved(%q) = true, want false", rel)
		}
	}
}

func TestMkdirCreatesOneLevel(t *testing.T) {
	root := newTree(t)
	f := opened(t, root)

	if err := f.Mkdir("fresh", 0o755); err != nil {
		t.Fatalf("Mkdir(fresh): %v", err)
	}
	if info, err := os.Stat(filepath.Join(root, "fresh")); err != nil || !info.IsDir() {
		t.Fatalf("fresh is not a directory: %v", err)
	}

	// A name that is already there is ErrExists, which the API turns into
	// "fine" or "conflict" depending on what it found.
	if err := f.Mkdir("fresh", 0o755); !errors.Is(err, ErrExists) {
		t.Errorf("Mkdir on an existing dir = %v, want ErrExists", err)
	}
	// One level at a time: the API creates a tree by walking down it (§8.2).
	if err := f.Mkdir("missing/sub", 0o755); err == nil || errors.Is(err, ErrExists) {
		t.Errorf("Mkdir with a missing parent = %v, want a plain error", err)
	}
	if err := f.Mkdir(".", 0o755); !errors.Is(err, ErrBadPath) {
		t.Errorf("Mkdir(.) = %v, want ErrBadPath", err)
	}
	if err := f.Mkdir("escape/x", 0o755); !errors.Is(err, ErrSymlink) {
		t.Errorf("Mkdir through a symlink = %v, want ErrSymlink", err)
	}
	if err := f.Mkdir("a.txt/x", 0o755); err == nil {
		t.Error("Mkdir through a regular file should fail")
	}
}

func TestCreateExclusiveRefusesAnExistingName(t *testing.T) {
	root := newTree(t)
	f := opened(t, root)
	if err := f.Mkdir(TempDirName, 0o700); err != nil {
		t.Fatalf("Mkdir staging: %v", err)
	}

	file, err := f.CreateExclusive(TempDirName+"/up-1", 0o600)
	if err != nil {
		t.Fatalf("CreateExclusive: %v", err)
	}
	if _, err := file.WriteString("payload"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// A name that cannot be reused is the point: two uploads never share one.
	if _, err := f.CreateExclusive(TempDirName+"/up-1", 0o600); !errors.Is(err, ErrExists) {
		t.Errorf("CreateExclusive on an existing name = %v, want ErrExists", err)
	}
	if _, err := f.CreateExclusive("nowhere/up-2", 0o600); err == nil || errors.Is(err, ErrExists) {
		t.Errorf("CreateExclusive in a missing directory = %v, want a plain error", err)
	}
	if _, err := f.CreateExclusive("inside/up-3", 0o600); !errors.Is(err, ErrSymlink) {
		t.Errorf("CreateExclusive through a symlink = %v, want ErrSymlink", err)
	}
}

func TestLinkIsTheCommitAndRefusesAnExistingTarget(t *testing.T) {
	root := newTree(t)
	f := opened(t, root)
	if err := f.Mkdir(TempDirName, 0o700); err != nil {
		t.Fatalf("Mkdir staging: %v", err)
	}

	temp := TempDirName + "/up-1"
	file, err := f.CreateExclusive(temp, 0o600)
	if err != nil {
		t.Fatalf("CreateExclusive: %v", err)
	}
	if _, err := file.WriteString("committed"); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = file.Close()

	if err := f.Link(temp, "doc.txt"); err != nil {
		t.Fatalf("Link (the commit): %v", err)
	}
	// The committed name is the staging file's own inode, not a copy.
	staged, err := os.Lstat(filepath.Join(root, TempDirName, "up-1"))
	if err != nil {
		t.Fatalf("lstat the staged file: %v", err)
	}
	committed, err := os.Lstat(filepath.Join(root, "doc.txt"))
	if err != nil {
		t.Fatalf("lstat the committed file: %v", err)
	}
	if !os.SameFile(staged, committed) {
		t.Error("the committed file is not the staged inode")
	}
	if err := f.Remove(temp); err != nil {
		t.Fatalf("Remove the staged name: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(root, "doc.txt")); err != nil || string(body) != "committed" {
		t.Fatalf("committed content = %q, %v", body, err)
	}

	// The property the whole design rests on: a target that exists is never
	// touched, so a second upload of the same name loses instead of winning.
	second := TempDirName + "/up-2"
	if file, err := f.CreateExclusive(second, 0o600); err != nil {
		t.Fatalf("CreateExclusive second: %v", err)
	} else {
		_, _ = file.WriteString("second")
		_ = file.Close()
	}
	if err := f.Link(second, "doc.txt"); !errors.Is(err, ErrExists) {
		t.Errorf("Link onto an existing target = %v, want ErrExists", err)
	}
	if body, _ := os.ReadFile(filepath.Join(root, "doc.txt")); string(body) != "committed" {
		t.Errorf("the existing file was modified: %q", body)
	}

	if err := f.Link(second, "escape/doc.txt"); !errors.Is(err, ErrSymlink) {
		t.Errorf("Link through a symlink = %v, want ErrSymlink", err)
	}
}

func TestRemoveRules(t *testing.T) {
	root := newTree(t)
	f := opened(t, root)

	if err := f.Remove("."); !errors.Is(err, ErrBadPath) {
		t.Errorf("Remove(.) = %v, want ErrBadPath", err)
	}
	if err := f.Remove("dir"); !errors.Is(err, ErrNotEmpty) {
		t.Errorf("Remove of a non-empty dir = %v, want ErrNotEmpty", err)
	}
	if err := f.Remove("inside"); err != nil {
		t.Errorf("Remove of a symlink = %v, want ok (the link goes, the target stays)", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "inside")); !os.IsNotExist(err) {
		t.Error("the symlink is still there")
	}
	if _, err := os.Stat(filepath.Join(root, "a.txt")); err != nil {
		t.Errorf("removing the link removed its target: %v", err)
	}
	if err := f.Remove("pipe"); err != nil {
		t.Errorf("Remove of a FIFO = %v, want ok", err)
	}
	if err := f.Remove("a.txt"); err != nil {
		t.Errorf("Remove of a file = %v, want ok", err)
	}
	if err := f.Remove("a.txt"); !os.IsNotExist(err) {
		t.Errorf("Remove of a missing entry = %v, want a not-exist error", err)
	}
	if err := f.Remove("escape/x"); !errors.Is(err, ErrSymlink) {
		t.Errorf("Remove through a symlink = %v, want ErrSymlink", err)
	}
}

func TestRemoveTreeDeletesUnservableEntriesToo(t *testing.T) {
	root := newTree(t)
	f := opened(t, root)

	// A directory holding exactly what the read side refuses to serve: a symlink
	// pointing at a file inside the space, and a FIFO. A delete that only knew
	// about servable entries would leave this directory undeletable.
	mustWrite(t, filepath.Join(root, "tree", "sub", "f.txt"), "f")
	mustWrite(t, filepath.Join(root, "tree", "note.txt"), "n")
	if err := os.Symlink("../a.txt", filepath.Join(root, "tree", "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "tree", "pipe"), 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}

	removed, err := f.RemoveTree(context.Background(), "tree", RemoveLimits{MaxDepth: 8, MaxEntries: 100})
	if err != nil {
		t.Fatalf("RemoveTree: %v", err)
	}
	// tree, sub, sub/f.txt, note.txt, link, pipe
	if removed != 6 {
		t.Errorf("removed = %d, want 6", removed)
	}
	if _, err := os.Lstat(filepath.Join(root, "tree")); !os.IsNotExist(err) {
		t.Error("tree is still there")
	}
	// The link went; what it pointed at did not.
	if _, err := os.Stat(filepath.Join(root, "a.txt")); err != nil {
		t.Errorf("the symlink's target was removed: %v", err)
	}

	if _, err := f.RemoveTree(context.Background(), ".", RemoveLimits{MaxDepth: 8, MaxEntries: 100}); !errors.Is(err, ErrBadPath) {
		t.Errorf("RemoveTree(.) = %v, want ErrBadPath", err)
	}
}

func TestRemoveTreeStopsAtItsLimitsAndReportsWhatItRemoved(t *testing.T) {
	root := newTree(t)
	f := opened(t, root)
	for _, n := range []string{"deep/a/b/c/d.txt", "many/1", "many/2", "many/3"} {
		mustWrite(t, filepath.Join(root, n), "x")
	}

	// Depth: a tree deeper than the budget stops rather than skipping a level.
	// Nothing is removed here because the whole tree is one chain — the limit is
	// met before any entry is deletable, which is the honest answer.
	if removed, err := f.RemoveTree(context.Background(), "deep", RemoveLimits{MaxDepth: 2, MaxEntries: 100}); !errors.Is(err, ErrTooManyEntries) {
		t.Errorf("RemoveTree past the depth limit = %v, want ErrTooManyEntries", err)
	} else if removed != 0 {
		t.Errorf("removed = %d, want 0: nothing was deletable before the limit", removed)
	}

	// Entries: the same limit, and this one does remove something first — the
	// count is how a caller tells a partial delete from a refused one.
	if removed, err := f.RemoveTree(context.Background(), "many", RemoveLimits{MaxDepth: 8, MaxEntries: 2}); !errors.Is(err, ErrTooManyEntries) {
		t.Errorf("RemoveTree past the entry limit = %v, want ErrTooManyEntries", err)
	} else if removed != 2 {
		t.Errorf("removed = %d, want 2", removed)
	}

	// A cancelled request stops rather than emptying the directory first.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.RemoveTree(ctx, "dir", RemoveLimits{MaxDepth: 8, MaxEntries: 100}); !errors.Is(err, context.Canceled) {
		t.Errorf("RemoveTree with a cancelled context = %v, want context.Canceled", err)
	}
}

func TestInitRootLeavesARootThatIsAlreadyOwned(t *testing.T) {
	// As root the fixture root is root-owned, which is the branch InitRoot is
	// meant to act on: the test would be asserting the opposite of its name.
	if os.Geteuid() == 0 {
		t.Skip("running as root: the fixture root belongs to the other branch")
	}
	root := newTree(t)
	f := opened(t, root)

	// The test runs as the developer, so this root is not root-owned: that is the
	// branch where the service leaves it alone, which is what keeps a tenant's
	// own chown from being undone by the next upload.
	before, err := os.Stat(root)
	if err != nil {
		t.Fatalf("stat root: %v", err)
	}
	if err := f.InitRoot(os.Getuid(), os.Getgid()); err != nil {
		t.Fatalf("InitRoot: %v", err)
	}
	after, err := os.Stat(root)
	if err != nil {
		t.Fatalf("stat root: %v", err)
	}
	if before.Mode() != after.Mode() {
		t.Errorf("the mode of an already-owned root changed: %v → %v", before.Mode(), after.Mode())
	}
}

// stubInfo decides the root-owned branch without being root: the answer is a
// property of the stat, not of the process that reads it.
type stubInfo struct{ sys any }

func (s stubInfo) Name() string       { return "stub" }
func (s stubInfo) Size() int64        { return 0 }
func (s stubInfo) Mode() os.FileMode  { return os.ModeDir }
func (s stubInfo) ModTime() time.Time { return time.Time{} }
func (s stubInfo) IsDir() bool        { return true }
func (s stubInfo) Sys() any           { return s.sys }

func TestOwnedByRoot(t *testing.T) {
	cases := []struct {
		name string
		sys  any
		want bool
	}{
		{"what CSI leaves", &syscall.Stat_t{Uid: 0, Gid: 0}, true},
		{"a tenant's own root", &syscall.Stat_t{Uid: 1000, Gid: 1000}, false},
		{"root-owned but another group", &syscall.Stat_t{Uid: 0, Gid: 107}, false},
		{"a stat without ids", nil, false},
	}
	for _, c := range cases {
		if got := ownedByRoot(stubInfo{sys: c.sys}); got != c.want {
			t.Errorf("ownedByRoot(%s) = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestReadDirHidesTheStagingDirectory(t *testing.T) {
	root := newTree(t)
	f := opened(t, root)
	if err := f.Mkdir(TempDirName, 0o700); err != nil {
		t.Fatalf("Mkdir staging: %v", err)
	}
	if file, err := f.CreateExclusive(TempDirName+"/up-1", 0o600); err != nil {
		t.Fatalf("CreateExclusive: %v", err)
	} else {
		_ = file.Close()
	}

	page, err := f.ReadDir(context.Background(), ".", "", 100, 1000)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range page.Entries {
		if e.Name == TempDirName {
			t.Error("the staging directory is listed")
		}
	}
	// Listing the staging directory itself still works through this package: the
	// sweep reads it directly, and so does anyone diagnosing a stuck upload. The
	// API refuses the path outright (see the httpapi tests) — do not read this as
	// the directory being reachable from outside.
	inside, err := f.ReadDir(context.Background(), TempDirName, "", 100, 1000)
	if err != nil {
		t.Fatalf("ReadDir staging: %v", err)
	}
	if len(inside.Entries) != 1 || inside.Entries[0].Name != "up-1" {
		t.Errorf("staging entries = %v, want [up-1]", entryNames(inside.Entries))
	}

	// Hiding is the staging directory's own name at the space root, not the name
	// anywhere: a tenant may call one of their subdirectories that, and a listing
	// that dropped it would hide their data from them and from an archive.
	if err := f.Mkdir("notes", 0o755); err != nil {
		t.Fatalf("Mkdir notes: %v", err)
	}
	if err := f.Mkdir("notes/"+TempDirName, 0o755); err != nil {
		t.Fatalf("Mkdir a nested one: %v", err)
	}
	nested, err := f.ReadDir(context.Background(), "notes", "", 100, 1000)
	if err != nil {
		t.Fatalf("ReadDir notes: %v", err)
	}
	if len(nested.Entries) != 1 || nested.Entries[0].Name != TempDirName {
		t.Errorf("nested entries = %v, want [%s]", entryNames(nested.Entries), TempDirName)
	}
}

func TestRelRefusesANulPath(t *testing.T) {
	// The kernel answers EINVAL for a path carrying a NUL, which the API would
	// report as a fault; the malformed path is the caller's.
	for _, p := range []string{"a\x00b", "dir/a\x00b"} {
		if _, err := Rel(p); !errors.Is(err, ErrBadPath) {
			t.Errorf("Rel(%q) = %v, want ErrBadPath", p, err)
		}
	}
}

// TestRemoveTreeBudgetsTheDirectoryItRemoves: the directory is one of the
// entries, so a budget of two over a directory with two files stops at two.
func TestRemoveTreeBudgetsTheDirectoryItRemoves(t *testing.T) {
	root := newTree(t)
	f := opened(t, root)
	if err := f.Mkdir("tree", 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	mustWrite(t, filepath.Join(root, "tree", "a"), "1")
	mustWrite(t, filepath.Join(root, "tree", "b"), "2")

	removed, err := f.RemoveTree(context.Background(), "tree", RemoveLimits{MaxDepth: 8, MaxEntries: 2})
	if !errors.Is(err, ErrTooManyEntries) {
		t.Fatalf("RemoveTree over the budget = %v, want ErrTooManyEntries", err)
	}
	if removed != 2 {
		t.Errorf("removed = %d, want 2: the directory itself is the third entry", removed)
	}
	if _, err := os.Lstat(filepath.Join(root, "tree")); err != nil {
		t.Errorf("the directory was removed past the budget: %v", err)
	}
}

// TestRemoveTreeRemovesASymlinkWithoutFollowingIt: a link is an entry like any
// other, and what it points at is not this delete's to remove.
func TestRemoveTreeRemovesASymlinkWithoutFollowingIt(t *testing.T) {
	root := newTree(t)
	f := opened(t, root)
	if err := os.Mkdir(filepath.Join(root, "keep"), 0o755); err != nil {
		t.Fatalf("mkdir keep: %v", err)
	}
	mustWrite(t, filepath.Join(root, "keep", "child"), "mine")
	if err := os.Symlink("keep", filepath.Join(root, "tree")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	removed, err := f.RemoveTree(context.Background(), "tree", RemoveLimits{MaxDepth: 8, MaxEntries: 100})
	if err != nil {
		t.Fatalf("RemoveTree: %v", err)
	}
	if removed != 1 {
		t.Errorf("removed = %d, want 1 (the link)", removed)
	}
	if _, err := os.Stat(filepath.Join(root, "keep", "child")); err != nil {
		t.Errorf("the link was followed: %v", err)
	}
}

// TestRemoveTreeDoesNotFollowASwappedDirectoryName: a handle opens `tree`, the
// tenant renames it away and puts a symlink to `keep` at the old name. Traversal
// stays on the handle, so `keep`'s contents are not touched.
func TestRemoveTreeDoesNotFollowASwappedDirectoryName(t *testing.T) {
	root := newTree(t)
	f := opened(t, root)
	if err := os.Mkdir(filepath.Join(root, "tree"), 0o755); err != nil {
		t.Fatalf("mkdir tree: %v", err)
	}
	mustWrite(t, filepath.Join(root, "tree", "child"), "original")
	if err := os.Mkdir(filepath.Join(root, "keep"), 0o755); err != nil {
		t.Fatalf("mkdir keep: %v", err)
	}
	mustWrite(t, filepath.Join(root, "keep", "child"), "keep")

	f.afterOpenDir = func(rel string) {
		if rel != "tree" {
			return
		}
		if err := os.Rename(filepath.Join(root, "tree"), filepath.Join(root, "saved")); err != nil {
			t.Errorf("rename tree away: %v", err)
		}
		if err := os.Symlink("keep", filepath.Join(root, "tree")); err != nil {
			t.Errorf("symlink tree: %v", err)
		}
	}

	// The delete may fail (the name it would remove is a symlink now, not the
	// directory it walked); what matters is that it never walked into `keep`.
	_, _ = f.RemoveTree(context.Background(), "tree", RemoveLimits{MaxDepth: 8, MaxEntries: 100})
	if body, err := os.ReadFile(filepath.Join(root, "keep", "child")); err != nil || string(body) != "keep" {
		t.Fatalf("the swapped name redirected the delete: %q, %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(root, "saved", "child")); !os.IsNotExist(err) {
		t.Errorf("the child of the directory that was opened survived: %v", err)
	}
}

func TestScanNamesCountsRawNamesAndStopsAtItsBudget(t *testing.T) {
	root := newTree(t)
	f := opened(t, root)
	if err := f.Mkdir(TempDirName, 0o700); err != nil {
		t.Fatalf("mkdir staging: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, TempDirName, "up-1"), []byte("x"), 0o600); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	if err := os.Symlink("up-1", filepath.Join(root, TempDirName, "up-2")); err != nil {
		t.Fatalf("seed symlink: %v", err)
	}
	if err := os.Mkdir(filepath.Join(root, TempDirName, "sub"), 0o700); err != nil {
		t.Fatalf("seed dir: %v", err)
	}

	var all []string
	if err := f.ScanNames(context.Background(), TempDirName, 10, func(name string) error {
		all = append(all, name)
		return nil
	}); err != nil {
		t.Fatalf("ScanNames all: %v", err)
	}
	if len(all) != 3 {
		t.Errorf("ScanNames visited %d names (%v), want all 3 raw names", len(all), all)
	}

	calls := 0
	if err := f.ScanNames(context.Background(), TempDirName, 2, func(string) error {
		calls++
		return nil
	}); err != nil {
		t.Fatalf("ScanNames budget: %v", err)
	}
	if calls != 2 {
		t.Errorf("ScanNames with budget 2 made %d calls, want 2", calls)
	}

	if err := f.ScanNames(context.Background(), "missing", 10, func(string) error { return nil }); !os.IsNotExist(err) {
		t.Errorf("ScanNames of a missing directory = %v, want not-exist", err)
	}
}
