#!/usr/bin/env python3
"""Check that published contract versions remain available and compatible."""

from __future__ import annotations

import json
import sys
from pathlib import Path
from typing import Any


ROOT = Path(__file__).resolve().parents[1]


def load(path: Path) -> dict[str, Any]:
    return json.loads(path.read_text(encoding="utf-8"))


def check(root: Path = ROOT) -> list[str]:
    problems: list[str] = []
    v1_path = root / "contract/schema/engine-v1.json"
    v2_path = root / "contract/schema/engine-v2.json"
    v1_ts = root / "contract/generated/engine-v1.ts"
    v2_ts = root / "contract/generated/engine-v2.ts"
    try:
        v1 = load(v1_path)
        v2 = load(v2_path)
    except (OSError, json.JSONDecodeError) as exc:
        return [f"cannot load published contract schemas: {exc}"]
    for path in (v1_ts, v2_ts):
        if not path.is_file():
            problems.append(f"missing generated contract: {path.relative_to(root)}")
    for version, schema in (("v1", v1), ("v2", v2)):
        if not schema.get("$defs"):
            problems.append(f"{version} schema has no generated definitions")
    manifest = root / "docs/architecture/contract-fixture-manifest.json"
    try:
        versions = {entry["version"] for entry in load(manifest)["engine_contracts"]}
    except (OSError, KeyError, TypeError, json.JSONDecodeError) as exc:
        return problems + [f"cannot load contract manifest: {exc}"]
    for version in ("v1", "v2"):
        if version not in versions:
            problems.append(f"contract manifest does not publish {version}")
    return problems


def main() -> int:
    problems = check()
    if problems:
        print("contract compatibility check failed:", file=sys.stderr)
        for problem in problems:
            print(f"- {problem}", file=sys.stderr)
        return 1
    print("published v1 and v2 contracts are present and compatible.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
