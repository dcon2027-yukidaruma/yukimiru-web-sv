#!/usr/bin/python3 -I
"""Forced command for storing encrypted archives only. No shell or data export."""

import fcntl
import hashlib
import os
import re
import sys
import tempfile
from datetime import datetime, timezone
from pathlib import Path

STAMP = "%Y%m%dT%H%M%SZ.sqlite3.age"
ARCHIVE = r"\d{8}T\d{6}Z\.sqlite3\.age"
MAX_SIZE = 512 << 20
ROOT = Path("/var/lib/yukimiru-r2-copy")


def digest(path):
    h = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def receive(root, command, stream, now):
    parsed = re.fullmatch(rf"(store|check) ({ARCHIVE}) ([a-f0-9]{{64}})", command)
    if not parsed:
        raise ValueError("invalid request")
    op, name, expected = parsed.groups()
    target = root / name
    with (root / ".lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        if op == "store":
            stamp = datetime.strptime(name, STAMP).replace(tzinfo=timezone.utc)
            if not -60 <= (now - stamp).total_seconds() <= 3600:
                raise ValueError("outside upload window")
            with tempfile.TemporaryDirectory(dir=root) as temp:
                pending = Path(temp) / "pending"
                with pending.open("xb") as dest:
                    if stream.readline(32) != b"age-encryption.org/v1\n":
                        raise ValueError("not an age archive")
                    dest.write(b"age-encryption.org/v1\n")
                    while chunk := stream.read(1 << 20):
                        if dest.tell() + len(chunk) > MAX_SIZE:
                            raise ValueError("too large")
                        dest.write(chunk)
                    dest.flush()
                    os.fsync(dest.fileno())
                if digest(pending) != expected:
                    raise ValueError("incomplete upload")
                if not target.exists():
                    os.link(pending, target)
        if digest(target) != expected:
            raise ValueError("copy mismatch")
        if op == "store":
            history = sorted(p for p in root.iterdir() if re.fullmatch(ARCHIVE, p.name))
            for old in history[:-7]:
                old.unlink()
        return expected


if __name__ == "__main__":
    os.umask(0o077)
    print(
        receive(
            ROOT,
            os.environ.get("SSH_ORIGINAL_COMMAND", ""),
            sys.stdin.buffer,
            datetime.now(timezone.utc),
        )
    )
