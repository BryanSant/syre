#!/usr/bin/env python3
"""Lay out fake signed release sites from a goreleaser snapshot, for the installer tests.

    make_releases.py DIST OUT

DIST is goreleaser's dist/ (`goreleaser release --snapshot --skip=before`). Each
directory below is a releases root, served over HTTP as SYRE_DOWNLOAD_URL, laid out
the way gs://jumpkick/syre/releases is (tools/release/): latest/LATEST, the signed
pointer, and <version>/ with the syre_* archives, SHA256SUMS and SHA256SUMS.sig.

  OUT/v1      version 99.0.0: the snapshot's archives
  OUT/v2      version 99.0.1: every syre/syred binary one byte longer, so installing
              v2 over v1 is an upgrade (trailing bytes don't stop an ELF, Mach-O or PE)
  OUT/bad     v1, with a validly signed SHA256SUMS that doesn't match the archives
  OUT/badsig  v1, with SHA256SUMS.sig made by another key
  OUT/old     a validly signed pointer to 0.0.1, below the installers' floor
  OUT/empty   nothing published yet: no latest/LATEST

The release key is a throwaway RSA-3072 key made here: every root gets copies of
hosting/public/install.sh and install.ps1 that trust it instead of JumpKick's (the
only change to them), and the test drivers (install-sh-test.sh) sit at OUT/ so a clean
container can fetch them. Needs openssl.
"""

import base64
import hashlib
import io
import os
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import time
import zipfile

ARCHIVE = re.compile(r"^syre_([^_]+)_([a-z]+)_([a-z0-9]+)\.(tar\.gz|zip)$")
ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
HOSTED = os.path.join(ROOT, "hosting", "public")


def openssl(*args, data=None):
    return subprocess.run(["openssl", *args], input=data, check=True, capture_output=True).stdout


def sha256(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


class Key:
    def __init__(self, d, name):
        self.pem = os.path.join(d, name + ".pem")
        openssl("genpkey", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:3072", "-out", self.pem)
        self.spki = base64.b64encode(openssl("pkey", "-in", self.pem, "-pubout", "-outform", "DER")).decode()
        mod = openssl("rsa", "-in", self.pem, "-noout", "-modulus").decode().strip().split("=", 1)[1]
        self.modulus = base64.b64encode(bytes.fromhex(mod)).decode()

    def sign(self, data):
        """Base64 RSA/SHA-256 PKCS#1 v1.5 over data, as tools/release/publish.sh signs."""
        return base64.b64encode(openssl("dgst", "-sha256", "-sign", self.pem, data=data)).decode()


def write_installers(d, key):
    with open(os.path.join(HOSTED, "install.sh")) as f:
        sh = f.read()
    sh, n = re.subn(r'RELEASE_RSA_SPKI="[A-Za-z0-9+/=]+"', f'RELEASE_RSA_SPKI="{key.spki}"', sh)
    assert n == 1, "install.sh has no RELEASE_RSA_SPKI"
    with open(os.path.join(HOSTED, "install.ps1")) as f:
        ps = f.read()
    ps, n = re.subn(r"\$ReleaseRsaModulus = '[A-Za-z0-9+/=]+'", f"$ReleaseRsaModulus = '{key.modulus}'", ps)
    assert n == 1, "install.ps1 has no $ReleaseRsaModulus"
    with open(os.path.join(d, "install.sh"), "w", newline="\n") as f:
        f.write(sh)
    with open(os.path.join(d, "install.ps1"), "w", newline="\n") as f:
        f.write(ps)


def write_pointer(root, version, key):
    body = f"version {version}\nissued {int(time.time())}\n".encode()
    os.makedirs(os.path.join(root, "latest"), exist_ok=True)
    with open(os.path.join(root, "latest", "LATEST"), "wb") as f:
        f.write(body + f"signature {key.sign(body)}\n".encode())


def write_sums(d, key, sums=None, signer=None):
    names = sorted(n for n in os.listdir(d) if not n.startswith("SHA256SUMS"))
    text = "".join(f"{(sums or {}).get(n) or sha256(os.path.join(d, n))}  {n}\n" for n in names).encode()
    with open(os.path.join(d, "SHA256SUMS"), "wb") as f:
        f.write(text)
    with open(os.path.join(d, "SHA256SUMS.sig"), "w", newline="\n") as f:
        f.write((signer or key).sign(text) + "\n")


def is_binary(name):
    return os.path.basename(name) in ("syre", "syred", "syre.exe", "syred.exe")


def copy_tar(src, dst, bump):
    with tarfile.open(src, "r:gz") as tin, tarfile.open(dst, "w:gz") as tout:
        for m in tin.getmembers():
            data = tin.extractfile(m).read() if m.isfile() else None
            if bump and data is not None and is_binary(m.name):
                data += b"\0"
                m.size = len(data)
            tout.addfile(m, io.BytesIO(data) if data is not None else None)


def copy_zip(src, dst, bump):
    with zipfile.ZipFile(src) as zin, zipfile.ZipFile(dst, "w", zipfile.ZIP_DEFLATED) as zout:
        for info in zin.infolist():
            data = zin.read(info)
            if bump and is_binary(info.filename):
                data += b"\0"
            zout.writestr(info, data)


def release(root, version, archives, dist, key, bump=False):
    """root/<version>/ with the archives renamed to version; returns that directory."""
    d = os.path.join(root, version)
    os.makedirs(d)
    for n in archives:
        _, os_, arch, ext = ARCHIVE.match(n).groups()
        dst = os.path.join(d, f"syre_{version}_{os_}_{arch}.{ext}")
        if bump:
            (copy_zip if ext == "zip" else copy_tar)(os.path.join(dist, n), dst, True)
        else:
            shutil.copy(os.path.join(dist, n), dst)
    return d


def main(dist, out):
    archives = [n for n in sorted(os.listdir(dist)) if ARCHIVE.match(n)]
    if not archives:
        sys.exit(f"no syre_* archives in {dist}")
    shutil.rmtree(out, ignore_errors=True)
    with tempfile.TemporaryDirectory(prefix="syre-test-keys.", dir=os.environ.get("TMPDIR", "/var/tmp")) as keys:
        key, other = Key(keys, "release"), Key(keys, "other")
        roots = {n: os.path.join(out, n) for n in ("v1", "v2", "bad", "badsig", "old", "empty")}
        for r in roots.values():
            os.makedirs(r)
            write_installers(r, key)

        write_sums(release(roots["v1"], "99.0.0", archives, dist, key), key)
        write_pointer(roots["v1"], "99.0.0", key)

        write_sums(release(roots["v2"], "99.0.1", archives, dist, key, bump=True), key)
        write_pointer(roots["v2"], "99.0.1", key)

        d = release(roots["bad"], "99.0.0", archives, dist, key)
        write_sums(d, key, {n: "0" * 64 for n in os.listdir(d)})
        write_pointer(roots["bad"], "99.0.0", key)

        write_sums(release(roots["badsig"], "99.0.0", archives, dist, key), key, signer=other)
        write_pointer(roots["badsig"], "99.0.0", key)

        write_sums(release(roots["old"], "0.0.1", archives, dist, key), key)
        write_pointer(roots["old"], "0.0.1", key)

    shutil.copy(os.path.join(ROOT, "test", "install", "install-sh-test.sh"), out)
    print(f"releases in {out}: {', '.join(archives)} as 99.0.0 and 99.0.1")


if __name__ == "__main__":
    if len(sys.argv) != 3:
        sys.exit(__doc__)
    main(sys.argv[1], sys.argv[2])
