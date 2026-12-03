#!/usr/bin/env python3
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

"""Probe Linux filesystem semantics in fresh directories. Exit 1 for gaps, 2 for probe errors."""

import argparse
import ctypes
import errno
import fcntl
import mmap
import multiprocessing
import os
from pathlib import Path
import secrets
import stat
import sys
import tempfile


def check(condition, message):
    if not condition:
        raise AssertionError(message)


def positioned_io(a, b):
    with a.open("x+b", buffering=0) as f:
        f.write(b"01234567")
        check(os.pwrite(f.fileno(), b"AB", 2) == 2, "short pwrite")
        os.fsync(f.fileno())
        check(os.pread(f.fileno(), 4, 1) == b"1AB4", "pread returned wrong bytes")
    check(b.read_bytes() == b"01AB4567", "peer did not see fsynced data")


def safe_name_reuse(a, b):
    a.write_bytes(b"original")
    moved = b.with_suffix(".moved")
    with a.open("r+b", buffering=0) as f:
        b.rename(moved)
        b.write_bytes(b"sentinel")
        outcomes = []
        for offset in (0, 12):
            try:
                check(os.pwrite(f.fileno(), b"X", offset) == 1, "short stale write")
                outcomes.append("followed inode")
            except OSError as exc:
                if exc.errno != errno.ESTALE:
                    raise
                outcomes.append("ESTALE")
            check(b.read_bytes() == b"sentinel", "replacement changed")
        check(outcomes[0] == outcomes[1], f"inconsistent results: {outcomes}")
        want = b"original" if outcomes[0] == "ESTALE" else b"Xriginal" + bytes(4) + b"X"
        check(moved.read_bytes() == want, "original changed unexpectedly")
    return outcomes[0] + "; replacement bytes and size unchanged"


def open_unlink(a, b):
    a.write_bytes(b"old")
    with a.open("r+b", buffering=0) as f:
        b.unlink()
        check(not b.exists(), "unlinked name still visible")
        check(os.pread(f.fileno(), 3, 0) == b"old", "lost open file contents")
        check(os.pwrite(f.fileno(), b"X", 0) == 1, "short write after unlink")
        check(os.pread(f.fileno(), 3, 0) == b"Xld", "write did not reach open inode")


def append(a, b):
    a.write_bytes(b"before")
    with a.open("ab", buffering=0) as f:
        f.seek(0)
        f.write(b"+after")
    check(b.read_bytes() == b"before+after", "write did not append")


def locks(a, b, record):
    lock = fcntl.lockf if record else fcntl.flock
    with a.open("x+b", buffering=0) as f:
        lock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
        # A distinct process and open description; contention must be on lock, not on open.
        pid = os.fork()
        if pid == 0:
            try:
                f.close()
                with b.open("r+b", buffering=0) as contender:
                    try:
                        lock(contender, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    except OSError as exc:
                        os._exit(0 if exc.errno in (errno.EAGAIN, errno.EACCES) else 2)
            finally:
                os._exit(1)
        _, status = os.waitpid(pid, 0)
        check(os.waitstatus_to_exitcode(status) == 0, "peer lock did not report contention")
        lock(f, fcntl.LOCK_UN)


def allocated_blocks(a, b):
    size = 128 * 1024
    dense = a.with_suffix(".dense")
    dense.write_bytes(b"D" * size)
    with a.open("xb", buffering=0) as f:
        f.seek(size - 1)
        f.write(b"S")
    sparse, full = b.stat(), b.with_suffix(".dense").stat()
    check(sparse.st_size == full.st_size == size, "unexpected file size")
    detail = f"st_blocks sparse={sparse.st_blocks}, dense={full.st_blocks} (same {size} bytes)"
    check(0 < sparse.st_blocks < full.st_blocks, detail)
    return detail


def hard_link(a, b):
    a.write_bytes(b"A")
    alias = b.with_suffix(".alias")
    os.link(b, alias)
    check(b.stat().st_nlink == 2 and b.stat().st_ino == alias.stat().st_ino, "not one inode")
    alias.write_bytes(b"B")
    check(a.read_bytes() == b"B", "linked names have different contents")


def symbolic_link(a, b):
    a.write_bytes(b"A")
    alias = b.with_suffix(".link")
    alias.symlink_to(a.name)
    view = a.with_suffix(".link")
    check(view.is_symlink() and os.readlink(view) == a.name and view.read_bytes() == b"A",
          "link type, target, or followed contents incorrect")


def user_xattr(a, b):
    a.touch()
    key = "user.filefuse_probe"
    os.setxattr(a, key, b"\x00\xff")
    check(os.getxattr(b, key) == b"\x00\xff", "peer did not see binary xattr")
    os.removexattr(b, key)
    check(key not in os.listxattr(a), "removed xattr still present")


def fifo(a, b):
    os.mkfifo(a, 0o600)
    check(stat.S_ISFIFO(b.lstat().st_mode), "peer did not see FIFO type")


def shared_mmap(a, b):
    a.write_bytes(bytes(mmap.PAGESIZE))
    with a.open("r+b") as f, mmap.mmap(f.fileno(), mmap.PAGESIZE, access=mmap.ACCESS_WRITE) as m:
        m[7:10] = b"map"
        m.flush()
    check(b.read_bytes()[7:10] == b"map", "peer did not see flushed mapped bytes")


def distinct_times(a, b):
    a.touch()
    times = (1700000000123456700, 1700000001987654300)
    os.utime(a, ns=times)
    st = b.stat()
    check((st.st_atime_ns, st.st_mtime_ns) == times, "times not independent or lost precision")


def chmod(a, b):
    a.touch()
    a.chmod(0o600)
    check(stat.S_IMODE(b.stat().st_mode) == 0o600, "0600 did not persist")
    a.chmod(0o640)
    check(stat.S_IMODE(b.stat().st_mode) == 0o640, "0640 did not persist")


def case_sensitive(a, b):
    a.write_bytes(b"A")
    upper = b.with_name(b.name.upper())
    with upper.open("xb") as f:
        f.write(b"B")
    check(b.read_bytes() == b"A" and upper.read_bytes() == b"B", "names alias")


def rename_exchange(a, b):
    other = a.with_suffix(".other")
    a.write_bytes(b"A")
    other.write_bytes(b"B")
    rename = ctypes.CDLL(None, use_errno=True).renameat2
    rename.argtypes = [ctypes.c_int, ctypes.c_char_p, ctypes.c_int, ctypes.c_char_p, ctypes.c_uint]
    if rename(-100, os.fsencode(a), -100, os.fsencode(other), 2):  # AT_FDCWD, RENAME_EXCHANGE
        code = ctypes.get_errno()
        raise OSError(code, os.strerror(code))
    check(b.read_bytes() == b"B" and b.with_suffix(".other").read_bytes() == b"A", "not exchanged")


def run_case(name, probe, a, b):
    try:
        detail = probe(a, b)
    except (OSError, AssertionError) as exc:
        code = errno.errorcode.get(exc.errno, str(exc.errno)) if isinstance(exc, OSError) else "SEMANTICS"
        if isinstance(exc, OSError) and exc.errno not in (
                errno.EOPNOTSUPP, errno.ENOSYS, errno.ENODEV, errno.ENOENT, errno.EEXIST,
                errno.ESTALE, errno.EACCES, errno.EPERM, errno.EBUSY, errno.EINVAL):
            print(f"ERR  {name}: {code}: {exc}", flush=True)
            sys.exit(2)
        print(f"NO   {name}: {code}: {exc}", flush=True)
        sys.exit(3)
    print(f"PASS {name}" + (f": {detail}" if detail else ""), flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mount", type=Path, help="authorized writable test directory or mount")
    parser.add_argument("--peer", type=Path, help="independent mount of the SAME directory/share")
    args = parser.parse_args()
    peer = args.peer or args.mount
    cases = {
        "positioned_io_fsync": positioned_io, "safe_name_reuse": safe_name_reuse,
        "open_unlink": open_unlink, "append": append,
        "flock": lambda a, b: locks(a, b, False), "fcntl_lock": lambda a, b: locks(a, b, True),
        "allocated_blocks": allocated_blocks, "hard_link": hard_link, "symlink": symbolic_link,
        "user_xattr": user_xattr, "fifo": fifo, "shared_mmap": shared_mmap,
        "distinct_atime_mtime": distinct_times, "chmod": chmod, "case_sensitive": case_sensitive,
        "rename_exchange": rename_exchange,
    }
    no = errors = 0
    with tempfile.TemporaryDirectory(prefix="filefuse-linux-", dir=args.mount) as tmp:
        a = Path(tmp)
        b = peer / a.name
        token = secrets.token_bytes(16)
        (a / "same-share").write_bytes(token)
        check((b / "same-share").read_bytes() == token, "--peer must see the same directory")
        for name, probe in cases.items():
            # Isolate signals (notably SIGBUS from mmap) and bound each probe.
            proc = multiprocessing.get_context("fork").Process(
                target=run_case, args=(name, probe, a / name, b / name))
            proc.start()
            proc.join(45)
            if proc.is_alive():
                proc.kill()
                proc.join()
                print(f"ERR  {name}: timeout", flush=True)
                errors += 1
            elif proc.exitcode == 3:
                no += 1
            elif proc.exitcode != 0:
                print(f"ERR  {name}: child exit {proc.exitcode}", flush=True)
                errors += 1
    print(f"SUMMARY {len(cases) - no - errors} passed, {no} unavailable/semantics differ, {errors} errors")
    return 2 if errors else int(bool(no))


if __name__ == "__main__":
    sys.exit(main())
