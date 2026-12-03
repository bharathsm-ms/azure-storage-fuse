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


def check(exclusive, shared_a, shared_b):
    for root in (exclusive, shared_a, shared_b):
        if not root.is_mount():
            raise ValueError(f"{root} is not a mount point")
    if len({root.resolve() for root in (exclusive, shared_a, shared_b)}) != 3:
        raise ValueError("use three distinct mount points")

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
    finally:
        first.unlink(missing_ok=True)
        directory.rmdir()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for mode in ("exclusive", "shared_a", "shared_b"):
        parser.add_argument(mode, type=Path)
    args = parser.parse_args()
    check(args.exclusive, args.shared_a, args.shared_b)
    print("PASS: writer lease, lock rejection and disjoint writes across independent mounts")
