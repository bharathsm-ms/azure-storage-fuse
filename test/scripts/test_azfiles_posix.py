# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

"""Run against two exclusive FileFuse mounts of the same disposable SMB test share."""

import concurrent.futures
import ctypes
import errno
import os
from pathlib import Path
import subprocess
import sys
import threading
import uuid


def expect(code, op, *args):
    try:
        op(*args)
    except OSError as exc:
        if exc.errno != code:
            raise
    else:
        raise AssertionError(f"{op.__name__} unexpectedly succeeded (expected {code})")


def allocate(fd, mode, start, length):
    call = ctypes.CDLL(None, use_errno=True).fallocate64
    call.argtypes = [ctypes.c_int, ctypes.c_int, ctypes.c_int64, ctypes.c_int64]
    if call(fd, mode, start, length):
        code = ctypes.get_errno()
        raise OSError(code, os.strerror(code))


def check(a, b):
    data = bytes(range(1, 252)) * 32
    with (a / "sparse").open("w+b", buffering=0) as f:
        assert f.write(data) == len(data)
        allocate(f.fileno(), 3, 777, 2000)
        assert os.fstat(f.fileno()).st_size == len(data)
        assert os.pread(f.fileno(), len(data), 0) == data[:777] + bytes(2000) + data[2777:]
        for offset, what, want in [(0, os.SEEK_DATA, 0), (0, os.SEEK_HOLE, 1024),
                                   (1031, os.SEEK_HOLE, 1031), (1031, os.SEEK_DATA, 2560),
                                   (2777, os.SEEK_HOLE, len(data))]:
            got = os.lseek(f.fileno(), offset, what)
            assert got == want, (offset, what, got, want)
        for what in (os.SEEK_DATA, os.SEEK_HOLE):
            expect(errno.ENXIO, os.lseek, f.fileno(), len(data), what)
        allocate(f.fileno(), 3, len(data)-13, 4096)
        assert os.pread(f.fileno(), 14, len(data)-14) == data[-14:-13] + bytes(13)
        allocate(f.fileno(), 3, len(data)+100, 50)
        assert os.fstat(f.fileno()).st_size == len(data)
        expect(errno.EOPNOTSUPP, allocate, f.fileno(), 0, 0, 512)
        os.truncate(a / "sparse", 1234)
        assert os.fstat(f.fileno()).st_size == 1234
        expect(errno.EBUSY, os.truncate, b / "sparse", 19)
        assert os.fstat(f.fileno()).st_size == 1234
    print("PASS: sparse seek, unaligned/EOF punch, size, adjacent bytes, local and foreign leases", flush=True)

    with (a / "copy-source").open("xb", buffering=0) as f:
        f.write(b"start")
        os.pwrite(f.fileno(), b"end", 1024 * 1024)
    subprocess.run(["cp", "--reflink=never", "--sparse=always", a / "copy-source", a / "copy-dest"], check=True)
    assert (b / "copy-dest").read_bytes() == (a / "copy-source").read_bytes()
    with (b / "copy-dest").open("rb") as f:
        assert os.lseek(f.fileno(), 65536, os.SEEK_HOLE) == 65536
    print("PASS: sparse-aware copy preserved data and the hole", flush=True)

    for who, renamer in [("local", a), ("remote", b)]:
        old, moved = f"{who}-old", f"{who}-new"
        (a / old).write_bytes(b"original")
        with (a / old).open("rb") as f:
            orig = os.fstat(f.fileno())
            (renamer / old).rename(renamer / moved)
            (renamer / old).write_bytes(b"replacement with distinct length")
            os.truncate(renamer / moved, 11)
            try:
                cur = os.fstat(f.fileno())
            except OSError as exc:
                if who != "remote" or exc.errno != errno.ESTALE:
                    raise
                print("External rename: path-only FUSE getattr returned ESTALE", flush=True)
            else:
                assert (cur.st_ino, cur.st_size) == (orig.st_ino, 11), (who, orig, cur)
            assert (a / moved).stat().st_ino == orig.st_ino
            # Use the independent mount to observe both namespace objects.
            listing = {e.name: e.inode() for e in os.scandir(b)}
            assert listing[old] == (b / old).stat().st_ino != orig.st_ino
            assert listing[moved] == orig.st_ino
        print(f"PASS: {who} rename/recreate, fstat identity and readdir inode", flush=True)

    for i in range(4):
        for excl in (False, True):
            name = f"create-{i}-{int(excl)}"
            barrier = threading.Barrier(2)

            def create(root):
                barrier.wait(timeout=10)
                try:
                    fd = os.open(root / name, os.O_CREAT | os.O_RDONLY | (os.O_EXCL if excl else 0), 0o644)
                except FileExistsError:
                    return None
                try:
                    return os.fstat(fd).st_ino
                finally:
                    os.close(fd)

            with concurrent.futures.ThreadPoolExecutor(2) as pool:
                results = list(pool.map(create, (a, b)))
            winner = (a / name).stat().st_ino
            assert results.count(winner) == (1 if excl else 2) and results.count(None) == int(excl), results
            (a / name).unlink()
    for i in range(4):
        name = f"exclusive-writers-{i}"
        start = threading.Barrier(2)
        finish = threading.Barrier(2)

        def race_writer(root):
            start.wait(timeout=10)
            fd = None
            try:
                try:
                    fd = os.open(root / name, os.O_CREAT | os.O_EXCL | os.O_RDWR, 0o600)
                    result = 0
                except OSError as exc:
                    result = exc.errno
                finish.wait(timeout=15)
                return result
            finally:
                if fd is not None:
                    os.close(fd)

        with concurrent.futures.ThreadPoolExecutor(2) as pool:
            results = list(pool.map(race_writer, (a, b)))
        assert sorted(results) == [0, errno.EEXIST], results
        (a/name).unlink()
    print("PASS: racing non-exclusive and exclusive creates across two mounts", flush=True)


if __name__ == "__main__":
    a, b = map(Path, sys.argv[1:])
    if not a.is_mount() or not b.is_mount() or a.resolve() == b.resolve():
        raise SystemExit("Supply two distinct exclusive mount points for the same test share")
    name = "filefuse-posix-" + uuid.uuid4().hex
    a, b = a/name, b/name
    a.mkdir()
    try:
        assert b.is_dir()
        check(a, b)
    finally:
        names = ["sparse", "copy-source", "copy-dest", "local-old", "local-new", "remote-old", "remote-new"]
        for i in range(4):
            names.extend((f"create-{i}-0", f"create-{i}-1", f"exclusive-writers-{i}"))
        for entry in names:
            (a / entry).unlink(missing_ok=True)
        a.rmdir()
