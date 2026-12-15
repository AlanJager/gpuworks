import unittest
from pathlib import Path

import generate_openapi


class GenerateOpenAPITest(unittest.TestCase):
    def test_parses_zh_and_en_api_reference_consistently(self):
        root = Path(__file__).resolve().parents[1]
        zh_spec = generate_openapi.parse_api_markdown(
            (root / "docs" / "reference" / "api.md").read_text(encoding="utf-8"),
            language="zh",
        )
        en_spec = generate_openapi.parse_api_markdown(
            (root / "docs-en" / "reference" / "api.md").read_text(encoding="utf-8"),
            language="en",
        )
        zh_ops = sum(len(ops) for ops in zh_spec["paths"].values())
        en_ops = sum(len(ops) for ops in en_spec["paths"].values())
        self.assertGreater(zh_ops, 450)
        self.assertGreater(en_ops, 450)
        self.assertIn("/api/v1/auth/login", zh_spec["paths"])
        self.assertIn("post", zh_spec["paths"]["/api/v1/auth/login"])
        self.assertIn("/api/v1/auth/login", en_spec["paths"])
        self.assertIn("/api/v1/deployments/{id}", zh_spec["paths"])
        deploy_get = zh_spec["paths"]["/api/v1/deployments/{id}"]["get"]
        self.assertEqual([p["name"] for p in deploy_get["parameters"]], ["id"])


if __name__ == "__main__":
    unittest.main()
