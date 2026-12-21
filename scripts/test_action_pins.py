"""外部アクションと再利用ワークフローの参照を検査する。PyYAML は Ansible と一緒に導入される。"""

import re
import unittest
from pathlib import Path

import yaml

GITHUB = Path(__file__).resolve().parents[1] / ".github"


def unpinned(document):
    jobs = document.get("jobs", {}).values()
    for job in [*jobs, document.get("runs", {})]:
        for item in [job, *job.get("steps", [])]:
            if "uses" not in item:
                continue
            ref = item["uses"]
            if ref.startswith("./"):
                continue
            if ref.startswith("docker://"):
                if not re.fullmatch(r"docker://[^@]+@sha256:[0-9a-f]{64}", ref):
                    yield ref
            elif not re.fullmatch(r"[^@]+/[^@]+@[0-9a-fA-F]{40}", ref):
                yield ref


class ActionPinsTest(unittest.TestCase):
    def test_repository_pins(self):
        workflows = list((GITHUB / "workflows").glob("*.y*ml"))
        self.assertTrue(workflows)
        for path in [*workflows, *(GITHUB / "actions").rglob("action.y*ml")]:
            with self.subTest(path=path.relative_to(GITHUB)):
                document = yaml.safe_load(path.read_text(encoding="utf-8"))
                self.assertEqual(list(unpinned(document)), [])

    def test_mutable_steps_and_reusable_workflows(self):
        document = yaml.safe_load("""
        jobs:
          shared:
            uses: org/repo/.github/workflows/test.yml@main
          local:
            uses: ./.github/workflows/test.yml
          build:
            steps:
              - uses: 'actions/checkout@v6'
              - uses: org/action@1234567
              - uses: ./.github/actions/build
              - run: 'echo "uses: org/action@main"'
        """)
        self.assertEqual(
            list(unpinned(document)),
            [
                "org/repo/.github/workflows/test.yml@main",
                "actions/checkout@v6",
                "org/action@1234567",
            ],
        )

    def test_composite_action(self):
        steps = [
            {"uses": "org/actions/test@" + "a" * 40},
            {"uses": "docker://alpine@sha256:" + "b" * 64},
            {"uses": "docker://alpine:latest"},
        ]
        self.assertEqual(
            list(unpinned({"runs": {"steps": steps}})), ["docker://alpine:latest"]
        )
