#!/usr/bin/env python3
"""Reject implementation types from public Engine and SDK documentation."""

from __future__ import annotations

import subprocess
import sys


FORBIDDEN = ("internal/", "*sql.DB", "*sql.Tx", "*http.Request", "*http.Response", "gin.", "*gorm.")
PACKAGES = (("Engine contract", ("go", "doc", "-all", "./contract"), None),
            ("SDK management", ("go", "doc", "-all", "./management"), "sdk"),
            ("SDK tenant", ("go", "doc", "-all", "./tenant"), "sdk"))


def violations(name: str, output: str) -> list[str]:
    return [f"{name}: {line.strip()}" for line in output.splitlines() if any(token in line for token in FORBIDDEN)]


def main() -> int:
    problems = []
    for name, command, cwd in PACKAGES:
        completed = subprocess.run(command, cwd=cwd, capture_output=True, text=True, check=False)
        if completed.returncode:
            print(completed.stderr, file=sys.stderr, end="")
            return completed.returncode
        problems.extend(violations(name, completed.stdout))
    if problems:
        print("public API signature check failed:", file=sys.stderr)
        print("\n".join(f"- {problem}" for problem in problems), file=sys.stderr)
        return 1
    print("public Engine and SDK APIs expose no forbidden implementation types.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
