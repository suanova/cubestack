package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/suanova/cubestack/api/internal/vfs"
)

func spaceAt(t *testing.T, root string) *vfs.FS {
	t.Helper()
	fsys, err := vfs.Open(root)
	if err != nil {
		t.Fatalf("open space: %v", err)
	}
	t.Cleanup(func() { _ = fsys.Close() })
	return fsys
}

// mine is the owner a test can always set: the process's own identity. The
// service's real owners (1000:1000, 107:107) are asserted in the resolve and
// httpapi tests.
func mine() (int, int) { return os.Getuid(), os.Getgid() }

func stagingFiles(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, vfs.TempDirName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read staging: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestUploadCommitsAndLeavesNoStagingBehind(t *testing.T) {
	root := t.TempDir()
	fsys := spaceAt(t, root)
	uid, gid := mine()

	written, err := Upload(context.Background(), fsys, ".", "doc.txt", strings.NewReader("payload"), UploadOptions{UID: uid, GID: gid, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if written != int64(len("payload")) {
		t.Errorf("written = %d, want %d", written, len("payload"))
	}
	if body, err := os.ReadFile(filepath.Join(root, "doc.txt")); err != nil || string(body) != "payload" {
		t.Fatalf("committed content = %q, %v", body, err)
	}
	info, err := os.Stat(filepath.Join(root, "doc.txt"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != uploadMode {
		t.Errorf("mode = %v, want %v", info.Mode().Perm(), os.FileMode(uploadMode))
	}
	if left := stagingFiles(t, root); len(left) != 0 {
		t.Errorf("staging left behind: %v", left)
	}
}

func TestUploadWithTheLargestCapStillCountsBytes(t *testing.T) {
	root := t.TempDir()
	fsys := spaceAt(t, root)
	uid, gid := mine()

	// The cap is a config knob, so it can be its type's maximum: the "one byte
	// past" read must not overflow into a negative limit, which reads nothing and
	// would commit an empty file as a success.
	written, err := Upload(context.Background(), fsys, ".", "doc.txt", strings.NewReader("payload"), UploadOptions{
		UID: uid, GID: gid, MaxBytes: math.MaxInt64,
	})
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if written != int64(len("payload")) {
		t.Errorf("written = %d, want %d", written, len("payload"))
	}
	if body, err := os.ReadFile(filepath.Join(root, "doc.txt")); err != nil || string(body) != "payload" {
		t.Fatalf("committed content = %q, %v", body, err)
	}
}

func TestUploadRefusesAnExistingNameAndLeavesItAlone(t *testing.T) {
	root := t.TempDir()
	fsys := spaceAt(t, root)
	uid, gid := mine()
	if err := os.WriteFile(filepath.Join(root, "doc.txt"), []byte("first"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}

	_, err := Upload(context.Background(), fsys, ".", "doc.txt", strings.NewReader("second"), UploadOptions{UID: uid, GID: gid, MaxBytes: 1 << 20})
	if !errors.Is(err, vfs.ErrExists) {
		t.Fatalf("Upload over an existing name = %v, want ErrExists", err)
	}
	if body, _ := os.ReadFile(filepath.Join(root, "doc.txt")); string(body) != "first" {
		t.Errorf("the existing file changed: %q", body)
	}
	if left := stagingFiles(t, root); len(left) != 0 {
		t.Errorf("a refused upload left staging behind: %v", left)
	}
}

func TestUploadRefusesMoreThanItWillTake(t *testing.T) {
	root := t.TempDir()
	fsys := spaceAt(t, root)
	uid, gid := mine()

	written, err := Upload(context.Background(), fsys, ".", "big.bin", bytes.NewReader(make([]byte, 4096)), UploadOptions{UID: uid, GID: gid, MaxBytes: 1024})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Upload past the cap = %v, want ErrTooLarge", err)
	}
	// The service counts the bytes it actually received, not a header.
	if written <= 1024 {
		t.Errorf("written = %d, want more than the cap", written)
	}
	if _, err := os.Lstat(filepath.Join(root, "big.bin")); !os.IsNotExist(err) {
		t.Error("a refused upload was committed")
	}
	if left := stagingFiles(t, root); len(left) != 0 {
		t.Errorf("a refused upload left staging behind: %v", left)
	}
}

func TestUploadDoesNotCommitWhenTheSpaceWentAway(t *testing.T) {
	root := t.TempDir()
	fsys := spaceAt(t, root)
	uid, gid := mine()

	gone := errors.New("the space is being deleted")
	_, err := Upload(context.Background(), fsys, ".", "doc.txt", strings.NewReader("payload"), UploadOptions{
		UID: uid, GID: gid, MaxBytes: 1 << 20,
		// This is the last check before the commit: a space deleted while the
		// bytes were in flight must not receive them.
		Recheck: func() error { return gone },
	})
	if !errors.Is(err, gone) {
		t.Fatalf("Upload with a failed recheck = %v, want the recheck's error", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "doc.txt")); !os.IsNotExist(err) {
		t.Error("an upload whose recheck failed was committed")
	}
	if left := stagingFiles(t, root); len(left) != 0 {
		t.Errorf("the staging file outlived the refused upload: %v", left)
	}
}

func TestUploadDoesNotCommitWhenTheBodyFails(t *testing.T) {
	root := t.TempDir()
	fsys := spaceAt(t, root)
	uid, gid := mine()

	broken := errors.New("the client went away")
	body := io.MultiReader(strings.NewReader("half"), errReader{err: broken})
	_, err := Upload(context.Background(), fsys, ".", "doc.txt", body, UploadOptions{UID: uid, GID: gid, MaxBytes: 1 << 20})
	if !errors.Is(err, broken) {
		t.Fatalf("Upload with a broken body = %v, want the reader's error", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "doc.txt")); !os.IsNotExist(err) {
		t.Error("a partial upload was committed")
	}
	if left := stagingFiles(t, root); len(left) != 0 {
		t.Errorf("a partial upload left staging behind: %v", left)
	}
}

func TestUploadRefusesToCommitWhenItCannotOwnTheFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: every chown succeeds, so the failure cannot be provoked")
	}
	root := t.TempDir()
	fsys := spaceAt(t, root)

	// A uid this process cannot give a file to. The commit must not happen: a
	// file the space's environments cannot write is worse than a failed upload.
	_, err := Upload(context.Background(), fsys, ".", "doc.txt", strings.NewReader("payload"), UploadOptions{
		UID: os.Getuid() + 4242, GID: os.Getgid(), MaxBytes: 1 << 20,
	})
	if err == nil {
		t.Fatal("Upload committed a file it could not give to the space's owner")
	}
	if _, err := os.Lstat(filepath.Join(root, "doc.txt")); !os.IsNotExist(err) {
		t.Error("an upload that could not set the owner was committed")
	}
}

// blockingReader surrenders its bytes only when the test allows it, so a test can
// look at the space while an upload is provably in flight.
type blockingReader struct {
	started chan<- struct{}
	release <-chan struct{}
	sent    bool
}

func (b *blockingReader) Read(p []byte) (int, error) {
	if b.sent {
		return 0, io.EOF
	}
	b.sent = true
	close(b.started)
	<-b.release
	return copy(p, "held"), nil
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestSweepLeavesAStagingFileAnUploadIsHolding(t *testing.T) {
	root := t.TempDir()
	fsys := spaceAt(t, root)
	uid, gid := mine()

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := Upload(context.Background(), fsys, ".", "doc.txt", &blockingReader{started: started, release: release}, UploadOptions{UID: uid, GID: gid, MaxBytes: 1 << 20})
		done <- err
	}()
	<-started // the upload is inside the copy, holding the lock

	// A clock a day ahead and no retention at all: age cannot be the reason the
	// sweep leaves it. Only the lock can be.
	result, err := Sweep(context.Background(), fsys, time.Now().Add(24*time.Hour), SweepOptions{Retention: 0, MaxEntries: 100})
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if result.Removed != 0 || result.Failed != 0 {
		t.Errorf("the sweep touched a file a live upload holds: %+v", result)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(root, "doc.txt")); err != nil || string(body) != "held" {
		t.Fatalf("committed content = %q, %v", body, err)
	}
}

func TestSweepRemovesAbandonedStagingFilesOnly(t *testing.T) {
	root := t.TempDir()
	fsys := spaceAt(t, root)
	if err := fsys.Mkdir(vfs.TempDirName, 0o700); err != nil {
		t.Fatalf("mkdir staging: %v", err)
	}
	stale := filepath.Join(root, vfs.TempDirName, "up-stale")
	fresh := filepath.Join(root, vfs.TempDirName, "up-fresh")
	for _, name := range []string{stale, fresh} {
		if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	// Only the stale one is older than the retention.
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	// A directory in the staging directory is not ours to remove.
	if err := os.Mkdir(filepath.Join(root, vfs.TempDirName, "sub"), 0o700); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}

	result, err := Sweep(context.Background(), fsys, time.Now(), SweepOptions{Retention: time.Hour, MaxEntries: 100})
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if result.Removed != 1 {
		t.Errorf("removed = %d, want 1 (only the stale file)", result.Removed)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Error("the stale staging file is still there")
	}
	for _, keep := range []string{fresh, filepath.Join(root, vfs.TempDirName, "sub")} {
		if _, err := os.Lstat(keep); err != nil {
			t.Errorf("%s was removed: %v", keep, err)
		}
	}
}

func TestSweepStopsAtItsEntryBudget(t *testing.T) {
	root := t.TempDir()
	fsys := spaceAt(t, root)
	if err := fsys.Mkdir(vfs.TempDirName, 0o700); err != nil {
		t.Fatalf("mkdir staging: %v", err)
	}
	old := time.Now().Add(-2 * time.Hour)
	for _, name := range []string{"up-1", "up-2", "up-3"} {
		path := filepath.Join(root, vfs.TempDirName, name)
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
	}

	// The property: one sweep removes at most the budget, leaves the rest for
	// the next visit, and says how many it took. (It holds today because the
	// budget is also ReadDir's scan budget; the test pins the behaviour, not the
	// coupling that currently produces it.)
	result, err := Sweep(context.Background(), fsys, time.Now(), SweepOptions{Retention: time.Hour, MaxEntries: 2})
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if result.Removed != 2 {
		t.Errorf("removed = %d, want the budget of 2", result.Removed)
	}
	if left := stagingFiles(t, root); len(left) != 1 {
		t.Errorf("staging left = %v, want one entry", left)
	}
}

func TestSweepOfASpaceThatNeverUploadedIsNotAnError(t *testing.T) {
	root := t.TempDir()
	fsys := spaceAt(t, root)
	result, err := Sweep(context.Background(), fsys, time.Now(), SweepOptions{Retention: time.Hour, MaxEntries: 100})
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if result.Removed != 0 || result.Failed != 0 {
		t.Errorf("sweep of an empty space did something: %+v", result)
	}
}

func TestCreateDirectoryRules(t *testing.T) {
	root := t.TempDir()
	fsys := spaceAt(t, root)
	uid, gid := mine()

	if err := CreateDirectory(fsys, "notes", uid, gid); err != nil {
		t.Fatalf("CreateDirectory: %v", err)
	}
	info, err := os.Stat(filepath.Join(root, "notes"))
	if err != nil || !info.IsDir() {
		t.Fatalf("notes is not a directory: %v", err)
	}
	// A directory upload walks the tree level by level and reuses what is there.
	if err := CreateDirectory(fsys, "notes", uid, gid); err != nil {
		t.Errorf("CreateDirectory on an existing dir = %v, want nil", err)
	}
	if err := os.WriteFile(filepath.Join(root, "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := CreateDirectory(fsys, "file.txt", uid, gid); !errors.Is(err, ErrNotADirectory) {
		t.Errorf("CreateDirectory onto a file = %v, want ErrNotADirectory", err)
	}
	if err := CreateDirectory(fsys, "missing/sub", uid, gid); err == nil {
		t.Error("CreateDirectory with a missing parent should fail")
	}
}

func TestCreateDirectoryDoesNotLeaveWhatItCannotOwn(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: every chown succeeds, so the failure cannot be provoked")
	}
	root := t.TempDir()
	fsys := spaceAt(t, root)

	// A directory whose owner cannot be set must not stay: the space's own user
	// could not write into it, and nobody else would know why it is there.
	err := CreateDirectory(fsys, "notes", os.Getuid()+4242, os.Getgid())
	if err == nil {
		t.Fatal("CreateDirectory claimed a directory it could not give away")
	}
	if _, err := os.Lstat(filepath.Join(root, "notes")); !os.IsNotExist(err) {
		t.Error("the directory was left behind")
	}
}

func TestRenameRules(t *testing.T) {
	root := t.TempDir()
	fsys := spaceAt(t, root)
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("one"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "dir", "inner"), 0o755); err != nil {
		t.Fatalf("seed dir: %v", err)
	}

	if err := Rename(fsys, "hello.txt", "hello-v2.txt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "hello.txt")); !os.IsNotExist(err) {
		t.Error("the old name is still there")
	}
	if body, err := os.ReadFile(filepath.Join(root, "hello-v2.txt")); err != nil || string(body) != "one" {
		t.Fatalf("renamed content = %q, %v", body, err)
	}
	// The name it already has is not a conflict with itself.
	if err := Rename(fsys, "hello-v2.txt", "hello-v2.txt"); err != nil {
		t.Errorf("Rename to the same name = %v, want nil", err)
	}

	if err := os.WriteFile(filepath.Join(root, "taken.txt"), []byte("taken"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := Rename(fsys, "hello-v2.txt", "taken.txt"); !errors.Is(err, vfs.ErrExists) {
		t.Errorf("Rename onto an existing name = %v, want ErrExists", err)
	}
	if body, _ := os.ReadFile(filepath.Join(root, "taken.txt")); string(body) != "taken" {
		t.Errorf("the target was replaced: %q", body)
	}

	// A directory moves, and is refused when the name is taken.
	if err := Rename(fsys, "dir", "dir-v2"); err != nil {
		t.Errorf("Rename of a directory = %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "dir-v2", "inner")); err != nil {
		t.Errorf("the directory did not move with its contents: %v", err)
	}
	if err := os.Mkdir(filepath.Join(root, "taken-dir"), 0o755); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := Rename(fsys, "dir-v2", "taken-dir"); !errors.Is(err, vfs.ErrExists) {
		t.Errorf("Rename of a directory onto an existing name = %v, want ErrExists", err)
	}

	// A rename is within one directory: a separator would be a move.
	if err := Rename(fsys, "taken.txt", "sub/name.txt"); !errors.Is(err, vfs.ErrBadPath) {
		t.Errorf("Rename with a path in newName = %v, want ErrBadPath", err)
	}
	if err := Rename(fsys, "nothing.txt", "any.txt"); !os.IsNotExist(err) {
		t.Errorf("Rename of a missing entry = %v, want a not-exist error", err)
	}
	if err := Rename(fsys, "nothing.txt", "nothing.txt"); !os.IsNotExist(err) {
		t.Errorf("Rename of a missing entry to its own name = %v, want a not-exist error", err)
	}
}

func TestDeleteRules(t *testing.T) {
	root := t.TempDir()
	fsys := spaceAt(t, root)
	if err := os.MkdirAll(filepath.Join(root, "tree", "sub"), 0o755); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for _, name := range []string{"tree/a", "tree/sub/b", "tree/sub/c"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	limits := vfs.RemoveLimits{MaxDepth: 8, MaxEntries: 100}

	// Without recursion a non-empty directory is refused, and nothing is removed.
	if removed, err := Delete(context.Background(), fsys, "tree", false, limits); !errors.Is(err, vfs.ErrNotEmpty) {
		t.Errorf("Delete of a non-empty dir without recursive = %v (removed %d), want ErrNotEmpty", err, removed)
	}
	if _, err := os.Stat(filepath.Join(root, "tree", "a")); err != nil {
		t.Errorf("a refused delete removed something: %v", err)
	}

	removed, err := Delete(context.Background(), fsys, "tree", true, limits)
	if err != nil {
		t.Fatalf("recursive Delete: %v", err)
	}
	if removed != 5 { // tree, tree/sub, a, b, c
		t.Errorf("removed = %d, want 5", removed)
	}
	if _, err := os.Lstat(filepath.Join(root, "tree")); !os.IsNotExist(err) {
		t.Error("the tree is still there")
	}

	if err := os.WriteFile(filepath.Join(root, "one.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if removed, err := Delete(context.Background(), fsys, "one.txt", false, limits); err != nil || removed != 1 {
		t.Errorf("Delete of a file = (%d, %v), want (1, nil)", removed, err)
	}
	if _, err := Delete(context.Background(), fsys, ".", true, limits); !errors.Is(err, vfs.ErrBadPath) {
		t.Errorf("Delete of the space root = %v, want ErrBadPath", err)
	}
}

// TestFinishFileRenameChecksBothNames: after the link, either name can be
// replaced. The old name is dropped only when both still match the linked
// file; a replaced name is left alone, and a replaced source is an error.
func TestFinishFileRenameChecksBothNames(t *testing.T) {
	seed := func(t *testing.T, files map[string]string) (string, *vfs.FS) {
		t.Helper()
		root := t.TempDir()
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
				t.Fatalf("seed %s: %v", name, err)
			}
		}
		return root, spaceAt(t, root)
	}

	t.Run("both names are the linked file", func(t *testing.T) {
		root, fsys := seed(t, map[string]string{"a": "X"})
		if err := os.Link(filepath.Join(root, "a"), filepath.Join(root, "b")); err != nil {
			t.Fatalf("link: %v", err)
		}
		linked, err := fsys.Stat("a")
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if err := finishFileRename(fsys, "a", "b", linked); err != nil {
			t.Fatalf("finishFileRename: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(root, "a")); !os.IsNotExist(err) {
			t.Error("the old name is still there")
		}
		if body, err := os.ReadFile(filepath.Join(root, "b")); err != nil || string(body) != "X" {
			t.Errorf("the new name = %q, %v, want X", body, err)
		}
	})

	t.Run("the destination was replaced", func(t *testing.T) {
		// a is the linked file X; b was deleted and replaced by Y.
		root, fsys := seed(t, map[string]string{"a": "X", "b": "Y"})
		linked, err := fsys.Stat("a")
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		err = finishFileRename(fsys, "a", "b", linked)
		if !errors.Is(err, vfs.ErrExists) {
			t.Fatalf("finishFileRename = %v, want ErrExists", err)
		}
		if body, err := os.ReadFile(filepath.Join(root, "b")); err != nil || string(body) != "Y" {
			t.Errorf("the replacement destination = %q, %v, want Y (untouched)", body, err)
		}
		if body, err := os.ReadFile(filepath.Join(root, "a")); err != nil || string(body) != "X" {
			t.Errorf("the source = %q, %v, want X", body, err)
		}
	})

	t.Run("the source was replaced", func(t *testing.T) {
		// b holds the linked file X (the link we just made); a was replaced by Y.
		root, fsys := seed(t, map[string]string{"a": "Y", "b": "X"})
		linked, err := fsys.Stat("b")
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		err = finishFileRename(fsys, "a", "b", linked)
		if !errors.Is(err, ErrSourceReplaced) {
			t.Fatalf("finishFileRename = %v, want ErrSourceReplaced", err)
		}
		// Nothing is unlinked: the destination stays as the linked file (a name
		// left over), and the replacement at the old name stays too.
		if body, err := os.ReadFile(filepath.Join(root, "b")); err != nil || string(body) != "X" {
			t.Errorf("the destination = %q, %v, want X (left in place)", body, err)
		}
		if body, err := os.ReadFile(filepath.Join(root, "a")); err != nil || string(body) != "Y" {
			t.Errorf("the replacement source = %q, %v, want Y (untouched)", body, err)
		}
	})
}

// TestUploadDoesNotCommitWhenTheContextExpiresDuringRecheck: the deadline can
// fire while Sync or the recheck is running; the commit must not follow.
func TestUploadDoesNotCommitWhenTheContextExpiresDuringRecheck(t *testing.T) {
	root := t.TempDir()
	fsys := spaceAt(t, root)
	uid, gid := mine()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, err := Upload(ctx, fsys, ".", "doc.txt", strings.NewReader("payload"), UploadOptions{
		UID: uid, GID: gid, MaxBytes: 1 << 20,
		Recheck: func() error { cancel(); return nil },
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Upload after the context expired in Recheck = %v, want context.Canceled", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "doc.txt")); !os.IsNotExist(err) {
		t.Error("a file was committed after the context expired")
	}
	if left := stagingFiles(t, root); len(left) != 0 {
		t.Errorf("staging left behind: %v", left)
	}
}

func TestSweepSkipsUnservableStagingNames(t *testing.T) {
	root := t.TempDir()
	fsys := spaceAt(t, root)
	if err := fsys.Mkdir(vfs.TempDirName, 0o700); err != nil {
		t.Fatalf("mkdir staging: %v", err)
	}
	if err := os.Symlink("target", filepath.Join(root, vfs.TempDirName, "up-link")); err != nil {
		t.Fatalf("seed symlink: %v", err)
	}
	stale := filepath.Join(root, vfs.TempDirName, "up-stale")
	if err := os.WriteFile(stale, []byte("x"), 0o600); err != nil {
		t.Fatalf("seed stale: %v", err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	result, err := Sweep(context.Background(), fsys, time.Now(), SweepOptions{Retention: time.Hour, MaxEntries: 10})
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if result.Removed != 1 || result.Failed != 0 {
		t.Errorf("sweep result = %+v, want one removed and the symlink skipped, not failed", result)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Error("the stale staging file is still there")
	}
	if _, err := os.Lstat(filepath.Join(root, vfs.TempDirName, "up-link")); err != nil {
		t.Errorf("the symlink in staging was removed: %v", err)
	}
}
