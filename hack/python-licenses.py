#!/usr/bin/env python3
"""Copy the license files of every installed Python distribution.

Run it with the interpreter of the environment to inspect (e.g. the sidecar
venv). For each distribution, the files shipped in its ``.dist-info``
directory that look like licenses (PEP 639 ``licenses/`` subdirectory, or
LICENSE/COPYING/NOTICE/AUTHORS files) are copied to ``<output>/<name>/``.
Distributions shipping no license file get a ``LICENSE.metadata`` file with
the license declared in their metadata, and are reported on stderr.

Usage: python-licenses.py <output-dir>
"""

import re
import shutil
import sys
from importlib.metadata import distributions
from pathlib import Path

LICENSE_RE = re.compile(r"^(LICEN[CS]E|COPYING|NOTICE|AUTHORS)", re.IGNORECASE)


def license_files(dist):
    for f in dist.files or []:
        parts = f.parts
        if not parts or not parts[0].endswith(".dist-info"):
            continue
        if len(parts) > 2 and parts[1] == "licenses":
            yield f, Path(*parts[2:])
        elif len(parts) == 2 and LICENSE_RE.match(parts[1]):
            yield f, Path(parts[1])


def main():
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    output = Path(sys.argv[1])
    missing = []
    for dist in sorted(distributions(), key=lambda d: d.metadata["Name"].lower()):
        name = re.sub(r"[-_.]+", "-", dist.metadata["Name"]).lower()
        dest = output / name
        found = False
        for src, rel in license_files(dist):
            target = dest / rel
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(dist.locate_file(src), target)
            found = True
        if not found:
            declared = (
                dist.metadata.get("License-Expression")
                or dist.metadata.get("License")
                or "UNKNOWN"
            )
            dest.mkdir(parents=True, exist_ok=True)
            (dest / "LICENSE.metadata").write_text(
                f"{dist.metadata['Name']} {dist.version}\nLicense: {declared}\n"
            )
            missing.append(name)
    if missing:
        print(
            "WARNING: no license file shipped by: " + ", ".join(missing),
            file=sys.stderr,
        )


if __name__ == "__main__":
    main()
