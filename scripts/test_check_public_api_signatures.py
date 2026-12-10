import importlib.util
import unittest
from pathlib import Path


SCRIPT = Path(__file__).with_name("check-public-api-signatures.py")
SPEC = importlib.util.spec_from_file_location("public_api_signatures", SCRIPT)
assert SPEC is not None and SPEC.loader is not None
checker = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(checker)


class PublicAPISignatureTests(unittest.TestCase):
    def test_accepts_contract_types(self):
        self.assertEqual(checker.violations("contract", "func Append(ctx context.Context, event EventEnvelope) error"), [])

    def test_rejects_sql_and_framework_types(self):
        output = "func New(db *sql.DB, request *http.Request) error"
        self.assertEqual(len(checker.violations("contract", output)), 1)

    def test_rejects_internal_types(self):
        self.assertEqual(len(checker.violations("sdk", "type Client internal/service")), 1)


if __name__ == "__main__":
    unittest.main()
