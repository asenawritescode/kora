#!/usr/bin/env python3
"""Enforce that Engine consumers import only public Engine seams."""

from __future__ import annotations

import json
import sys
from pathlib import Path
from typing import Any


ENGINE_PREFIX = "github.com/asenawritescode/kora/"
PUBLIC_SEAMS = {
    "cloud": {"contract", "sdk/management"},
    "engine-sdk": {"contract"},
}


def check(graph: dict[str, Any]) -> list[str]:
    problems = []
    for edge in graph.get("edges", []):
        module = edge.get("from_module")
        target = edge.get("to", "")
        if module not in PUBLIC_SEAMS or not target.startswith(ENGINE_PREFIX):
            continue
        package = target.removeprefix(ENGINE_PREFIX)
        if package not in PUBLIC_SEAMS[module]:
            problems.append(
                f"forbidden {module} {edge.get('kind', 'unknown')} import: "
                f"{edge.get('from', '')} -> Engine {package}"
            )
    return sorted(problems)


def main() -> int:
    graph_path = Path(__file__).resolve().parents[1] / "docs/architecture/import-graph.json"
    try:
        graph = json.loads(graph_path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        print(f"cannot read architecture import graph {graph_path}: {exc}", file=sys.stderr)
        return 2
    problems = check(graph)
    if problems:
        print("Consumer-to-Engine import boundary check failed:", file=sys.stderr)
        for problem in problems:
            print(f"- {problem}", file=sys.stderr)
        return 1
    print("Engine consumers use only public import seams.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
