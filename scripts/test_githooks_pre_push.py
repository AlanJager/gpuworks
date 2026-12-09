"""Exercise scripts/githooks/pre-push offline: which commit it checks, where,
and what its exit status passes on. precheck.sh is replaced by a committed
stub in a throwaway repository; the hook itself is the real file."""

import os
import pathlib
import subprocess
import tempfile
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[1]
HOOK = ROOT / "scripts" / "githooks" / "pre-push"
ZERO = "0" * 40


class PrePushTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="gpuworks-prepush-")
        base = pathlib.Path(self.tmp.name)
        self.repo = base / "repo"
        self.log = base / "ran"
        self.env = {k: v for k, v in os.environ.items() if k != "GPUWORKS_SKIP_PRECHECK"}
        self.env.update(GIT_CONFIG_GLOBAL="/dev/null", GIT_CONFIG_SYSTEM="/dev/null", TMPDIR=str(base))
        self.git("init", "-q", str(self.repo), cwd=base)
        self.stub(0)

    def tearDown(self):
        self.tmp.cleanup()

    def git(self, *args, cwd=None):
        return subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@t", *args], cwd=cwd or self.repo,
                              check=True, capture_output=True, text=True, env=self.env).stdout.strip()

    def stub(self, code, commit=True):
        """A precheck that records the commit and directory it ran in."""
        path = self.repo / "scripts" / "precheck.sh"
        path.parent.mkdir(exist_ok=True)
        path.write_text(f"#!/bin/sh\necho \"$(git rev-parse HEAD) $(pwd -P)\" >> '{self.log}'\nexit {code}\n")
        path.chmod(0o755)
        if commit:
            self.git("add", "-A")
            self.git("commit", "-q", "-m", f"stub {code}")
        return self.git("rev-parse", "HEAD")

    def runs(self):
        if not self.log.exists():
            return []
        return [line.split(" ", 1) for line in self.log.read_text().splitlines()]

    def push(self, lines, **env):
        res = subprocess.run(["sh", str(HOOK), "origin", "url"], cwd=self.repo, input=lines,
                             capture_output=True, text=True, env={**self.env, **env})
        return res.returncode

    def line(self, sha, ref="refs/heads/a"):
        return f"{ref} {sha} {ref} {ZERO}\n"

    def test_clean_head_is_checked_in_place(self):
        head = self.git("rev-parse", "HEAD")
        self.assertEqual(self.push(self.line(head)), 0)
        self.assertEqual(self.runs(), [[head, str(self.repo.resolve())]])

    def test_failing_precheck_stops_the_push(self):
        head = self.stub(1)
        self.assertEqual(self.push(self.line(head)), 1)
        self.assertEqual(len(self.runs()), 1)

    def test_dirty_tree_checks_the_pushed_commit_elsewhere(self):
        head = self.stub(1)
        self.stub(0, commit=False)  # an uncommitted edit that would pass
        self.assertEqual(self.push(self.line(head)), 1)
        (ran_sha, ran_dir), = self.runs()
        self.assertEqual(ran_sha, head)
        self.assertNotEqual(ran_dir, str(self.repo.resolve()))
        self.assertFalse(pathlib.Path(ran_dir).exists(), "temporary worktree left behind")
        self.assertNotIn(ran_dir, self.git("worktree", "list"))

    def test_untracked_file_checks_the_pushed_commit_elsewhere(self):
        head = self.git("rev-parse", "HEAD")
        (self.repo / "untracked.go").write_text("package x\n")
        self.assertEqual(self.push(self.line(head)), 0)
        (ran_sha, ran_dir), = self.runs()
        self.assertEqual(ran_sha, head)
        self.assertNotEqual(ran_dir, str(self.repo.resolve()))

    def test_older_commit_is_checked_as_pushed(self):
        old = self.stub(1)
        self.stub(0)
        self.assertEqual(self.push(self.line(old)), 1)
        self.assertEqual(self.runs()[0][0], old)

    def test_nothing_checked_lets_the_push_through(self):
        head = self.stub(2)
        self.assertEqual(self.push(self.line(head)), 0)
        self.assertEqual(len(self.runs()), 1)

    def test_unknown_commit_lets_the_push_through(self):
        self.assertEqual(self.push(self.line("1" * 40)), 0)
        self.assertEqual(self.runs(), [])

    def test_branch_delete_and_tags_skip(self):
        head = self.git("rev-parse", "HEAD")
        lines = f"(delete) {ZERO} refs/heads/a {head}\n" + self.line(head, "refs/tags/v1")
        self.assertEqual(self.push(lines), 0)
        self.assertEqual(self.runs(), [])

    def test_skip_variable(self):
        head = self.stub(1)
        self.assertEqual(self.push(self.line(head), GPUWORKS_SKIP_PRECHECK="1"), 0)
        self.assertEqual(self.runs(), [])

    def test_wrapper_runs_precheck_and_its_status_counts(self):
        wrapper = pathlib.Path(self.tmp.name) / "queue"
        wlog = pathlib.Path(self.tmp.name) / "queued"
        wrapper.write_text(f"#!/bin/sh\necho \"$*\" >> '{wlog}'\nshift\nexec \"$@\"\n")
        wrapper.chmod(0o755)
        head = self.stub(1)
        self.assertEqual(self.push(self.line(head), GPUWORKS_PRECHECK_WRAPPER=f"{wrapper} --slot"), 1)
        self.assertEqual(wlog.read_text().split(), ["--slot", "./scripts/precheck.sh"])
        self.assertEqual(len(self.runs()), 1)

    def test_checkout_without_precheck_is_left_alone(self):
        self.git("rm", "-q", "scripts/precheck.sh")
        self.git("commit", "-q", "-m", "drop")
        self.assertEqual(self.push(self.line(self.git("rev-parse", "HEAD"))), 0)
        self.assertEqual(self.runs(), [])


if __name__ == "__main__":
    unittest.main()
