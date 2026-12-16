"""Measure renameat2(RENAME_NOREPLACE) on the CephFS the file service sees.

The design (§8, revision 261) requires this to be measured rather than assumed:
"上传采用空间内唯一临时文件和禁止覆盖的原子提交，须实测文件系统支持".
A filesystem that rejects the flag (EINVAL/ENOSYS) forces a different commit
strategy, so the outcome decides the implementation.

Run as root on a node, against a path inside a CephFS mount.
"""
import ctypes
import errno
import os
import shutil
import sys
import tempfile

libc = ctypes.CDLL("libc.so.6", use_errno=True)

if os.uname().machine not in ("x86_64", "amd64"):
    sys.exit(f"refusing to run: unsupported architecture for SYS_renameat2: {os.uname().machine}")
SYS_renameat2 = 316  # x86_64 only; guarded above
AT_FDCWD = -100
RENAME_NOREPLACE = 1
RENAME_EXCHANGE = 2


def renameat2(old, new, flags):
    rc = libc.syscall(
        SYS_renameat2,
        ctypes.c_int(AT_FDCWD),
        old.encode(),
        ctypes.c_int(AT_FDCWD),
        new.encode(),
        ctypes.c_uint(flags),
    )
    if rc == 0:
        return "ok"
    return errno.errorcode.get(ctypes.get_errno(), str(ctypes.get_errno()))


def plain_rename(old, new):
    try:
        os.rename(old, new)
        return "ok"
    except OSError as e:
        return errno.errorcode.get(e.errno, str(e.errno))


results = []


def check(label, expect, got):
    ok = got == expect
    results.append(ok)
    print(f"  {'OK  ' if ok else 'FAIL'}  {label}\n          expect={expect}  got={got}")


def ceph_root_or_die(path):
    """Refuse to measure anything but the CephFS the file service reads.

    Without this an empty or mistyped argument measures the current directory on
    whatever filesystem that is, and still prints a pass count — evidence about
    the wrong thing, which is worse than no evidence.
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
    sys.exit("usage: renameat2-probe.py <path-inside-a-cephfs-mount>")
root = ceph_root_or_die(sys.argv[1])
print(f"CephFS probe root: {root}")
# mkdtemp, not a timestamped name: two runs in the same second would otherwise
# share one directory, interfere with each other's files, and delete them.
d = tempfile.mkdtemp(dir=root, prefix="zj-renameat2-probe-")


def p(*parts):
    return os.path.join(d, *parts)


def write(name, data=b"x"):
    with open(p(name), "wb") as f:
        f.write(data)


try:
    # 0. the syscall number/signature itself is right: flags=0 must behave like rename(2)
    write("plain-src")
    check("renameat2(flags=0) onto a free name", "ok", renameat2(p("plain-src"), p("plain-dst"), 0))

    # 1. the control: a plain rename DOES overwrite, so case 2 is not trivially true
    write("over-src", b"new")
    write("over-dst", b"old")
    check("os.rename onto an existing file (control: overwrites)", "ok", plain_rename(p("over-src"), p("over-dst")))
    with open(p("over-dst"), "rb") as f:
        check("  ...and the target now holds the source bytes", "new", f.read().decode())

    # 2. the property the commit relies on: NOREPLACE refuses an existing target
    write("np-src")
    write("np-dst")
    check("renameat2(NOREPLACE) onto an existing FILE", "EEXIST", renameat2(p("np-src"), p("np-dst"), RENAME_NOREPLACE))
    check("  ...and both files are still there", "yes", "yes" if os.path.exists(p("np-src")) and os.path.exists(p("np-dst")) else "no")

    # 3. NOREPLACE onto a free name still works (the commit path itself)
    check("renameat2(NOREPLACE) onto a FREE name", "ok", renameat2(p("np-src"), p("np-free"), RENAME_NOREPLACE))
    check("  ...and the file moved", "yes", "yes" if os.path.exists(p("np-free")) and not os.path.exists(p("np-src")) else "no")

    # 4. directories: an existing (even empty) target directory must be refused
    os.makedirs(p("dir-src"), exist_ok=True)
    os.makedirs(p("dir-dst"), exist_ok=True)
    check("renameat2(NOREPLACE) onto an existing empty DIR", "EEXIST", renameat2(p("dir-src"), p("dir-dst"), RENAME_NOREPLACE))

    os.makedirs(p("dir-full/inner"), exist_ok=True)
    write("dir-full/inner/f")
    check("renameat2(NOREPLACE) onto an existing NON-EMPTY DIR", "EEXIST", renameat2(p("dir-src"), p("dir-full"), RENAME_NOREPLACE))

    # 5. a missing source is still ENOENT, not a flag error
    check("renameat2(NOREPLACE) with a missing source", "ENOENT", renameat2(p("gone"), p("anywhere"), RENAME_NOREPLACE))

    # 6. does the client implement rename2 at all? EXCHANGE answers that
    write("ex-a", b"A")
    write("ex-b", b"B")
    exchange = renameat2(p("ex-a"), p("ex-b"), RENAME_EXCHANGE)
    print(f"  info  renameat2(RENAME_EXCHANGE) = {exchange}  (EINVAL here means the client only has .rename, which is fine)")

    # 7. the commit shape the upload will use: temp file in a hidden dir, then NOREPLACE into place
    os.makedirs(p(".tmp"), exist_ok=True)
    write(".tmp/tmp-abc", b"payload")
    check("commit a temp file into a free name", "ok", renameat2(p(".tmp/tmp-abc"), p("committed"), RENAME_NOREPLACE))
    # The next check is about an existing target, so make sure one exists: when
    # the commit above answered EINVAL it created nothing, and the check would
    # silently measure a free target while its label says otherwise.
    if not os.path.exists(p("committed")):
        write("committed", b"payload")
    write(".tmp/tmp-def", b"payload")
    check("commit onto a name that appeared meanwhile", "EEXIST", renameat2(p(".tmp/tmp-def"), p("committed"), RENAME_NOREPLACE))

    print()
    print(f"RESULT: {sum(results)}/{len(results)} checks passed")
finally:
    shutil.rmtree(d, ignore_errors=True)
    print(f"cleaned up {d}")

if not all(results):
    sys.exit(1)
