"""Measure the link()+unlink() commit on the same CephFS mount.

renameat2(RENAME_NOREPLACE) turned out to be EINVAL for any real rename on this
client (see the sibling probe), so the atomic no-overwrite commit the design
demands has to come from somewhere else. `link(2)` is the candidate: POSIX
requires it to fail with EEXIST when the target exists, and it is atomic.

A commit becomes: write the temp file, fsync, chown/chmod on the fd, then
link(temp, target) — which either wins outright or loses with EEXIST — and
finally unlink(temp). This probe answers, on this filesystem:

  1. does link() work at all for a regular file,
  2. does it refuse an existing target with EEXIST (the property that matters),
  3. does the committed file carry the temp file's inode (it is the same file,
     not a copy) and a link count back to 1 after the unlink,
  4. what link() does when either side is a directory.
"""
import errno
import os
import shutil
import sys
import tempfile

results = []


def check(label, expect, got):
    ok = got == expect
    results.append(ok)
    print(f"  {'OK  ' if ok else 'FAIL'}  {label}\n          expect={expect}  got={got}")


def code(fn):
    try:
        fn()
        return "ok"
    except OSError as e:
        return errno.errorcode.get(e.errno, str(e.errno))


def ceph_root_or_die(path):
    """Refuse to measure anything but the CephFS the file service reads.

    Without this an empty or mistyped argument measures the current directory on
    whatever filesystem that is, and still prints a full pass count — evidence
    about the wrong thing, which is worse than no evidence.
    """
    if not path:
        sys.exit("refusing to run: no mount path given (see README.md)")
    real = os.path.realpath(path)
    if not os.path.isdir(real):
        sys.exit(f"refusing to run: {path} is not a directory")
    best = None
    with open("/proc/mounts") as mounts:
        for line in mounts:
            device, mountpoint, fstype = line.split()[:3]
            # /proc/mounts escapes space, tab, newline and backslash as \ooo.
            mountpoint = (
                mountpoint.replace("\\040", " ")
                .replace("\\011", "\t")
                .replace("\\012", "\n")
                .replace("\\134", "\\")
            )
            if (real == mountpoint or real.startswith(mountpoint.rstrip("/") + "/")) and (
                best is None or len(mountpoint) > len(best[0])
            ):
                best = (mountpoint, fstype)
    if best is None:
        sys.exit(f"refusing to run: {path} is not under a mount point")
    if best[1] != "ceph":
        sys.exit(f"refusing to run: {path} is on {best[1]} ({best[0]}), not CephFS")
    return real


if len(sys.argv) < 2:
    sys.exit("usage: link-probe.py <path-inside-a-cephfs-mount>")
root = ceph_root_or_die(sys.argv[1])
print(f"CephFS probe root: {root}")
# mkdtemp, not a timestamped name: two runs in the same second would otherwise
# collide on one directory and clean up each other's files.
d = tempfile.mkdtemp(dir=root, prefix="zj-link-probe-")
os.makedirs(os.path.join(d, ".tmp"))


def p(*parts):
    return os.path.join(d, *parts)


def write(name, data):
    with open(name, "wb") as f:
        f.write(data)
    return name


try:
    # 1 + 2 + 3: the commit itself, once with a free target and once against one that exists
    tmp1 = write(p(".tmp", "up-1"), b"payload one")
    ino_tmp = os.lstat(tmp1).st_ino
    check("link(temp, free target)", "ok", code(lambda: os.link(tmp1, p("doc.txt"))))
    check("  the target is the temp file's inode", ino_tmp, os.lstat(p("doc.txt")).st_ino)
    check("  its content is what was written", "payload one", open(p("doc.txt")).read())
    check("unlink(temp) after the link (commit completes)", "ok", code(lambda: os.unlink(tmp1)))
    check("  the committed file has a link count of 1", 1, os.lstat(p("doc.txt")).st_nlink)

    tmp2 = write(p(".tmp", "up-2"), b"payload two")
    check("link(temp, an EXISTING target)", "EEXIST", code(lambda: os.link(tmp2, p("doc.txt"))))
    check("  the existing file is untouched", "payload one", open(p("doc.txt")).read())
    check("  the refused temp file is still there to be swept", "yes", "yes" if os.path.exists(tmp2) else "no")

    # 4: directories on either side
    os.makedirs(p("adir"))
    check("link() a directory source", "EPERM", code(lambda: os.link(p("adir"), p("aliased"))))
    tmp3 = write(p(".tmp", "up-3"), b"payload three")
    check("link() onto an existing DIRECTORY target", "EEXIST", code(lambda: os.link(tmp3, p("adir"))))

    # the sequence the sweep does: a stale temp with no committed twin
    stale = write(p(".tmp", "stale"), b"junk")
    check("unlink a stale temp (the sweep's action)", "ok", code(lambda: os.unlink(stale)))

    # crossing directories inside the same filesystem is what the commit does
    # (the temp dir and the target dir are both inside the space)
    os.makedirs(p("sub"))
    tmp4 = write(p(".tmp", "up-4"), b"payload four")
    check("link() across two directories of the same fs", "ok", code(lambda: os.link(tmp4, p("sub", "nested.txt"))))

    print()
    print(f"RESULT: {sum(results)}/{len(results)} checks passed")
finally:
    shutil.rmtree(d, ignore_errors=True)
    print(f"cleaned up {d}")

if not all(results):
    sys.exit(1)
