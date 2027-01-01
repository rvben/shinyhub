"""Exercise selection against a real Go module and Git changes."""
import os
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import go_selection as selector


class SelectionTest(unittest.TestCase):
    def setUp(self):
        # A Git hook can export the caller's repository, worktree and index.
        clean = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
        self.enterContext(patch.dict(os.environ, clean, clear=True))
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.addCleanup(os.chdir, Path.cwd())
        os.chdir(tmp.name)
        self.git("init", "-q")
        Path("go.mod").write_text("module example.org/app\n\ngo 1.24\n")
        for package in ("leaf", "middle", "consumer", "external", "other", "api", "racy",
                        "config", "ui", "httpbuf", "metrics"):
            self.write(package + "/pkg.go", "package " + package)
        Path("cmd/shinyhub").mkdir(parents=True)
        Path("cmd/shinyhub/main.go").write_text("package main\nfunc main() {}\n")
        self.write("other/pkg.go", 'package other\nimport _ "example.org/app/internal/consumer"')
        self.write("middle/pkg.go", 'package middle\nimport _ "example.org/app/internal/leaf"')
        self.write("consumer/pkg_test.go", 'package consumer\nimport _ "example.org/app/internal/middle"')
        self.write("external/pkg_test.go", 'package external_test\nimport _ "example.org/app/internal/leaf"')
        self.write("racy/race.go", '//go:build race\n\npackage racy\nimport _ "example.org/app/internal/leaf"')
        self.write("leaf/pkg_test.go", "package leaf")
        self.git("add", "go.mod", "cmd/shinyhub/main.go", *map(str, Path("internal").glob("*/*.go")))
        self.git("-c", "user.name=fixture", "-c", "user.email=fixture@example.test",
                 "commit", "-qm", "test: record dependency graph")
        self.base = self.git("rev-parse", "HEAD")

    def git(self, *args):
        return subprocess.check_output(["git", *args], text=True).strip()

    def write(self, name, source):
        path = Path("internal", name)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(source + "\n")

    def test_importers_test_imports_and_race_tags(self):
        self.write("leaf/pkg.go", "package leaf\nconst Value = 1")
        files = selector.changed(self.base)
        packages = selector.packages(files)
        self.assertEqual(set(packages), {"./internal/" + p for p in
            ("leaf", "middle", "consumer", "external", "config", "ui", "httpbuf", "metrics")} | {"./cmd/shinyhub"})
        self.assertEqual(set(selector.packages(files, race=True)), set(packages) | {"./internal/racy"})

    def test_test_only_and_untracked(self):
        self.write("leaf/pkg_test.go", "package leaf\n// changed")
        self.write("other/new_test.go", "package other")
        self.assertEqual(set(selector.packages(selector.changed(self.base))),
                         {"./internal/leaf", "./internal/other", "./internal/config"})

    def test_unsafe_changes_use_full_suite(self):
        self.assertFalse(selector.changed(self.base))
        self.write("leaf/pkg.go", "package leaf\nconst Value = 1")
        Path("README.md").write_text("mixed change")
        self.assertFalse(selector.changed(self.base))
        Path("README.md").unlink()
        Path("internal/other/pkg.go").rename("internal/leaf/moved.go")
        self.assertFalse(selector.changed(self.base))
        Path("internal/leaf/moved.go").rename("internal/other/pkg.go")
        self.assertFalse(selector.packages(["internal/unknown/pkg.go"]))
        self.assertFalse(selector.packages(["internal/leaf/ignored_windows.go"]))

    def test_scope_and_fallback(self):
        self.write("leaf/pkg.go", "package leaf\nconst Value = 1")
        self.git("add", "internal/leaf/pkg.go")
        self.git("-c", "user.name=fixture", "-c", "user.email=fixture@example.test",
                 "commit", "-qm", "test: change a leaf")
        # A step output lives outside the repository on a runner.
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp, "output")
            out.touch()
            with patch.dict(os.environ, PUSH_BEFORE=self.base, GITHUB_OUTPUT=str(out)), \
                    patch.object(sys, "argv", ["go_selection.py", "check"]):
                with patch.object(selector, "green", side_effect=OSError("offline")):
                    selector.main()
                self.assertEqual(out.read_text(), "")
                with patch.object(selector, "green", return_value=False):
                    selector.main()
                self.assertEqual(out.read_text(), "")
                with patch.object(selector, "green", return_value=True):
                    selector.main()
                self.assertEqual(out.read_text(), "files=internal/leaf/pkg.go\n")
                with patch.dict(os.environ, PUSH_BEFORE="a" * 40):
                    self.assertFalse(selector.ci_files())

    def test_planner_failure_does_not_skip_required_jobs(self):
        ci = Path(__file__).resolve().parents[1] / ".github/workflows/ci.yml"
        jobs = ci.read_text().split("jobs:\n", 1)[1]
        for name, mode in (("test", "normal"), ("test-race", "race"), ("test-postgres-shards", "normal")):
            job = jobs.split(f"\n  {name}:\n", 1)[1]
            job = re.split(r"^  [\w-]+:", job, maxsplit=1, flags=re.MULTILINE)[0]
            self.assertIn("needs: go-scope", job)
            self.assertIn("if: ${{ !cancelled() }}", job)
            self.assertIn("needs.go-scope.result == 'success' && needs.go-scope.outputs." + mode + " || ''", job)

    def test_green_push_required(self):
        run = dict(head_sha=self.base, head_branch="main", event="push", conclusion="success",
                   status="completed")
        with patch.object(selector, "parent_run", return_value=run):
            self.assertTrue(selector.green(self.base))
            for key, bad in (("conclusion", "failure"), ("status", "queued"), ("event", "pull_request"),
                             ("head_sha", "wrong"), ("head_branch", "other")):
                with self.subTest(key=key), patch.object(selector, "parent_run", return_value={**run, key: bad}):
                    self.assertFalse(selector.green(self.base))


class GitIsolationTest(unittest.TestCase):
    def test_fixture_ignores_hook_environment(self):
        with tempfile.TemporaryDirectory() as caller:
            gitdir = Path(caller, ".git")
            with patch.dict(os.environ, GIT_DIR=str(gitdir)):
                case = SelectionTest("test_test_only_and_untracked")
                result = case.run()
            self.assertFalse(gitdir.exists(), "fixture wrote to the caller's GIT_DIR")
            self.assertTrue(result.wasSuccessful(), result.errors + result.failures)


if __name__ == "__main__":
    unittest.main()
