#!/usr/bin/env python3
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

"""Check three azfiles mounts of the same share without reading an account key."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import errno
import fcntl
import os
from pathlib import Path
import tempfile
import threading


def must_fail(expected, operation):
    try:
        operation()
    except OSError as error:
        if error.errno == expected:
            return
        raise
    raise AssertionError(f"expected {errno.errorcode[expected]}, but request succeeded")


def check(exclusive, shared_a, shared_b, guarded=None):
    mounts = [exclusive, shared_a, shared_b]
    if guarded is not None:
        mounts.append(guarded)
    for root in mounts:
        if not root.is_mount():
            raise ValueError(f"{root} is not a mount point")
    if len({root.resolve() for root in mounts}) != len(mounts):
        raise ValueError("use distinct mount points")

    directory = Path(tempfile.mkdtemp(prefix="azfiles-writers-", dir=exclusive))
    name = Path(directory.name) / "data"
    first = exclusive / name
    try:
        with first.open("xb", buffering=0) as writer:
            if writer.write(b"abcdefgh") != 8:
                raise AssertionError("short initial write")
            with (shared_a / name).open("r+b", buffering=0) as contender:
                must_fail(errno.EBUSY, lambda: os.pwrite(contender.fileno(), b"X", 0))
            must_fail(errno.EOPNOTSUPP, lambda: fcntl.lockf(writer, fcntl.LOCK_EX | fcntl.LOCK_NB))
            must_fail(errno.EOPNOTSUPP, lambda: fcntl.flock(writer, fcntl.LOCK_EX | fcntl.LOCK_NB))

        ready = threading.Barrier(2)

        def update(root, offset, data):
            with (root / name).open("r+b", buffering=0) as writer:
                ready.wait(timeout=15)
                if os.pwrite(writer.fileno(), data, offset) != len(data):
                    raise AssertionError("short range write")
                os.fsync(writer.fileno())

        with ThreadPoolExecutor(2) as pool:
            left = pool.submit(update, shared_a, 0, b"LEFT")
            right = pool.submit(update, shared_b, 4, b"1234")
            left.result()
            right.result()

        for root in (exclusive, shared_a, shared_b):
            if (root / name).read_bytes() != b"LEFT1234":
                raise AssertionError(f"unexpected final bytes through {root}")

        if guarded is not None:
            with (guarded / name).open("r+b", buffering=0) as writer:
                if os.pwrite(writer.fileno(), b"G", 0) != 1:
                    raise AssertionError("short guarded write")
                first.rename(directory / "moved")
                with first.open("xb", buffering=0) as replacement:
                    replacement.write(b"sentinel")
                for offset in (0, 100):
                    must_fail(errno.ESTALE, lambda: os.pwrite(writer.fileno(), b"X", offset))
                if first.read_bytes() != b"sentinel" or (directory / "moved").read_bytes() != b"GEFT1234":
                    raise AssertionError("stale descriptor changed data or size")
            print("PASS: stale guarded descriptor cannot overwrite or extend its replacement")
    finally:
        first.unlink(missing_ok=True)
        (directory / "moved").unlink(missing_ok=True)
        directory.rmdir()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for mode in ("exclusive", "shared_a", "shared_b"):
        parser.add_argument(mode, type=Path)
    parser.add_argument("--lease-per-write", type=Path, help="also test replacement through this mount")
    args = parser.parse_args()
    check(args.exclusive, args.shared_a, args.shared_b, args.lease_per_write)
    print("PASS: writer lease, lock rejection and disjoint writes across independent mounts")
