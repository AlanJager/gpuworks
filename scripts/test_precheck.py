"""Exercise scripts/precheck.sh offline: the base it picks and the checks it
selects for a change, in dry-run mode in a throwaway repository holding the
real script."""

import os
import pathlib
import shutil
import subprocess
import tempfile
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[1]
PRECHECK = ROOT / "scripts" / "precheck.sh"


class PrecheckTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="gpuworks-precheck-")
        self.repo = pathlib.Path(self.tmp.name)
        self.env = {k: v for k, v in os.environ.items() if not k.startswith("PRECHECK_")}
        self.env.update(GIT_CONFIG_GLOBAL="/dev/null", GIT_CONFIG_SYSTEM="/dev/null")
        self.git("init", "-q")
        (self.repo / "scripts").mkdir()
        shutil.copy(PRECHECK, self.repo / "scripts" / "precheck.sh")
        self.write("internal/a/a.go", "package a\n")
        self.commit("base")

    def tearDown(self):
        self.tmp.cleanup()

    def git(self, *args):
        return subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@t", *args], cwd=self.repo,
                              check=True, capture_output=True, text=True, env=self.env).stdout.strip()

    def write(self, rel, body):
        path = self.repo / rel
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(body)

    def commit(self, msg):
        self.git("add", "-A")
        self.git("commit", "-q", "-m", msg)

    def master_here(self, ref="refs/remotes/origin/master"):
        self.git("update-ref", ref, "HEAD")

    def run_dry(self, *args, **env):
        res = subprocess.run(["bash", "scripts/precheck.sh", *args], cwd=self.repo, capture_output=True, text=True,
                             env={**self.env, "PRECHECK_DRY_RUN": "1", **env})
        steps = [line.split()[-1] for line in res.stdout.splitlines() if line.strip().startswith("would run")]
        return res.returncode, steps, res.stdout + res.stderr

    def test_no_master_ref_checks_nothing(self):
        code, steps, out = self.run_dry()
        self.assertEqual(code, 2, out)
        self.assertEqual(steps, [])
        self.assertIn("nothing checked", out)

    def test_go_change_selects_go_checks(self):
        self.master_here()
        self.write("internal/a/a.go", "package a\n\nvar X = 1\n")
        self.write("internal/server/api/h.go", "package api\n")
        self.commit("go")
        code, steps, out = self.run_dry()
        self.assertEqual(code, 0, out)
        # The default compiles nothing: no budgets, vet, API conventions or route test.
        self.assertEqual(steps, ["time-policy", "gofmt", "goimports", "diff-check"])
        full = ["time-policy", "architecture", "gofmt", "goimports", "vet",
                "api-conventions", "route-docs", "diff-check"]
        code, steps, out = self.run_dry("--full")
        self.assertEqual(code, 0, out)
        self.assertEqual(steps, full)
        self.assertIn("precheck --full against", out)
        _, steps, out = self.run_dry(PRECHECK_FULL="1")
        self.assertEqual(steps, full, out)

    def test_unknown_argument_is_a_usage_error(self):
        self.master_here()
        code, steps, out = self.run_dry("--fast")
        self.assertEqual(code, 64, out)
        self.assertEqual(steps, [])
        self.assertIn("usage", out)

    def test_docs_and_ui_change(self):
        self.master_here()
        self.write("docs/a.md", "# a\n")
        self.write("ui/src/a.ts", "export {}\n")
        self.commit("docs ui")
        code, steps, out = self.run_dry()
        self.assertEqual(code, 0, out)
        self.assertEqual(steps, ["time-policy", "ui-architecture", "i18n",
                                 "doc-links", "translations", "diff-check"])

    def test_deleted_go_file_runs_no_go_checks(self):
        self.master_here()
        self.git("rm", "-q", "internal/a/a.go")
        self.commit("rm")
        code, steps, out = self.run_dry()
        self.assertEqual(code, 0, out)
        self.assertEqual(steps, ["time-policy", "diff-check"])
        _, steps, out = self.run_dry("--full")
        self.assertEqual(steps, ["time-policy", "architecture", "diff-check"], out)

    def test_hook_change_runs_ci_checks(self):
        self.master_here()
        self.write("scripts/githooks/pre-push", "#!/bin/sh\n")
        self.commit("hook")
        _, steps, _ = self.run_dry()
        self.assertIn("ci-yaml", steps)

    def test_base_order_prefers_explicit_then_github(self):
        self.master_here("refs/remotes/origin/master")
        self.write("docs/a.md", "# a\n")
        self.commit("docs")
        self.master_here("refs/remotes/github/master")  # github/master already holds the change
        _, steps, out = self.run_dry()
        self.assertEqual(steps, ["time-policy", "diff-check"], out)
        _, steps, out = self.run_dry(PRECHECK_BASE="origin/master")
        self.assertIn("doc-links", steps, out)

    def stub_script(self, rel, code):
        path = self.repo / rel
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(f"#!/bin/sh\necho stub {rel}\nexit {code}\n")
        path.chmod(0o755)

    def run_real(self, *args):
        res = subprocess.run(["bash", "scripts/precheck.sh", *args], cwd=self.repo, capture_output=True, text=True,
                             env=self.env)
        return res.returncode, res.stdout + res.stderr

    def test_exit_3_of_an_unmarked_step_fails(self):
        self.stub_script("scripts/check_time_policy.sh", 3)
        self.stub_script("scripts/check_architecture.sh", 0)
        self.commit("stubs")
        self.master_here()
        code, out = self.run_real("--full")
        self.assertEqual(code, 1, out)
        self.assertRegex(out, r"FAIL\s+time-policy")
        self.assertRegex(out, r"ok\s+architecture")

    def test_all_steps_pass(self):
        self.stub_script("scripts/check_time_policy.sh", 0)
        self.stub_script("scripts/check_architecture.sh", 0)
        self.commit("stubs")
        self.master_here()
        code, out = self.run_real("--full")
        self.assertEqual(code, 0, out)
        self.assertIn("precheck: ok", out)
        self.assertRegex(out, r"ok\s+architecture")
        # The default leaves the architecture budgets to --full and CI.
        code, out = self.run_real()
        self.assertEqual(code, 0, out)
        self.assertNotIn("architecture", out)

    def test_many_changed_files_still_match(self):
        self.master_here()
        for i in range(3000):
            self.write(f"internal/z/f{i:04d}_with_a_long_name_to_fill_the_pipe.txt", "x\n")
        self.write("ui/src/zz.ts", "export {}\n")
        self.commit("many")
        _, steps, out = self.run_dry()
        self.assertIn("ui-architecture", steps, out)


if __name__ == "__main__":
    unittest.main()
