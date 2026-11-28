#!/usr/bin/env python3
"""Lay out fake releases from a goreleaser snapshot, for the installer tests.

    make_releases.py DIST OUT

DIST is goreleaser's dist/ (`goreleaser release --snapshot --skip=before`). OUT gets
three release directories, each served over HTTP as SYRE_DOWNLOAD_URL:

  OUT/v1   the snapshot's syre_* archives, checksums.txt, install.sh and install.ps1
  OUT/v2   the same with every syre/syred binary one byte longer, so installing v2 over
           v1 is an upgrade (trailing bytes don't stop an ELF, Mach-O or PE binary)
  OUT/bad  v1's archives with a checksums.txt that doesn't match them

and the test drivers (install-sh-test.sh) at OUT/, so a clean container can fetch them.
"""

import hashlib
import io
import os
import re
import shutil
import sys
import tarfile
import zipfile

ARCHIVE = re.compile(r"^syre_[^_]+_[a-z]+_[a-z0-9]+\.(tar\.gz|zip)$")
ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))


def sha256(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def write_checksums(d, sums=None):
    names = sorted(n for n in os.listdir(d) if n != "checksums.txt")
    with open(os.path.join(d, "checksums.txt"), "w", newline="\n") as f:
        for n in names:
            f.write(f"{(sums or {}).get(n) or sha256(os.path.join(d, n))}  {n}\n")


def is_binary(name):
    return os.path.basename(name) in ("syre", "syred", "syre.exe", "syred.exe")


def bump_tar(src, dst):
    with tarfile.open(src, "r:gz") as tin, tarfile.open(dst, "w:gz") as tout:
        for m in tin.getmembers():
            data = tin.extractfile(m).read() if m.isfile() else None
            if data is not None and is_binary(m.name):
                data += b"\0"
                m.size = len(data)
            tout.addfile(m, io.BytesIO(data) if data is not None else None)


def bump_zip(src, dst):
    with zipfile.ZipFile(src) as zin, zipfile.ZipFile(dst, "w", zipfile.ZIP_DEFLATED) as zout:
        for info in zin.infolist():
            data = zin.read(info)
            if is_binary(info.filename):
                data += b"\0"
            zout.writestr(info, data)


def main(dist, out):
    archives = [n for n in sorted(os.listdir(dist)) if ARCHIVE.match(n)]
    if not archives:
        sys.exit(f"no syre_* archives in {dist}")
    shutil.rmtree(out, ignore_errors=True)
    v1, v2, bad = (os.path.join(out, n) for n in ("v1", "v2", "bad"))
    for d in (v1, v2, bad):
        os.makedirs(d)
        for script in ("install.sh", "install.ps1"):
            shutil.copy(os.path.join(ROOT, script), d)
    for n in archives:
        shutil.copy(os.path.join(dist, n), v1)
        shutil.copy(os.path.join(dist, n), bad)
        (bump_zip if n.endswith(".zip") else bump_tar)(os.path.join(dist, n), os.path.join(v2, n))
    shutil.copy(os.path.join(ROOT, "test", "install", "install-sh-test.sh"), out)
    write_checksums(v1)
    write_checksums(v2)
    write_checksums(bad, {n: "0" * 64 for n in archives})
    print(f"releases in {out}: {', '.join(archives)}")


if __name__ == "__main__":
    if len(sys.argv) != 3:
        sys.exit(__doc__)
    main(sys.argv[1], sys.argv[2])
