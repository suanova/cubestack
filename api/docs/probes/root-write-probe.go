//go:build ignore

// Probe the exact primitives the data-space write path will use, on the real
// CephFS, through the Go API rather than through raw syscalls: os.Root and its
// write methods, the fd-level chown/chmod, flock, and the link+unlink commit.
//
// Build:  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o dsprobe root-write-probe.go
// Run:    sudo ./dsprobe <path-inside-a-cephfs-mount>
//
// The build names this file rather than the directory: //go:build ignore keeps
// the probe out of the package's own build (and its lint), so `go build .` here
// would produce a binary without it.
package main

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

var (
	passed, failed int
)

func check(label string, ok bool, detail string) {
	if ok {
		passed++
		fmt.Printf("  OK    %s\n", label)
		return
	}
	failed++
	fmt.Printf("  FAIL  %s\n            %s\n", label, detail)
}

func errIs(err error, want syscall.Errno) bool {
	return errors.Is(err, want)
}

// cephRootOrExit refuses to measure anything but the CephFS the file service
// reads: an empty or mistyped argument would otherwise measure whatever
// filesystem the current directory is on, and still print a full pass count.
func cephRootOrExit(path string) string {
	if path == "" {
		fmt.Fprintln(os.Stderr, "refusing to run: no directory given")
		os.Exit(2)
	}
	// Resolve symlinks before Abs: Abs cleans ".." first, which would resolve
	// link/.. lexically instead of through the link's target.
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "refusing to run: %q is not a path (%v)\n", path, err)
		os.Exit(2)
	}
	real, err := filepath.Abs(resolved)
	if err != nil {
		fmt.Fprintf(os.Stderr, "refusing to run: %q cannot be resolved (%v)\n", path, err)
		os.Exit(2)
	}
	if info, err := os.Stat(real); err != nil || !info.IsDir() {
		fmt.Fprintf(os.Stderr, "refusing to run: %s is not a directory\n", real)
		os.Exit(2)
	}
	mounts, err := os.ReadFile("/proc/mounts")
	if err != nil {
		fmt.Fprintf(os.Stderr, "refusing to run: cannot read /proc/mounts: %v\n", err)
		os.Exit(2)
	}
	point, fstype := "", ""
	for _, line := range strings.Split(string(mounts), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		// /proc/mounts escapes space, tab, newline and backslash as \ooo.
		mountpoint := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(fields[1])
		if real != mountpoint && !strings.HasPrefix(real, strings.TrimSuffix(mountpoint, "/")+"/") {
			continue
		}
		if len(mountpoint) > len(point) {
			point, fstype = mountpoint, fields[2]
		}
	}
	if fstype != "ceph" {
		fmt.Fprintf(os.Stderr, "refusing to run: %s is on %q (%s), not CephFS\n", real, fstype, point)
		os.Exit(2)
	}
	return real
}

func main() {
	os.Exit(run())
}

// run owns the probe so the cleanup happens: os.Exit skips deferred calls, and
// the directory this creates is on a tenant's space.
func run() int {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: root-write-probe <dir-on-cephfs>")
		return 2
	}
	dir := cephRootOrExit(os.Args[1])
	root, err := os.OpenRoot(dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open root %s: %v\n", dir, err)
		return 1
	}
	defer root.Close()

	name := fmt.Sprintf("zj-goprobe-%d-%d", time.Now().UnixNano(), os.Getpid())
	if err := root.Mkdir(name, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "mkdir probe dir: %v\n", err)
		return 1
	}
	defer func() { _ = root.RemoveAll(name) }()
	fmt.Printf("probe root: %s/%s\n", dir, name)

	tmpDir := path.Join(name, ".cubestack-tmp")
	target := path.Join(name, "notes.txt")

	// 1. the temp dir and the exclusive temp file
	check("Root.Mkdir(.cubestack-tmp, 0700)", root.Mkdir(tmpDir, 0o700) == nil, "")
	tmp := path.Join(tmpDir, "up-1")
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	check("Root.OpenFile(tmp, O_CREATE|O_EXCL|O_WRONLY, 0600)", err == nil, fmt.Sprint(err))
	if err != nil {
		// Nothing left to probe, and the exit status has to say so.
		return 1
	}

	// 2. flock on the temp file (design §8.1): exclusive, and a second open cannot take it
	check("flock(LOCK_EX|LOCK_NB) on the temp fd", syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil, "")
	second, err2 := root.OpenFile(tmp, os.O_WRONLY, 0)
	if err2 == nil {
		err3 := syscall.Flock(int(second.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		check("a second open cannot take LOCK_EX|LOCK_NB (EWOULDBLOCK)", errIs(err3, syscall.EWOULDBLOCK), fmt.Sprint(err3))
		_ = second.Close()
	} else {
		check("a second open of the temp file", false, fmt.Sprint(err2))
	}

	// 3. write, sync, and the fd-level owner/mode (no path is touched, so no symlink race)
	payload := []byte("hello from the write-path probe\n")
	_, werr := f.Write(payload)
	check("write into the temp fd", werr == nil, fmt.Sprint(werr))
	check("fd.Sync()", f.Sync() == nil, "")
	check("fd.Chown(1000, 1000) — the container type's owner", f.Chown(1000, 1000) == nil, "")
	check("fd.Chmod(0644)", f.Chmod(0o644) == nil, "")

	// 4. the commit: link is atomic and refuses an existing target
	tempInfo, tempErr := root.Lstat(tmp)
	err = root.Link(tmp, target)
	check("Root.Link(tmp, target) — the commit", err == nil, fmt.Sprint(err))
	if st, err := root.Lstat(target); err == nil {
		sys := st.Sys().(*syscall.Stat_t)
		check("the committed file carries the temp file's inode", tempErr == nil && os.SameFile(tempInfo, st), "")
		check("its owner is 1000:1000", sys.Uid == 1000 && sys.Gid == 1000, fmt.Sprintf("uid=%d gid=%d", sys.Uid, sys.Gid))
		check("its mode is 0644", st.Mode().Perm() == 0o644, st.Mode().Perm().String())
	} else {
		check("Lstat the committed file", false, fmt.Sprint(err))
	}
	_ = f.Close()
	check("Root.Remove(tmp) after the link (commit completes)", root.Remove(tmp) == nil, "")
	if st, err := root.Lstat(target); err == nil {
		check("the committed file now has a link count of 1", st.Sys().(*syscall.Stat_t).Nlink == 1, "")
	} else {
		check("the committed file now has a link count of 1", false, fmt.Sprint(err))
	}
	if b, err := root.ReadFile(target); err == nil {
		check("its content is the payload", string(b) == string(payload), string(b))
	} else {
		check("its content is the payload", false, fmt.Sprint(err))
	}

	// 5. the same commit against a name that already exists: refused, target untouched
	tmp2 := path.Join(tmpDir, "up-2")
	f2, err := root.OpenFile(tmp2, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		_, _ = f2.Write([]byte("second"))
		_ = f2.Sync()
		lerr := root.Link(tmp2, target)
		check("Root.Link onto an EXISTING target is refused (EEXIST)", errIs(lerr, syscall.EEXIST), fmt.Sprint(lerr))
		_ = f2.Close()
		if b, _ := root.ReadFile(target); string(b) == string(payload) {
			check("  the existing file is untouched", true, "")
		} else {
			check("  the existing file is untouched", false, string(b))
		}
		check("  the refused temp file is left for the sweep", root.Remove(tmp2) == nil, "")
	} else {
		check("open the second temp file", false, fmt.Sprint(err))
	}

	// 6. directories: mkdir is atomic, and the delete rules the API needs
	sub := path.Join(name, "sub")
	check("Root.Mkdir(sub, 0755)", root.Mkdir(sub, 0o755) == nil, "")
	check("Root.Mkdir on an existing dir is refused (EEXIST)", errIs(root.Mkdir(sub, 0o755), syscall.EEXIST), "")
	check("Root.Remove on an EMPTY dir", root.Remove(sub) == nil, "")
	check("Root.Mkdir(sub) again for the non-empty case", root.Mkdir(sub, 0o755) == nil, "")
	if wf, err := root.OpenFile(path.Join(sub, "inner"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644); err == nil {
		_ = wf.Close()
		check("Root.Remove on a NON-EMPTY dir is refused (ENOTEMPTY)", errIs(root.Remove(sub), syscall.ENOTEMPTY), "")
	} else {
		check("Root.Remove on a NON-EMPTY dir is refused (ENOTEMPTY)", false, fmt.Sprint(err))
	}

	// 7. rename: what the API can promise
	moved := path.Join(name, "moved.txt")
	check("Root.Rename(target, moved) — a free target", root.Rename(target, moved) == nil, "")
	src := path.Join(name, "src.txt")
	if wf, err := root.OpenFile(src, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644); err == nil {
		_, _ = wf.Write([]byte("third"))
		_ = wf.Close()
		rerr := root.Rename(src, moved)
		fmt.Printf("  info  Root.Rename onto an EXISTING target = %v (rename(2) overwrites: this is why a rename onto an existing name needs a check)\n", rerr)
	} else {
		check("open the rename source file", false, fmt.Sprint(err))
	}

	// 8. root confinement still holds for the write path
	check("Root.Mkdir is confined (../outside refused)", root.Mkdir("../zj-goprobe-escape", 0o755) != nil, "")

	fmt.Printf("\nRESULT: %d passed, %d failed\n", passed, failed)
	if failed > 0 {
		return 1
	}
	return 0
}
