#!/usr/bin/python3 -I
"""Daily, independently restorable snapshots of immutable R2 readings."""

import argparse
import base64
import fcntl
import hashlib
import json
import os
import re
import shutil
import sqlite3
import sys
import tempfile
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
from datetime import datetime, timedelta, timezone
from pathlib import Path

ROOT = Path("/var/lib/yukimiru-r2-backup")
PREFIX = "readings/v1/"
LIMIT = 2 << 20
RETAIN = 7
STAMP = "%Y%m%dT%H%M%SZ.sqlite3"


class BackupError(Exception):
    """Only static diagnostics are safe to write to the journal."""


def identity(key, body):
    sample = json.loads(body)
    device = sample["device_id"]
    source = sample["source"]
    timestamp = sample["observed_at"]
    observed = datetime.strptime(
        timestamp, "%Y-%m-%dT%H:%M:%S.%fZ" if "." in timestamp else "%Y-%m-%dT%H:%M:%SZ"
    )
    micros = (observed - datetime(1970, 1, 1)) // timedelta(microseconds=1)
    encoded = base64.urlsafe_b64encode(device.encode()).decode().rstrip("=")
    reverse = (1 << 63) - 1 - micros
    if (
        not re.fullmatch(r"[A-Za-z0-9._-]{1,64}", device)
        or source not in ("measured", "simulation")
        or not isinstance(sample["readings"], dict)
        or key != f"{PREFIX}{source}/{encoded}/{reverse:020d}.json"
    ):
        raise BackupError("invalid reading identity")
    return device, source, timestamp


def manifest(rows, destination=None):
    groups = {}
    # Ascending keys give descending observation times within each group.
    for key, body in rows:
        device, source, timestamp = identity(key, body)
        if destination is not None:
            path = destination / key  # validated against the canonical key above
            path.parent.mkdir(parents=True, exist_ok=True)
            with path.open("xb") as output:
                output.write(body)
            body = path.read_bytes()
        group = groups.setdefault(
            (device, source),
            {"count": 0, "latest": timestamp, "sha256": hashlib.sha256()},
        )
        group["count"] += 1
        group["sha256"].update(hashlib.sha256(body).digest())
    if not groups:
        raise BackupError("empty readings snapshot")
    summary = []
    for (device, source), group in groups.items():
        group["sha256"] = group["sha256"].hexdigest()
        summary.append(dict(device_id=device, source=source, **group))
    return summary


def verify(path, destination=None):
    with closing(sqlite3.connect(path.resolve().as_uri() + "?mode=ro", uri=True)) as db:
        expected = json.loads(db.execute("SELECT summary FROM manifest").fetchone()[0])
        query = "SELECT key, body FROM readings ORDER BY key"
        if manifest(db.execute(query)) != expected:
            raise BackupError("snapshot verification failed")
        if destination is not None:
            destination.mkdir(mode=0o700, exist_ok=False)
            if manifest(db.execute(query), destination) != expected:
                raise BackupError("restored readings verification failed")
        return expected


def source_readings(db, client, bucket):
    def download(obj):
        response = client.get_object(Bucket=bucket, Key=obj["Key"], IfMatch=obj["ETag"])
        with closing(response["Body"]) as stream:
            body = stream.read(LIMIT + 1)
        if len(body) > LIMIT or len(body) != obj["Size"]:
            raise BackupError("unexpected object size")
        return obj["Key"], obj["ETag"], body

    count = 0
    previous = ""
    pages = client.get_paginator("list_objects_v2").paginate(
        Bucket=bucket, Prefix=PREFIX
    )
    with ThreadPoolExecutor(max_workers=8) as pool:
        for page in pages:
            if page.get("IsTruncated") and not page.get("NextContinuationToken"):
                raise BackupError("incomplete object listing")
            objects = page.get("Contents", [])
            # Bound queued bodies even on pages of 1,000 large readings.
            for start in range(0, len(objects), 16):
                batch = objects[start : start + 16]
                new, bodies = [], {}
                for obj in batch:
                    key = obj["Key"]
                    if key <= previous:
                        raise BackupError("duplicate or unordered R2 key")
                    previous = key
                    count += 1
                    cached = db.execute(
                        "SELECT etag, body FROM readings WHERE key=?", (key,)
                    ).fetchone()
                    if not cached:
                        new.append(obj)
                    elif cached[0] != obj["ETag"]:
                        raise BackupError("immutable R2 reading changed")
                    else:
                        bodies[key] = cached[1]
                for key, etag, body in pool.map(download, new):
                    db.execute(
                        "INSERT INTO readings VALUES (?, ?, ?)", (key, etag, body)
                    )
                    bodies[key] = body
                for obj in batch:
                    yield obj["Key"], bodies[obj["Key"]]
    if db.execute("SELECT COUNT(*) FROM readings").fetchone()[0] != count:
        raise BackupError("previously backed up R2 readings are missing")


def snapshots(root):
    return sorted(
        p for p in root.iterdir() if re.fullmatch(r"\d{8}T\d{6}Z\.sqlite3", p.name)
    )


def snapshot(root, now, client, bucket):
    with (
        (root / ".lock").open("a") as lock,
        tempfile.TemporaryDirectory(dir=root) as stage,
    ):
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        history = snapshots(root)
        target = root / now.strftime(STAMP)
        pending = Path(stage) / "pending.sqlite3"
        if history:
            if target <= history[-1]:
                raise BackupError("snapshot time did not advance")
            verify(history[-1])
            shutil.copyfile(history[-1], pending)
        with closing(sqlite3.connect(pending)) as db, db:
            db.execute(
                "CREATE TABLE IF NOT EXISTS readings "
                "(key TEXT PRIMARY KEY, etag TEXT, body BLOB) WITHOUT ROWID"
            )
            db.execute("CREATE TABLE IF NOT EXISTS manifest (summary TEXT)")
            summary = manifest(source_readings(db, client, bucket))
            db.execute("DELETE FROM manifest")
            db.execute("INSERT INTO manifest VALUES (?)", (json.dumps(summary),))
        verify(pending)
        pending.rename(target)
        for expired in history[: -(RETAIN - 1)]:
            expired.unlink()
        return target


def check(root, now):
    history = snapshots(root)
    if not history:
        raise BackupError("no completed snapshot")
    latest = history[-1]
    started = datetime.strptime(latest.name, STAMP).replace(tzinfo=timezone.utc)
    if not timedelta(0) <= now - started <= timedelta(hours=30):
        raise BackupError("snapshot outside 30-hour freshness window")
    verify(latest)
    return latest


def main():
    parser = argparse.ArgumentParser()
    commands = parser.add_subparsers(dest="command", required=True)
    commands.add_parser("snapshot")
    commands.add_parser("check")
    restore = commands.add_parser("restore")
    restore.add_argument("archive", type=Path)
    restore.add_argument("destination", type=Path)
    args = parser.parse_args()
    now = datetime.now(timezone.utc)
    if args.command == "restore":
        print(json.dumps(verify(args.archive, args.destination), indent=2))
    elif args.command == "check":
        print(check(ROOT, now))
    else:
        # Offline recovery and verification require neither boto3 nor credentials.
        import boto3
        from botocore.config import Config

        client = boto3.client(
            "s3",
            endpoint_url=os.environ["R2_ENDPOINT"],
            region_name="auto",
            aws_access_key_id=os.environ["R2_BACKUP_ACCESS_KEY_ID"],
            aws_secret_access_key=os.environ["R2_BACKUP_SECRET_ACCESS_KEY"],
            config=Config(signature_version="s3v4", s3={"addressing_style": "path"}),
        )
        print(snapshot(ROOT, now, client, os.environ["R2_BUCKET"]))
        if url := os.environ.get("R2_BACKUP_HEARTBEAT_URL"):
            if not url.startswith("https://"):
                raise BackupError("heartbeat requires HTTPS")
            with urllib.request.urlopen(url, timeout=10):
                pass


def report_error(kind, error, _traceback):
    # SDK and transport exceptions can contain credentials or request URLs.
    message = error if isinstance(error, BackupError) else kind.__name__
    print("R2 backup failed:", message, file=sys.stderr)


if __name__ == "__main__":
    os.umask(0o077)
    sys.excepthook = report_error
    main()
