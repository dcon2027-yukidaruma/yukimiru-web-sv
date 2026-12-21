"""Atlasの権限と所属確認を検査し、GitHubとDockerをスタブで置き換えて実行します。"""

import subprocess
import tempfile
import unittest
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[1]
WORKFLOW = yaml.safe_load((ROOT / ".github/workflows/atlas-plan.yml").read_text())
JOBS = WORKFLOW["jobs"]


class AtlasPlanTest(unittest.TestCase):
    def test_only_plan_can_write_after_authorization(self):
        read = {"contents": "read"}
        self.assertEqual(WORKFLOW["permissions"], read)
        for name, job in JOBS.items():
            expected = {**read, "pull-requests": "write"} if name == "plan" else read
            self.assertEqual(job.get("permissions", read), expected, name)

        # ジョブのifを省略すると、needsに指定したジョブが成功した場合だけ実行されます。
        self.assertEqual(JOBS["plan"]["needs"], "authorize")
        self.assertNotIn("if", JOBS["plan"])
        self.assertFalse(JOBS["authorize"].get("continue-on-error"))
        for step in JOBS["authorize"]["steps"]:
            self.assertFalse(step.get("continue-on-error"))

    def run_steps(self, job, commenter="member", actor="member", token="members"):
        values = {
            "${{ secrets.ATLAS_MEMBERS_TOKEN }}": token,
            "${{ github.event.comment.user.login }}": commenter,
            "${{ github.triggering_actor }}": actor,
            "${{ github.token }}": "post",
            "${{ github.event.issue.number }}": "42",
        }
        with tempfile.TemporaryDirectory() as tmp:
            gh = Path(tmp) / "gh"
            gh.write_text("""#!/bin/bash
case "$GH_TOKEN $*" in
  "members api --silent orgs/dcon2027-yukidaruma/members/member") exit 0 ;;
  "post pr comment 42 --body-file $RUNNER_TEMP/atlas-plan.md")
    echo "$(<"$RUNNER_TEMP/atlas-plan.md")" > "$RUNNER_TEMP/posted" ;;
  *) exit 1 ;;
esac
""")
            docker = Path(tmp) / "docker"
            docker.write_text("""#!/bin/bash
if [[ $* == *--dry-run* ]]; then echo 'SELECT 42;'; fi
""")
            gh.chmod(0o700)
            docker.chmod(0o700)
            for step in JOBS[job]["steps"]:
                if "run" not in step:
                    continue
                self.assertNotIn("if", step)
                env = {**WORKFLOW["env"], "PATH": tmp, "RUNNER_TEMP": tmp}
                env.update({k: values[v] for k, v in step.get("env", {}).items()})
                subprocess.run(
                    ["/bin/bash", "-e", "-c", step["run"]],
                    cwd=ROOT,
                    env=env,
                    check=True,
                    capture_output=True,
                )
            posted = Path(tmp) / "posted"
            return posted.read_text() if posted.exists() else ""

    def test_active_members_can_post_dry_run(self):
        self.assertEqual(self.run_steps("authorize"), "")
        self.assertIn("SELECT 42;", self.run_steps("plan"))

    def test_membership_failure_blocks_plan(self):
        for invalid in ({"commenter": "unknown"}, {"actor": "unknown"}, {"token": ""}):
            with (
                self.subTest(invalid=invalid),
                self.assertRaises(subprocess.CalledProcessError),
            ):
                self.run_steps("authorize", **invalid)
