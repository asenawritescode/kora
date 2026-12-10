#!/usr/bin/env python3
"""Reject implementation types from public Engine and SDK documentation."""

from __future__ import annotations

import subprocess
import sys


FORBIDDEN = ("internal/", "sql.", "*http.Request", "*http.Response", "*http.Client", "gin.", "gorm.")
PACKAGES = (("Engine contract", ("go", "doc", "-all", "./contract"), None),
            ("SDK management", ("go", "doc", "-all", "./management"), "sdk"),
            ("SDK tenant", ("go", "doc", "-all", "./tenant"), "sdk"))


def violations(name: str, output: str) -> list[str]:
    problems = []
    in_doer = False
    for line in output.splitlines():
        signature = line.strip()
        if signature.startswith("type "):
            in_doer = name.startswith("SDK ") and signature == "type Doer interface {"
        if in_doer and signature == "Do(*http.Request) (*http.Response, error)":
            continue
        if any(token in line for token in FORBIDDEN):
            problems.append(f"{name}: {signature}")
        if in_doer and signature == "}":
            in_doer = False
    return problems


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
