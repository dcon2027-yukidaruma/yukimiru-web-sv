#!/usr/bin/python3 -I
"""Run the existing snapshot verifier in tmpfs and persist only age ciphertext."""

import json
import os
import re
import subprocess
import sys
import tempfile
from datetime import datetime, timezone
from pathlib import Path

if __name__ == "__main__":
    sys.path.insert(0, "/usr/local/lib/yukimiru-r2")
import r2_backup as backup
from r2_copy import ARCHIVE, digest

ROOT = Path("/var/lib/yukimiru-r2-archives")
CONFIG = Path("/etc/yukimiru-r2")
SSH = "/opt/openssh-10.6p2/bin/ssh"


def replicate(path, credentials, op):
    checksum = digest(path)
    with path.open("rb") as src:
        result = subprocess.check_output(
            [
                SSH,
                "-F",
                "/dev/null",
                "-oBatchMode=yes",
                "-oIdentitiesOnly=yes",
                "-oStrictHostKeyChecking=yes",
                "-oConnectTimeout=15",
                f"-oUserKnownHostsFile={CONFIG}/known_hosts",
                "-i",
                credentials / "sender",
                "yukimiru-copy@" + (CONFIG / "host").read_text().strip(),
                op,
                path.name,
                checksum,
            ],
            stdin=src if op == "store" else subprocess.DEVNULL,
            timeout=900,
            text=True,
        )
    if result.strip() != checksum:
        raise backup.BackupError("copy verification failed")


def decrypt(source, target, credentials):
    subprocess.run(
        ["age", "-d", "-i", credentials / "identity", "-o", target, source],
        check=True,
        stdin=subprocess.DEVNULL,
    )


def encrypt(source, dest, credentials, stage):
    with tempfile.TemporaryDirectory(dir=dest.parent) as out:
        pending = Path(out) / "pending"
        subprocess.run(
            ["age", "-R", CONFIG / "recipients", "-o", pending, source],
            check=True,
            stdin=subprocess.DEVNULL,
        )
        restored = stage / "roundtrip"
        decrypt(pending, restored, credentials)
        if digest(restored) != digest(source):
            raise backup.BackupError("encryption round trip failed")
        restored.unlink()
        with pending.open("rb") as stream:
            os.fsync(stream.fileno())
        os.link(pending, dest)


def snapshot(stage, session, now, credentials):
    import boto3
    from botocore.config import Config

    args = json.loads(session.read_text())
    session.unlink()
    bucket = args.pop("bucket")
    client = boto3.client(
        "s3",
        region_name="auto",
        **args,
        config=Config(signature_version="s3v4", s3={"addressing_style": "path"}),
    )
    current = backup.snapshot(stage, now, client, bucket)
    archive = ROOT / (current.name + ".age")
    encrypt(current, archive, credentials, stage)
    return archive


def run(operation, runtime, credentials, now):
    history = sorted(p for p in ROOT.iterdir() if re.fullmatch(ARCHIVE, p.name))
    with tempfile.TemporaryDirectory(dir=runtime) as tmp:
        stage = Path(tmp)
        if history:
            decrypt(history[-1], stage / history[-1].stem, credentials)
        if operation == "snapshot":
            archive = snapshot(stage, runtime / "session", now, credentials)
            for expired in history[: -(backup.RETAIN - 1)]:
                expired.unlink()
            replicate(archive, credentials, "store")
        else:
            current = backup.check(stage, now)
            archive = ROOT / (current.name + ".age")
            replicate(archive, credentials, "check")
            if operation == "drill":
                result = backup.verify(current, stage / "restore")
                print("Restored and verified objects:", sum(g["count"] for g in result))
        print("Verified local and remote:", archive.name, digest(archive))


if __name__ == "__main__":
    os.umask(0o077)
    sys.excepthook = backup.report_error
    run(
        sys.argv[1],
        Path(os.environ["RUNTIME_DIRECTORY"]),
        Path(os.environ["CREDENTIALS_DIRECTORY"]),
        datetime.now(timezone.utc),
    )
