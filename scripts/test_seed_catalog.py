"""Build-input contracts. Git and the shell wrapper are real; the Go driver
reports the date it was given and the manifest its compiler would read.
"""

from datetime import datetime
import os
from pathlib import Path
import select
import subprocess
import tempfile
import unittest


SCRIPT = Path(__file__).with_name("seed_catalog.sh").resolve()
CATALOG = Path("internal/server/inferencecatalog/seed/catalog")
IMAGE_SEED = Path("internal/server/imagecatalog/catalog-seed.json")
UNSTAMPED = '{"catalog_version": "unstamped"}'
FIRST = "2026-11-20T01:02:03+00:00"
SECOND = "2026-11-21T04:05:06+00:00"
GO_DRIVER = """#!/usr/bin/env python3
import json, os, sys
from pathlib import Path
if sys.argv[1] == "run" and sys.argv[2] == "./cmd/gpuworks-image-manifest":
    seed = Path(sys.argv[sys.argv.index("-stamp") + 1]).read_text().strip()
    print("stamped", sys.argv[sys.argv.index("-date") + 1], seed)
elif sys.argv[1] == "run":
    print(sys.argv[sys.argv.index("--published-at") + 1])
elif sys.argv[1] == "build":
    if os.environ.get("PAUSE_COMPILER"):
        print("ready", flush=True)
        assert input() == "continue"
    overlay = Path(sys.argv[2].removeprefix("-overlay="))
    mapping = json.loads(overlay.read_text())["Replace"]
    name = "internal/server/inferencecatalog/seed/release-manifest.yaml"
    if os.environ.get("SHOW_IMAGE_SEED"):
        name = "internal/server/imagecatalog/catalog-seed.json"
    print(Path(mapping[name]).read_text().strip())
else:
    raise SystemExit(2)
"""


class SeedCatalogBuildTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        go = self.root / "go-driver"
        go.write_text(GO_DRIVER)
        go.chmod(0o755)
        self.env = dict(os.environ, GO=str(go))
        for name in ("SEED_CATALOG_MANIFEST", "SEED_CATALOG_PUBLISHED_AT", "SEED_IMAGE_CATALOG",
                     "SEED_IMAGE_CATALOG_PUBLISHED_AT", "PAUSE_COMPILER", "SHOW_IMAGE_SEED"):
            self.env.pop(name, None)
        # Builds below run outside any repository, as from a source archive.
        self.write_image_seed(self.root)

    @staticmethod
    def write_image_seed(root, body=UNSTAMPED):
        (root / IMAGE_SEED).parent.mkdir(parents=True, exist_ok=True)
        (root / IMAGE_SEED).write_text(body + "\n")

    def git(self, cwd, *args, date=FIRST):
        subprocess.run(["git", "-c", "user.name=Seed Test", "-c", "user.email=seed@example.invalid",
                        "-c", "commit.gpgsign=false", *args], cwd=cwd, check=True, capture_output=True,
                       env=dict(self.env, GIT_AUTHOR_DATE=date, GIT_COMMITTER_DATE=date))

    def invoke(self, cwd, action, **env):
        return subprocess.run([SCRIPT, action], cwd=cwd, text=True, capture_output=True,
                              timeout=20, env=dict(self.env, **env))

    def assert_manifest_date(self, cwd, expected, **env):
        result = self.invoke(cwd, "manifest", **env)
        self.assertEqual(result.returncode, 0, result.stderr)
        timestamp_format = "%Y-%m-%dT%H:%M:%S%z"
        self.assertEqual(datetime.strptime(result.stdout.strip(), timestamp_format),
                         datetime.strptime(expected, timestamp_format))

    def test_shallow_boundary_needs_history_or_explicit_date(self):
        repo = self.root / "repo"
        (repo / CATALOG).mkdir(parents=True)
        (repo / CATALOG / "manifest.yaml").write_text("schema_version: 3\n")
        self.git(repo, "init", "-q")
        self.git(repo, "add", ".")
        self.git(repo, "commit", "-qm", "catalog")
        self.git(repo, "commit", "--allow-empty", "-qm", "unrelated", date=SECOND)
        self.assert_manifest_date(repo, FIRST)
        shallow = self.root / "shallow"
        self.git(self.root, "clone", "--depth=1", repo.as_uri(), str(shallow))
        refused = self.invoke(shallow, "manifest")
        self.assertNotEqual(refused.returncode, 0)
        self.assertIn("SEED_CATALOG_PUBLISHED_AT", refused.stderr)
        self.assert_manifest_date(shallow, FIRST, SEED_CATALOG_PUBLISHED_AT=FIRST)
        self.git(shallow, "fetch", "--unshallow")
        self.assert_manifest_date(shallow, FIRST)

    def test_shallow_clone_with_a_visible_catalog_change_uses_its_date(self):
        repo = self.root / "repo"
        (repo / CATALOG).mkdir(parents=True)
        self.git(repo, "init", "-q")
        self.git(repo, "commit", "--allow-empty", "-qm", "initial")
        self.git(repo, "commit", "--allow-empty", "-qm", "boundary")
        (repo / CATALOG / "manifest.yaml").write_text("schema_version: 3\n")
        self.git(repo, "add", ".")
        self.git(repo, "commit", "-qm", "add catalog", date=SECOND)
        shallow = self.root / "shallow"
        self.git(self.root, "clone", "--depth=2", repo.as_uri(), str(shallow))
        self.assert_manifest_date(shallow, SECOND)

    def test_replaying_a_catalog_change_keeps_its_publication_time(self):
        repo = self.root / "repo"
        (repo / CATALOG).mkdir(parents=True)
        self.git(repo, "init", "-q")
        self.git(repo, "commit", "--allow-empty", "-qm", "initial")
        self.git(repo, "branch", "-M", "release")
        self.git(repo, "checkout", "-qb", "templates")
        (repo / CATALOG / "manifest.yaml").write_text("schema_version: 3\n")
        self.git(repo, "add", ".")
        self.git(repo, "commit", "-qm", "catalog", date=FIRST)
        self.assert_manifest_date(repo, FIRST)

        self.git(repo, "checkout", "-q", "release")
        self.git(repo, "commit", "--allow-empty", "-qm", "unrelated release change", date=SECOND)
        self.git(repo, "checkout", "-qb", "backport")
        self.git(repo, "cherry-pick", "templates", date=SECOND)
        with self.subTest("cherry-pick"):
            self.assert_manifest_date(repo, FIRST)
        self.git(repo, "checkout", "-q", "templates")
        self.git(repo, "rebase", "release", date=SECOND)
        with self.subTest("rebase"):
            self.assert_manifest_date(repo, FIRST)

    def test_build_rejects_an_invalid_supplied_manifest(self):
        empty = self.root / "provided.yaml"
        empty.touch()
        for path, reason in [(empty, "empty seed manifest"), (self.root / "missing.yaml", "readable file")]:
            with self.subTest(path=path):
                result = self.invoke(self.root, "build", SEED_CATALOG_MANIFEST=str(path))
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("SEED_CATALOG_MANIFEST", result.stderr)
                self.assertIn(str(path), result.stderr)
                self.assertIn(reason, result.stderr)

    def image_repo(self):
        """A repository whose image seed last changed at FIRST, then not again."""
        repo = self.root / "repo"
        self.write_image_seed(repo)
        self.git(repo, "init", "-q")
        self.git(repo, "add", ".")
        self.git(repo, "commit", "-qm", "image seed")
        self.git(repo, "commit", "--allow-empty", "-qm", "unrelated", date=SECOND)
        return repo

    def test_images_are_stamped_for_the_last_change_of_the_seed(self):
        repo = self.image_repo()
        result = self.invoke(repo, "images")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.strip(), f"stamped {FIRST} {UNSTAMPED}")

    def test_image_seed_at_a_shallow_boundary_needs_history_or_explicit_date(self):
        repo = self.image_repo()
        shallow = self.root / "shallow"
        self.git(self.root, "clone", "--depth=1", repo.as_uri(), str(shallow))
        refused = self.invoke(shallow, "images")
        self.assertNotEqual(refused.returncode, 0)
        self.assertIn("SEED_IMAGE_CATALOG_PUBLISHED_AT", refused.stderr)
        allowed = self.invoke(shallow, "images", SEED_IMAGE_CATALOG_PUBLISHED_AT=SECOND)
        self.assertEqual(allowed.returncode, 0, allowed.stderr)
        self.assertEqual(allowed.stdout.strip(), f"stamped {SECOND} {UNSTAMPED}")
        self.git(shallow, "fetch", "--unshallow")
        self.assertEqual(self.invoke(shallow, "images").stdout.strip(), f"stamped {FIRST} {UNSTAMPED}")

    def test_build_embeds_the_stamped_image_seed(self):
        repo = self.image_repo()
        result = self.invoke(repo, "build", SEED_CATALOG_PUBLISHED_AT=FIRST, SHOW_IMAGE_SEED="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.strip(), f"stamped {FIRST} {UNSTAMPED}")

    def test_build_embeds_a_supplied_image_seed_byte_for_byte(self):
        provided = self.root / "stamped.json"
        provided.write_text('{"catalog_version": "2026-11-20.0123abcd"}\n')
        result = self.invoke(self.root, "build", SEED_CATALOG_PUBLISHED_AT=FIRST,
                             SEED_IMAGE_CATALOG=str(provided), SHOW_IMAGE_SEED="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.strip(), provided.read_text().strip())

    def test_source_archive_build_embeds_the_unstamped_seed(self):
        result = self.invoke(self.root, "build", SHOW_IMAGE_SEED="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.strip(), UNSTAMPED)

    def test_build_rejects_an_invalid_supplied_image_seed(self):
        empty = self.root / "provided.json"
        empty.touch()
        for path, reason in [(empty, "empty image catalog seed"), (self.root / "missing.json", "readable file")]:
            with self.subTest(path=path):
                result = self.invoke(self.root, "build", SEED_CATALOG_PUBLISHED_AT=FIRST,
                                     SEED_IMAGE_CATALOG=str(path))
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("SEED_IMAGE_CATALOG", result.stderr)
                self.assertIn(str(path), result.stderr)
                self.assertIn(reason, result.stderr)

    def test_concurrent_builds_keep_their_own_manifest_until_compile_finishes(self):
        with subprocess.Popen([SCRIPT, "build"], cwd=self.root, text=True, stdin=subprocess.PIPE,
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                              env=dict(self.env, SEED_CATALOG_PUBLISHED_AT=FIRST, PAUSE_COMPILER="1")) as first:
            try:
                self.assertTrue(select.select([first.stdout], [], [], 20)[0], "compiler did not start")
                self.assertEqual(first.stdout.readline().strip(), "ready")
                second = self.invoke(self.root, "build", SEED_CATALOG_PUBLISHED_AT=SECOND)
                self.assertEqual(second.returncode, 0, second.stderr)
                self.assertEqual(second.stdout.strip(), SECOND)
                output, error = first.communicate("continue\n", timeout=20)
                self.assertEqual(first.returncode, 0, error)
                self.assertEqual(output.strip(), FIRST)
            finally:
                if first.poll() is None:
                    first.stdin.close()
                    first.wait(timeout=20)
        self.assertEqual(list((self.root / "bin").iterdir()), [])


if __name__ == "__main__":
    unittest.main()
