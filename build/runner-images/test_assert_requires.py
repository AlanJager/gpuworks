"""Stdlib-only tests of the systemone check in shared/assert_requires.sh.

The script runs against a fake site directory on PYTHONPATH that stands in for the image's
Python stack, so no torch or transformers install is needed.
"""
import os
from pathlib import Path
import subprocess
import tempfile
import textwrap
import unittest

HERE = Path(__file__).parent
SCRIPT = HERE / "shared" / "assert_requires.sh"

VERSIONS = {"torch": "2.9.1", "transformers": "5.14.1", "laya": "0.4.31"}

# Module path -> source of a fake stack that satisfies every systemone consumer.
COMPLETE_STACK = {
    "transformers/__init__.py": """
        class AutoProcessor: pass
        class AutoTokenizer: pass
        class Qwen3_5ForConditionalGeneration: pass
        class PreTrainedModel: pass
    """,
    "transformers/utils/__init__.py": "class ModelOutput: pass\n",
    "transformers/models/__init__.py": "",
    "transformers/models/qwen3_5/__init__.py": "",
    "transformers/models/qwen3_5/modeling_qwen3_5.py": "class Qwen3_5TextModel: pass\n",
    "transformers/models/qwen3_5_moe/__init__.py": "",
    "transformers/models/qwen3_5_moe/modeling_qwen3_5_moe.py": """
        class Qwen3_5MoeTextModel: pass
        class Qwen3_5MoeForCausalLM: pass
    """,
    "PIL/__init__.py": "",
    "laya/__init__.py": "def load(*args, **kwargs): pass\n",
    "laya/agent.py": "",
}

JEV_TINY = ("transformers.models.qwen3_5.modeling_qwen3_5:Qwen3_5TextModel",
            "transformers.models.qwen3_5_moe.modeling_qwen3_5_moe:Qwen3_5MoeTextModel")
JEV_35B = ("transformers.models.qwen3_5.modeling_qwen3_5:Qwen3_5TextModel",
           "transformers.models.qwen3_5_moe.modeling_qwen3_5_moe:Qwen3_5MoeForCausalLM")
JEV_SHARED = ("transformers:PreTrainedModel", "transformers.utils:ModelOutput")


class SystemoneCheckTest(unittest.TestCase):
    def setUp(self):
        self.fresh_site()

    def fresh_site(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.site = Path(tmp.name)
        for rel, src in COMPLETE_STACK.items():
            self.write(rel, src)
        for name, version in VERSIONS.items():
            meta = self.site / f"{name}-{version}.dist-info" / "METADATA"
            meta.parent.mkdir(parents=True)
            meta.write_text(f"Metadata-Version: 2.1\nName: {name}\nVersion: {version}\n")

    def write(self, rel, src):
        path = self.site / rel
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(textwrap.dedent(src))

    def drop_class(self, module, cls):
        rel = module.replace(".", "/")
        path = self.site / rel / "__init__.py"
        if not path.exists():
            path = self.site / (rel + ".py")
        src = path.read_text()
        line = f"class {cls}: pass"
        self.assertIn(line, src, f"fixture has no {cls} in {path}")
        path.write_text(src.replace(line, "pass"))

    def run_check(self):
        env = {
            "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
            "HOME": str(self.site),
            "PYTHONPATH": str(self.site),
            "PYTHONNOUSERSITE": "1",
            "PYTHONDONTWRITEBYTECODE": "1",
            "REQUIRES": "systemone",
            "ENGINE": "systemone",
            "TORCH_VERSION": VERSIONS["torch"],
            "TRANSFORMERS_VERSION": VERSIONS["transformers"],
            "LAYA_VERSION": VERSIONS["laya"],
        }
        return subprocess.run(["bash", str(SCRIPT)], env=env, capture_output=True, text=True, timeout=120)

    def jev_failures(self, stderr):
        return sorted(line.strip() for line in stderr.splitlines() if "Qwen-Audio-Jev needs" in line)

    def test_complete_stack_passes(self):
        result = self.run_check()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("assert_requires OK", result.stdout)

    def test_each_class_jev_imports_is_required(self):
        for entry in sorted(set(JEV_TINY + JEV_35B + JEV_SHARED)):
            module, cls = entry.split(":")
            with self.subTest(entry=entry):
                self.fresh_site()
                self.drop_class(module, cls)
                result = self.run_check()
                self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
                self.assertEqual(self.jev_failures(result.stderr), [
                    f"- systemone: Qwen-Audio-Jev needs 'from {module} import {cls}', "
                    f"which transformers {VERSIONS['transformers']} cannot satisfy"])

    def test_jev_classes_must_come_from_the_module_paths_modeling_jev_uses(self):
        # A transformers release that keeps the class but moves it (here: only re-exported at
        # the top level) still breaks modeling_jev.py, which imports from the modeling module.
        self.drop_class("transformers.models.qwen3_5_moe.modeling_qwen3_5_moe", "Qwen3_5MoeTextModel")
        self.write("transformers/__init__.py", textwrap.dedent(COMPLETE_STACK["transformers/__init__.py"])
                   + "class Qwen3_5MoeTextModel: pass\n")
        result = self.run_check()
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        self.assertEqual(self.jev_failures(result.stderr), [
            "- systemone: Qwen-Audio-Jev needs 'from transformers.models.qwen3_5_moe.modeling_qwen3_5_moe "
            f"import Qwen3_5MoeTextModel', which transformers {VERSIONS['transformers']} cannot satisfy"])

    def test_missing_qwen3_5_moe_package_names_every_class_from_it(self):
        for rel in ("modeling_qwen3_5_moe.py", "__init__.py"):
            (self.site / "transformers/models/qwen3_5_moe" / rel).unlink()
        (self.site / "transformers/models/qwen3_5_moe").rmdir()
        result = self.run_check()
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        failures = self.jev_failures(result.stderr)
        self.assertEqual(len(failures), 2, failures)
        self.assertIn("import Qwen3_5MoeTextModel'", failures[1])
        self.assertIn("import Qwen3_5MoeForCausalLM'", failures[0])


if __name__ == "__main__":
    unittest.main()
