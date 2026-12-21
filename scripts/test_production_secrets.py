"""本番操作のシークレットの受け渡しと、設定不足時の停止を検証する。"""

import re
import subprocess
import tempfile
import unittest
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[1]
MEMBERS = "${{ secrets.ATLAS_MEMBERS_TOKEN }}"
TAILSCALE = {"TS_OAUTH_CLIENT_ID", "TS_OAUTH_SECRET"}
SSH = {
    "PROD_SSH_HOST",
    "PROD_SSH_PORT",
    "PROD_SSH_USER",
    "PROD_SSH_PRIVATE_KEY",
    "PROD_SSH_KNOWN_HOSTS",
}


def workflow(name):
    path = ROOT / ".github" / "workflows" / f"{name}.yml"
    # YAML 1.1 の真偽値変換で on が True になるのを防ぐ。
    return yaml.load(path.read_text(encoding="utf-8"), Loader=yaml.BaseLoader)


def run_step(step, **env):
    return subprocess.run(
        ["/bin/bash", "-e", "-c", step["run"]],
        cwd=ROOT,
        check=False,
        env={"PATH": "", **env},
        capture_output=True,
        text=True,
    )


class ProductionSecretsTest(unittest.TestCase):
    def test_only_membership_token_crosses_workflow_boundary(self):
        jobs = workflow("ci")["jobs"]
        for caller, target in [
            ("promote", "promote-production"),
            ("deploy", "production-release"),
        ]:
            with self.subTest(caller=caller):
                job = jobs[caller]
                self.assertEqual(job["uses"], f"./.github/workflows/{target}.yml")
                self.assertEqual(job["secrets"], {"ATLAS_MEMBERS_TOKEN": MEMBERS})
                triggers = workflow(target)["on"]
                self.assertIn("workflow_dispatch", triggers)
                declared = triggers["workflow_call"]["secrets"]
                self.assertEqual(set(declared), {"ATLAS_MEMBERS_TOKEN"})
                self.assertEqual(declared["ATLAS_MEMBERS_TOKEN"]["required"], "true")
        self.assertIn("promote", jobs["deploy"]["needs"])
        self.assertIn("vars.PROD_DEPLOY_TRANSPORT == 'ssh'", jobs["deploy"]["if"])

    def test_membership_required_for_both_actors(self):
        with tempfile.TemporaryDirectory() as directory:
            gh = Path(directory) / "gh"
            gh.write_text(
                '#!/bin/bash\n[[ "$*" == "api --silent orgs/dcon2027-yukidaruma/members/member" ]]\n'
            )
            gh.chmod(0o700)
            for target, job in [
                ("promote-production", "promote"),
                ("production-release", "authorize"),
            ]:
                steps = workflow(target)["jobs"][job]["steps"]
                (step,) = [
                    s for s in steps if s.get("env", {}).get("GH_TOKEN") == MEMBERS
                ]
                self.assertNotIn("if", step)
                self.assertNotIn("continue-on-error", step)
                self.assertEqual(step["env"]["ACTOR"], "${{ github.actor }}")
                self.assertEqual(
                    step["env"]["TRIGGERING_ACTOR"], "${{ github.triggering_actor }}"
                )
                for token, actor, rerunner, ok in [
                    ("", "member", "member", False),
                    ("fake-token", "outsider", "member", False),
                    ("fake-token", "member", "outsider", False),
                    ("fake-token", "member", "member", True),
                ]:
                    with self.subTest(
                        target=target, actor=actor, rerunner=rerunner, ok=ok
                    ):
                        result = run_step(
                            step,
                            PATH=directory,
                            GH_TOKEN=token,
                            ACTOR=actor,
                            TRIGGERING_ACTOR=rerunner,
                        )
                        self.assertEqual(result.returncode == 0, ok, result.stderr)
                        self.assertNotIn("fake-token", result.stdout + result.stderr)

    def test_release_checks_environment_before_connecting(self):
        document = workflow("production-release")
        release = document["jobs"].pop("release")
        self.assertEqual(release["needs"], "authorize")
        self.assertEqual(release["environment"], "production")
        outside = str(
            [document, workflow("ci"), workflow("promote-production")]
        ).upper()
        for name in TAILSCALE | SSH:
            self.assertNotIn(name, outside)
        check, *steps = release["steps"]
        self.assertNotIn("if", check)
        self.assertNotIn("continue-on-error", check)
        self.assertEqual(set(check["env"]), {"TAILSCALE_READY", "SSH_READY"})
        for name in TAILSCALE | SSH:
            self.assertIn("${{ secrets." + name + " }}", str(steps))
        for flag, names in [("TAILSCALE_READY", TAILSCALE), ("SSH_READY", SSH)]:
            expression = check["env"][flag].removeprefix("${{").removesuffix("}}")
            self.assertEqual(
                set(re.split(r"\s*&&\s*", expression.strip())),
                {f"secrets.{name} != ''" for name in names},
            )
        for tail in ("true", "false"):
            for ssh in ("true", "false"):
                with self.subTest(tail=tail, ssh=ssh):
                    result = run_step(check, TAILSCALE_READY=tail, SSH_READY=ssh)
                    self.assertEqual(result.returncode == 0, tail == ssh == "true")
