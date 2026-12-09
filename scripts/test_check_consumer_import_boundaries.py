import importlib.util
import unittest
from pathlib import Path


SCRIPT = Path(__file__).with_name("check-consumer-import-boundaries.py")
SPEC = importlib.util.spec_from_file_location("consumer_boundaries", SCRIPT)
assert SPEC is not None and SPEC.loader is not None
boundaries = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(boundaries)


class ConsumerImportBoundaryTests(unittest.TestCase):
    def test_accepts_public_seams_for_each_consumer(self):
        graph = {
            "edges": [
                {
                    "from_module": module,
                    "kind": "production",
                    "from": f"example/{module}",
                    "to": f"{boundaries.ENGINE_PREFIX}{seam}",
                }
                for module, seams in boundaries.PUBLIC_SEAMS.items()
                for seam in seams
            ]
        }
        self.assertEqual(boundaries.check(graph), [])

    def test_rejects_private_engine_package(self):
        graph = {
            "edges": [
                {
                    "from_module": "cloud",
                    "kind": "production",
                    "from": "example/cloud",
                    "to": f"{boundaries.ENGINE_PREFIX}internal/engine",
                }
            ]
        }
        self.assertEqual(
            boundaries.check(graph),
            [
                "forbidden cloud production import: "
                "example/cloud -> Engine internal/engine"
            ],
        )

    def test_checks_test_edges_too(self):
        graph = {
            "edges": [
                {
                    "from_module": "engine-sdk",
                    "kind": "test",
                    "from": "example/sdk",
                    "to": f"{boundaries.ENGINE_PREFIX}api",
                }
            ]
        }
        self.assertEqual(
            boundaries.check(graph),
            ["forbidden engine-sdk test import: example/sdk -> Engine api"],
        )


if __name__ == "__main__":
    unittest.main()
