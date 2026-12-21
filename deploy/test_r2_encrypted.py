import hashlib
import io
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest.mock import Mock, patch

import r2_archive
import r2_copy
import r2_session

NOW = datetime(2026, 12, 21, 17, tzinfo=timezone.utc)
CONTENT = b"age-encryption.org/v1\nsample"
SUM = hashlib.sha256(CONTENT).hexdigest()


class EncryptedTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.name = NOW.strftime(r2_copy.STAMP)

    def send(self, cmd, content=CONTENT, now=NOW):
        return r2_copy.receive(self.root, cmd, io.BytesIO(content), now)

    def test_copy_and_verify_without_overwriting(self):
        self.assertEqual(self.send(f"store {self.name} {SUM}"), SUM)
        self.assertEqual(self.send(f"check {self.name} {SUM}", b""), SUM)
        different = CONTENT + b"changed"
        with self.assertRaises(ValueError):
            self.send(
                f"store {self.name} {hashlib.sha256(different).hexdigest()}", different
            )
        self.assertEqual((self.root / self.name).read_bytes(), CONTENT)
        (self.root / self.name).write_bytes(b"corrupt")
        with self.assertRaises(ValueError):
            self.send(f"check {self.name} {SUM}", b"")

    def test_bad_transfers_leave_no_generation(self):
        for request, body in [
            (f"store ../{self.name} {SUM}", CONTENT),
            (f"store {self.name} {SUM}; id", CONTENT),
            (f"store {self.name} {SUM}", CONTENT[:-1]),
            (f"store {self.name} {hashlib.sha256(b'plain').hexdigest()}", b"plain"),
        ]:
            with self.assertRaises(ValueError):
                self.send(request, body)
        with (
            patch.object(r2_copy, "MAX_SIZE", len(CONTENT) - 1),
            self.assertRaises(ValueError),
        ):
            self.send(f"store {self.name} {SUM}")
        with self.assertRaises(ValueError):
            self.send(f"store {self.name} {SUM}", now=NOW + timedelta(hours=2))
        self.assertFalse(list(self.root.glob("*.age")))

    def test_rotation_after_verified_transfer_only(self):
        for day in range(8):
            now = NOW + timedelta(days=day)
            name = now.strftime(r2_copy.STAMP)
            if day == 7:
                with self.assertRaises(ValueError):
                    self.send(f"store {name} {SUM}", CONTENT[:-1], now)
                self.assertTrue((self.root / self.name).exists())
            self.send(f"store {name} {SUM}", now=now)
        self.assertEqual(len(list(self.root.glob("*.age"))), 7)
        self.assertFalse((self.root / self.name).exists())

    def test_short_lived_reader_only(self):
        jwt = Mock()
        jwt.encode.return_value = "test"
        env = dict(
            R2_ENDPOINT="https://" + "0" * 32 + ".r2.cloudflarestorage.com",
            R2_BUCKET="test",
            R2_ACCESS_KEY_ID="id",
            R2_SECRET_ACCESS_KEY="parent",
        )
        with patch.dict(sys.modules, jwt=jwt):
            result = r2_session.credentials(env, 100)
            claims = jwt.encode.call_args.args[0]
            self.assertEqual(claims["scope"], "object-read-only")
            self.assertEqual(
                claims["paths"], {"prefixPaths": ["readings/v1/"], "objectPaths": []}
            )
            self.assertEqual(claims["exp"], 3700)
            self.assertNotIn("parent", result.values())
            with self.assertRaises(ValueError):
                r2_session.credentials(
                    dict(env, R2_ENDPOINT="https://example.com"), 100
                )

    def test_encryption_must_round_trip(self):
        source = self.root / "source"
        source.write_bytes(b"original")
        target = self.root / self.name

        def fake_age(args, **kwargs):
            Path(args[args.index("-o") + 1]).write_bytes(b"wrong")

        with (
            patch.object(r2_archive.subprocess, "run", fake_age),
            self.assertRaises(r2_archive.backup.BackupError),
        ):
            r2_archive.encrypt(source, target, self.root, self.root)
        self.assertFalse(target.exists())
