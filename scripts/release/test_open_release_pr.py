"""open-release-pr.sh against a real git remote and a fake gh."""
import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).with_name("open-release-pr.sh")
BRANCH = "release-app/addons-v1.0.1"
FAKE_GH = """#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$GH_LOG"
case "$1 $2" in
  "pr list") [[ " $* " == *" --head "* ]] && cat "$GH_HEAD" || cat "$GH_OPEN" ;;
  "pr create") echo "https://github.com/neatlogs/neatlogs-go/pull/9"; exit "${GH_CREATE_EXIT:-0}" ;;
esac
"""


def pull_request(number, state="OPEN", branch=BRANCH, fork=False):
    return {
        "number": number, "state": state, "headRefName": branch, "isCrossRepository": fork,
        "url": f"https://github.com/neatlogs/neatlogs-go/pull/{number}",
    }


class OpenReleasePullRequestTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.work = self.root / "work"
        self.work.mkdir()
        self.git("init", "-q", "--bare", str(self.root / "remote.git"))
        self.git("init", "-q", "-b", "main")
        self.git("config", "user.name", "test")
        self.git("config", "user.email", "test@example.com")
        self.git("remote", "add", "origin", str(self.root / "remote.git"))
        (self.work / "go.mod").write_text("v1.0.0\n")
        (self.work / "code.go").write_text("code\n")
        self.git("add", ".")
        self.git("commit", "-qm", "start")
        self.git("push", "-q", "origin", "main")
        (self.work / "go.mod").write_text("v1.0.1\n")
        gh = self.root / "bin/gh"
        gh.parent.mkdir()
        gh.write_text(FAKE_GH)
        gh.chmod(0o755)

    def git(self, *args):
        return subprocess.run(
            ["git", *args], cwd=self.work, check=True, capture_output=True, text=True
        ).stdout.strip()

    def remote_branches(self):
        lines = self.git("ls-remote", "--heads", "origin").splitlines()
        return {line.split("refs/heads/")[1]: line.split()[0] for line in lines}

    def run_script(self, head=(), others=(), **env):
        (self.root / "head.json").write_text(json.dumps(list(head)))
        (self.root / "open.json").write_text(json.dumps(list(others)))
        (self.root / "gh.log").write_text("")
        return subprocess.run(
            ["bash", str(SCRIPT), BRANCH, "chore(release): add-ons", "body", "go.mod"],
            cwd=self.work, capture_output=True, text=True,
            env={
                **os.environ, "PATH": f"{self.root / 'bin'}{os.pathsep}{os.environ['PATH']}",
                "GH_LOG": str(self.root / "gh.log"), "GH_HEAD": str(self.root / "head.json"),
                "GH_OPEN": str(self.root / "open.json"), **env,
            },
        )

    def called(self, command):
        lines = (self.root / "gh.log").read_text().splitlines()
        return [line for line in lines if line.startswith(command)]

    def test_opens_a_pull_request_and_leaves_main_alone(self):
        main = self.remote_branches()["main"]
        result = self.run_script()
        self.assertEqual(result.returncode, 0, result.stderr)
        branches = self.remote_branches()
        self.assertEqual(branches["main"], main)
        self.assertEqual(self.git("diff", "--name-only", main, branches[BRANCH]), "go.mod")
        self.assertEqual(len(self.called("pr create")), 1)

    def test_leaves_an_open_pull_request_alone(self):
        self.assertEqual(self.run_script(head=[pull_request(5)]).returncode, 0)
        self.assertEqual(self.called("pr create"), [])
        self.assertNotIn(BRANCH, self.remote_branches())

    def test_removes_its_branch_when_the_pull_request_cannot_be_opened(self):
        self.assertEqual(self.run_script(GH_CREATE_EXIT="1").returncode, 1)
        self.assertNotIn(BRANCH, self.remote_branches())

    def test_respects_a_pull_request_someone_closed(self):
        result = self.run_script(head=[pull_request(5, state="CLOSED")])
        self.assertEqual(result.returncode, 0)
        self.assertIn("Reopen it to release", result.stdout)
        self.assertEqual(self.called("pr create"), [])

    def test_ignores_a_fork_that_uses_the_release_branch_name(self):
        self.assertEqual(self.run_script(head=[pull_request(5, fork=True)]).returncode, 0)
        self.assertEqual(len(self.called("pr create")), 1)

    def test_refuses_a_branch_it_did_not_create(self):
        self.git("push", "-q", "origin", f"main:refs/heads/{BRANCH}")
        result = self.run_script()
        self.assertEqual(result.returncode, 1)
        self.assertIn("exists without a pull request", result.stderr)
        self.assertEqual(self.called("pr create"), [])

    def test_refuses_changes_outside_the_release_files(self):
        (self.work / "code.go").write_text("changed\n")
        self.assertNotEqual(self.run_script().returncode, 0)
        self.assertNotIn(BRANCH, self.remote_branches())

    def test_closes_only_older_release_pull_requests(self):
        result = self.run_script(others=[
            pull_request(9),
            pull_request(4, branch="release-app/addons-v1.0.0"),
            pull_request(3, branch="release-app/addons-v0.9.0", fork=True),
            pull_request(2, branch="feature/x"),
        ])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual([line.split()[2] for line in self.called("pr close")], ["4"])


if __name__ == "__main__":
    unittest.main()
