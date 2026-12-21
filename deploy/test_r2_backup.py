import base64
import hashlib
import io
import json
import sqlite3
import subprocess
import sys
import tempfile
import unittest
from contextlib import closing
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest.mock import Mock, patch

import r2_backup as backup


class ReadOnlyR2:
    def __init__(self):
        self.data = {}
        self.gets = []
        self.fail = False

    def add(self, offset, device="roof-01", source="measured"):
        encoded = base64.urlsafe_b64encode(device.encode()).decode().rstrip("=")
        key = f"readings/v1/{source}/{encoded}/{9221574225654775807 - offset:020d}.json"
        self.data[key] = json.dumps(
            {
                "device_id": device,
                "source": source,
                "observed_at": f"2026-12-21T00:00:00.{offset:06d}Z",
                "readings": {
                    "uart": {"status": "ok", "values": {"distance_mm": 100 + offset}}
                },
            }
        ).encode()
        return key

    def get_paginator(self, operation):
        assert operation == "list_objects_v2"
        return self

    def paginate(self, Bucket, Prefix):
        assert Bucket == "test" and Prefix == "readings/v1/"
        keys = sorted(k for k in self.data if k.startswith(Prefix))
        for start in range(0, len(keys), 1000):
            yield {
                "IsTruncated": start + 1000 < len(keys),
                "NextContinuationToken": str(start + 1000),
                "Contents": [
                    {
                        "Key": k,
                        "Size": len(self.data[k]),
                        "ETag": hashlib.sha256(self.data[k]).hexdigest(),
                    }
                    for k in keys[start : start + 1000]
                ],
            }

    def get_object(self, Bucket, Key, IfMatch):
        assert (
            Bucket == "test" and IfMatch == hashlib.sha256(self.data[Key]).hexdigest()
        )
        self.gets.append(Key)
        if self.fail:
            raise OSError("test interrupted transfer")
        return {"Body": io.BytesIO(self.data[Key])}


class SnapshotTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.now = datetime(2026, 12, 21, 17, tzinfo=timezone.utc)
        self.r2 = ReadOnlyR2()

    def take(self, days=0):
        return backup.snapshot(
            self.root, self.now + timedelta(days=days), self.r2, "test"
        )

    def test_restore_post_migration_sample_and_entire_paginated_history(self):
        keys = [self.r2.add(i) for i in range(1001)]
        demo = self.r2.add(0, source="simulation")
        other = self.r2.add(0, device="roof-02")
        self.r2.data["static/index.html"] = b"ignored"
        first = self.take()
        self.r2.gets.clear()
        keys.append(self.r2.add(1001))
        latest = self.take(1)
        self.assertEqual(self.r2.gets, [keys[-1]])

        # Prove recovery requires only one completed local file.
        first.unlink()
        fixture = self.r2.data
        self.r2 = None
        restored = self.root / "isolated"
        recovered = subprocess.run(
            [sys.executable, "-I", backup.__file__, "restore", latest, restored],
            check=True,
            capture_output=True,
            env={},
        )
        summary = json.loads(recovered.stdout)
        self.assertEqual(len(summary), 3)
        for group in summary:
            device = group["device_id"]
            source = group["source"]
            group_keys = {
                ("roof-01", "measured"): keys,
                ("roof-01", "simulation"): [demo],
                ("roof-02", "measured"): [other],
            }[(device, source)]
            self.assertEqual(group["count"], len(group_keys))
            self.assertEqual(
                group["latest"], json.loads(fixture[group_keys[-1]])["observed_at"]
            )
            digest = hashlib.sha256()
            for key in reversed(group_keys):
                self.assertEqual((restored / key).read_bytes(), fixture[key])
                digest.update(hashlib.sha256(fixture[key]).digest())
            self.assertEqual(group["sha256"], digest.hexdigest())
        self.assertFalse((restored / "static").exists())
        (restored / demo).write_bytes(b"existing")
        with self.assertRaises(FileExistsError):
            backup.verify(latest, restored)
        self.assertEqual((restored / demo).read_bytes(), b"existing")

    def test_never_publish_failed_incomplete_or_changed_snapshot(self):
        with self.assertRaises(backup.BackupError):
            self.take()
        key = self.r2.add(0)
        first = self.take()
        original = first.read_bytes()
        self.r2.add(1)
        self.r2.fail = True
        with self.assertRaises(OSError):
            self.take(1)
        self.r2.fail = False
        self.r2.data[key] = b"changed"
        with self.assertRaisesRegex(backup.BackupError, "changed"):
            self.take(1)
        del self.r2.data[key]
        with self.assertRaisesRegex(backup.BackupError, "missing"):
            self.take(1)
        self.assertEqual(backup.snapshots(self.root), [first])
        self.assertEqual(first.read_bytes(), original)

    def test_reject_corruption_and_unsafe_paths_before_extraction(self):
        self.r2.add(0)
        archive = self.take()
        with closing(sqlite3.connect(archive)) as db, db:
            db.execute("UPDATE readings SET body=CAST(body || ' ' AS BLOB)")
        destination = self.root / "recovered"
        with self.assertRaisesRegex(backup.BackupError, "verification"):
            backup.verify(archive, destination)
        self.assertFalse(destination.exists())
        with closing(sqlite3.connect(archive)) as db, db:
            db.execute("UPDATE readings SET key='../escaped'")
        with self.assertRaisesRegex(backup.BackupError, "identity"):
            backup.verify(archive, destination)
        self.assertFalse((self.root / "escaped").exists())

    def test_incomplete_page_and_short_object_are_rejected(self):
        self.r2.add(0)
        self.r2.paginate = lambda **kw: [{"IsTruncated": True}]
        with self.assertRaisesRegex(backup.BackupError, "incomplete"):
            self.take()
        del self.r2.paginate
        self.r2.get_object = lambda **kw: {"Body": io.BytesIO(b"short")}
        with self.assertRaisesRegex(backup.BackupError, "size"):
            self.take()
        self.assertEqual(backup.snapshots(self.root), [])

    def test_send_heartbeat_only_after_snapshot_succeeds(self):
        self.r2.add(0)
        sdk = Mock()
        sdk.client.return_value = self.r2
        environment = {
            "R2_ENDPOINT": "https://example.invalid",
            "R2_BUCKET": "test",
            "R2_BACKUP_ACCESS_KEY_ID": "test",
            "R2_BACKUP_SECRET_ACCESS_KEY": "test",
            "R2_BACKUP_HEARTBEAT_URL": "https://example.invalid/heartbeat",
        }
        with (
            patch.dict(sys.modules, {"boto3": sdk, "botocore.config": Mock()}),
            patch.dict("os.environ", environment),
            patch.object(sys, "argv", ["backup", "snapshot"]),
            patch.object(backup, "ROOT", self.root),
            patch("urllib.request.urlopen") as ping,
            patch("sys.stdout", io.StringIO()),
        ):
            self.r2.fail = True
            with self.assertRaises(OSError):
                backup.main()
            ping.assert_not_called()
            self.r2.fail = False
            backup.main()
            ping.assert_called_once_with(
                environment["R2_BACKUP_HEARTBEAT_URL"], timeout=10
            )
            self.assertEqual(len(backup.snapshots(self.root)), 1)

    def test_retention_counts_successes_and_stale_jobs_fail(self):
        with self.assertRaises(backup.BackupError):
            backup.check(self.root, self.now)
        self.r2.add(0)
        first = self.take()
        self.assertEqual(backup.check(self.root, self.now), first)
        with self.assertRaises(backup.BackupError):
            backup.check(self.root, self.now + timedelta(hours=31))
        for day in range(1, 7):
            self.take(day)
        self.r2.add(1)
        self.r2.fail = True
        with self.assertRaises(OSError):
            self.take(7)
        self.assertTrue(first.exists())
        self.r2.fail = False
        self.take(8)
        self.assertFalse(first.exists())
        self.assertEqual(len(backup.snapshots(self.root)), 7)
