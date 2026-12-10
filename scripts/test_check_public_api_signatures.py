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

    def test_allows_http_types_only_on_doer_method(self):
        doer = "type Doer interface {\n Do(*http.Request) (*http.Response, error)\n}"
        self.assertEqual(checker.violations("SDK tenant", doer), [])
        self.assertEqual(checker.violations("SDK management", doer), [])
        self.assertEqual(len(checker.violations("SDK tenant", "type Sender interface {\n Do(*http.Request) (*http.Response, error)\n}")), 1)

    def test_rejects_forbidden_implementation_types_individually(self):
        for value in ("*http.Request", "*http.Response", "*http.Client", "*sql.DB", "*sql.Tx", "gin.Context", "*gorm.DB", "internal/service"):
            with self.subTest(value=value):
                self.assertTrue(checker.violations("SDK tenant", f"func Leak(value {value}) error"))



if __name__ == "__main__":
    unittest.main()
