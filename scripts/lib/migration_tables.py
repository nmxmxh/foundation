#!/usr/bin/env python3
"""Print the tables that a project's migrations create, one name per line.

Usage: migration_tables.py <project> [--head]

--head reads the committed migrations instead of the working tree.
"""

import re
import subprocess
import sys
from pathlib import Path

COMMENTS = re.compile(r"--[^\n]*|/\*.*?\*/", re.S)
CREATE = re.compile(
    r"\bcreate\s+(?:unlogged\s+)?table\s+(?:if\s+not\s+exists\s+)?((?:\"[^\"]+\"|\w+)(?:\s*\.\s*(?:\"[^\"]+\"|\w+))?)",
    re.I,
)


def tables(sql):
    for name in CREATE.findall(COMMENTS.sub(" ", sql)):
        name = re.sub(r"[\s\"]", "", name).lower()
        yield name.removeprefix("public.")


def git(project, *args):
    return subprocess.run(["git", "-C", str(project), *args], capture_output=True, check=False).stdout.decode("utf-8", "replace")


def main():
    project = Path(sys.argv[1])
    found = set()
    if "--head" in sys.argv[2:]:
        for path in git(project, "ls-tree", "--name-only", "HEAD", "migrations/").splitlines():
            if path.endswith(".up.sql"):
                found.update(tables(git(project, "show", f"HEAD:./{path}")))
    else:
        for path in sorted((project / "migrations").glob("*.up.sql")):
            found.update(tables(path.read_text(errors="replace")))
    print("\n".join(sorted(found)))


if __name__ == "__main__":
    main()
