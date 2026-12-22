"""Exercise the Atlas reminder workflow against stubbed GitHub responses."""

import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[1]
WORKFLOW = yaml.safe_load(
    (ROOT / ".github/workflows/atlas-reminder.yml").read_text()
)
JOB = WORKFLOW["jobs"]["remind"]
STEP = JOB["steps"][0]


class AtlasReminderTest(unittest.TestCase):
    def test_workflow_uses_only_pr_metadata_permissions(self):
        self.assertEqual(WORKFLOW["permissions"], {})
        self.assertEqual(JOB["permissions"], {"pull-requests": "write"})
        self.assertEqual(len(JOB["steps"]), 1)
        self.assertNotIn("uses", STEP)
        self.assertFalse(WORKFLOW["concurrency"]["cancel-in-progress"])

    def run_reminder(self, files, comments=()):
        with tempfile.TemporaryDirectory() as directory:
            tmp = Path(directory)
            (tmp / "files.json").write_text(json.dumps(files))
            (tmp / "comments.json").write_text(json.dumps(comments))
            gh = tmp / "gh"
            gh.write_text("""#!/bin/bash
set -euo pipefail
case "$*" in
  "api --paginate repos/test/repo/pulls/42/files?per_page=100 --jq "*)
    jq -r "$5" "$RUNNER_TEMP/files.json" ;;
  "api --paginate repos/test/repo/issues/42/comments?per_page=100 --jq "*)
    jq -r "$5" "$RUNNER_TEMP/comments.json" ;;
  "pr comment 42 --repo test/repo --body-file "*)
    cp "$7" "$RUNNER_TEMP/posted.md" ;;
  *) echo "Unexpected GitHub request: $*" >&2; exit 1 ;;
esac
""")
            gh.chmod(0o700)
            env = {
                **os.environ,
                "PATH": f"{tmp}:{os.environ['PATH']}",
                "GITHUB_REPOSITORY": "test/repo",
                "PR_NUMBER": "42",
                "RUNNER_TEMP": str(tmp),
                "GH_TOKEN": "test",
            }
            subprocess.run(
                ["/bin/bash", "-c", STEP["run"]],
                env=env,
                cwd=ROOT,
                check=True,
                capture_output=True,
            )
            posted = tmp / "posted.md"
            return posted.read_text() if posted.exists() else ""

    def test_schema_changes_receive_plan_and_apply_instructions(self):
        for change in (
            {"filename": "migrations/20261222000000_add_example.sql"},
            {"filename": "migrations/atlas.sum"},
            {
                "filename": "archive/old.sql",
                "previous_filename": "migrations/old.sql",
            },
        ):
            with self.subTest(change=change):
                posted = self.run_reminder([change])
                self.assertIn("<!-- atlas-pr-reminder -->", posted)
                self.assertIn("`atlas plan`", posted)
                self.assertIn("Atlas apply (pull deployment)", posted)

    def test_unrelated_changes_are_ignored(self):
        self.assertEqual(self.run_reminder([{"filename": "internal/api.go"}]), "")

    def test_bot_reminder_is_not_duplicated(self):
        files = [{"filename": "migrations/new.sql"}]
        comment = {"id": 1, "body": "<!-- atlas-pr-reminder -->"}
        self.assertEqual(
            self.run_reminder(files, [{**comment, "user": {"login": "github-actions[bot]"}}]),
            "",
        )
        self.assertIn(
            "Atlasによるマイグレーションの確認",
            self.run_reminder(files, [{**comment, "user": {"login": "contributor"}}]),
        )
