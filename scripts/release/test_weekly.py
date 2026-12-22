"""weekly.py against real git repositories with the module layout it expects."""
import json
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).with_name("weekly.py")


class PlanTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.repo = Path(directory.name)
        self.git("init", "-q", "-b", "main")
        self.git("config", "user.name", "test")
        self.git("config", "user.email", "test@example.com")
        (self.repo / "scripts/release").mkdir(parents=True)
        shutil.copy(SCRIPT, self.repo / "scripts/release/weekly.py")
        self.write("neatlogs.go", "package neatlogs\n")
        self.require_root("v0.1.0")
        self.commit("start")
        self.tag("v0.1.0", "contrib/adk/v0.2.0", "contrib/genai/v0.3.0")

    def git(self, *args):
        subprocess.run(["git", *args], cwd=self.repo, check=True, capture_output=True)

    def write(self, path, text):
        target = self.repo / path
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(text)

    def require_root(self, version, modules=("adk", "genai")):
        for module in modules:
            self.write(f"contrib/{module}/go.mod", f"require github.com/neatlogs/neatlogs-go {version}\n")

    def commit(self, message):
        self.git("add", ".")
        self.git("commit", "-qm", message)

    def tag(self, *names):
        for name in names:
            self.git("tag", "-a", name, "-m", name)

    def plan(self, *args):
        output = subprocess.run(
            [sys.executable, "scripts/release/weekly.py", *args],
            cwd=self.repo, check=True, capture_output=True, text=True,
        ).stdout
        plan = json.loads(output)
        released = {name: plan[name]["version"] for name in ("root", "adk", "genai") if plan[name]["release"]}
        return plan["action"], plan["bump"], released

    def test_nothing_to_release(self):
        self.assertEqual(self.plan(), ("skip", False, {}))

    def test_root_change_tags_root_and_asks_for_the_addon_pull_request(self):
        self.write("neatlogs.go", "package neatlogs // changed\n")
        self.commit("root change")
        self.assertEqual(self.plan(), ("publish", True, {"root": "v0.1.1"}))

    def test_addons_wait_for_the_pull_request_after_root_is_tagged(self):
        self.write("neatlogs.go", "package neatlogs // changed\n")
        self.write("contrib/adk/adk.go", "package adk\n")
        self.commit("root and add-on change")
        self.tag("v0.1.1")
        self.assertEqual(self.plan(), ("skip", True, {}))

    def test_merging_the_pull_request_releases_both_addons(self):
        self.write("neatlogs.go", "package neatlogs // changed\n")
        self.commit("root change")
        self.tag("v0.1.1")
        self.require_root("v0.1.1")
        self.commit("add-ons on v0.1.1")
        self.assertEqual(self.plan("--merged"), ("publish", False, {"adk": "v0.2.1", "genai": "v0.3.1"}))

    def test_newer_root_changes_do_not_hold_back_a_merged_pull_request(self):
        self.write("neatlogs.go", "package neatlogs // changed\n")
        self.commit("root change")
        self.tag("v0.1.1")
        self.write("neatlogs.go", "package neatlogs // changed again\n")
        self.require_root("v0.1.1")
        self.commit("add-ons on v0.1.1, with more root changes")
        self.assertEqual(self.plan("--merged"), ("publish", False, {"adk": "v0.2.1", "genai": "v0.3.1"}))
        self.assertEqual(self.plan(), ("publish", True, {"root": "v0.1.2"}))

    def test_addon_only_change_releases_that_addon(self):
        self.write("contrib/genai/genai.go", "package genai\n")
        self.commit("genai change")
        self.assertEqual(self.plan(), ("publish", False, {"genai": "v0.3.1"}))

    def test_one_outdated_addon_does_not_hold_back_the_other(self):
        self.write("neatlogs.go", "package neatlogs // changed\n")
        self.commit("root change")
        self.tag("v0.1.1")
        self.require_root("v0.1.1", modules=("adk",))
        self.commit("only adk on v0.1.1")
        self.assertEqual(self.plan("--merged"), ("publish", False, {"adk": "v0.2.1"}))
        self.assertEqual(self.plan(), ("publish", True, {"adk": "v0.2.1"}))

    def test_a_newer_root_tag_does_not_hold_back_a_merged_pull_request(self):
        self.write("neatlogs.go", "package neatlogs // changed\n")
        self.commit("root change")
        self.tag("v0.1.1")
        self.write("neatlogs.go", "package neatlogs // changed again\n")
        self.commit("another root change")
        self.tag("v0.1.2")
        self.require_root("v0.1.1")
        self.commit("add-ons on v0.1.1, approved before v0.1.2 was tagged")
        self.assertEqual(self.plan("--merged"), ("publish", False, {"adk": "v0.2.1", "genai": "v0.3.1"}))
        self.tag("contrib/adk/v0.2.1", "contrib/genai/v0.3.1")
        self.assertEqual(self.plan(), ("skip", True, {}))

    def test_a_merge_does_not_release_an_addon_it_did_not_update(self):
        self.write("neatlogs.go", "package neatlogs // changed\n")
        self.write("contrib/genai/genai.go", "package genai // may need v0.1.1\n")
        self.commit("root and genai change")
        self.tag("v0.1.1")
        self.require_root("v0.1.1", modules=("adk",))
        self.commit("only adk on v0.1.1")
        self.assertEqual(self.plan("--merged"), ("publish", False, {"adk": "v0.2.1"}))

    def test_refuses_a_root_version_that_was_never_released(self):
        self.require_root("v0.1.9")
        self.commit("add-ons on a missing root")
        with self.assertRaises(subprocess.CalledProcessError):
            self.plan("--merged")


if __name__ == "__main__":
    unittest.main()
