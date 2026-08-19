#!/usr/bin/env python3
"""Write the sync server version into the places the docs quote it.

Run by the publish workflow, so no document claims a version that is no longer
what the images contain.

    python3 .github/scripts/set-anki-version.py 26.08.1
"""
import pathlib
import re
import sys

VERSION = re.compile(r"\d+\.\d+(?:\.\d+)?")

# Anchored on the surrounding text rather than on the version alone: this file
# is full of version-shaped strings that must not move, alpine:3.20 and
# 0.0.0.0 among them.
RULES = [
    # Tag notation. The other `: in this file are :latest, :8080, :5000 and
    # :<version>, none of which look like a version.
    ("README.md", re.compile(r"(`:)" + VERSION.pattern)),
    ("README.md", re.compile(r"(?m)^(\| `ANKI_SERVER_VERSION`.*`)" + VERSION.pattern + r"(`)")),
    ("README.md", re.compile(r"(--build-arg ANKI_SERVER_VERSION=)" + VERSION.pattern)),
    (".env.example.full", re.compile(r"(?m)^(ANKI_SERVER_VERSION=)" + VERSION.pattern)),
]


def main(version: str) -> int:
    if not VERSION.fullmatch(version):
        print(f"not a version: {version}", file=sys.stderr)
        return 2

    changed = []
    for name, pattern in RULES:
        path = pathlib.Path(name)
        before = path.read_text(encoding="utf-8")
        after = pattern.sub(lambda m: "".join(m.groups()[:1]) + version + "".join(m.groups()[1:]), before)
        if after != before:
            path.write_text(after, encoding="utf-8", newline="\n")
            changed.append(name)

    print("updated:", ", ".join(sorted(set(changed))) if changed else "nothing to do")
    return 0


if __name__ == "__main__":
    if len(sys.argv) != 2:
        print(__doc__, file=sys.stderr)
        raise SystemExit(2)
    raise SystemExit(main(sys.argv[1]))
