import importlib.util
import json
import tempfile
import unittest
from pathlib import Path


SCRIPT = Path(__file__).with_name("check-contract-compatibility.py")
SPEC = importlib.util.spec_from_file_location("contract_compatibility", SCRIPT)
assert SPEC is not None and SPEC.loader is not None
compatibility = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(compatibility)


class ContractCompatibilityTests(unittest.TestCase):
    def write_fixture(self, v1_defs, v2_defs, versions=("v1", "v2")):
        root = Path(tempfile.mkdtemp())
        (root / "contract/schema").mkdir(parents=True)
        (root / "contract/generated").mkdir(parents=True)
        (root / "docs/architecture").mkdir(parents=True)
        for version, defs in (("v1", v1_defs), ("v2", v2_defs)):
            (root / f"contract/schema/engine-{version}.json").write_text(json.dumps({"$defs": {name: {} for name in defs}}))
            (root / f"contract/generated/engine-{version}.ts").write_text("export {}\n")
        (root / "docs/architecture/contract-fixture-manifest.json").write_text(
            json.dumps({"engine_contracts": [{"version": version} for version in versions]})
        )
        return root

    def test_accepts_published_compatible_versions(self):
        root = self.write_fixture(("Shared",), ("Shared", "Added"))
        self.assertEqual(compatibility.check(root), [])

    def test_rejects_empty_schema(self):
        root = self.write_fixture((), ("Shared",))
        self.assertEqual(compatibility.check(root), ["v1 schema has no generated definitions"])

    def test_rejects_missing_published_version(self):
        root = self.write_fixture(("Shared",), ("Shared",), versions=("v2",))
        self.assertEqual(compatibility.check(root), ["contract manifest does not publish v1"])


if __name__ == "__main__":
    unittest.main()
