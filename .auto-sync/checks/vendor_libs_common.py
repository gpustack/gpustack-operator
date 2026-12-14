"""Shared helpers for vendor-libs auto-sync preflight and verification scripts."""

from __future__ import annotations

import hashlib
import os
import re
import shutil
import struct
import subprocess
import tempfile
import urllib.parse
import urllib.request

ALLOWED_ASSET_HOSTS = frozenset(
    {
        "github.com",
        "api.github.com",
        "objects.githubusercontent.com",
        "release-assets.githubusercontent.com",
        "github-releases.githubusercontent.com",
    }
)

DT_NEEDED_RE = re.compile(r"\(NEEDED\)\s+Shared library:\s+\[([^\]]+)\]")


def validate_asset_url(url: str) -> None:
    """Reject any non-HTTPS URL or host outside the expected GitHub release asset domains."""
    parsed = urllib.parse.urlparse(url)
    if parsed.scheme != "https":
        raise RuntimeError(f"refusing non-https asset URL: {url}")
    host = (parsed.hostname or "").lower()
    if host not in ALLOWED_ASSET_HOSTS:
        raise RuntimeError(f"refusing asset URL with unexpected host {host!r}: {url}")


class _SafeAssetRedirectHandler(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):  # type: ignore[override]
        resolved = urllib.parse.urljoin(req.full_url, newurl)
        validate_asset_url(resolved)
        redirected = super().redirect_request(req, fp, code, msg, headers, resolved)
        if redirected is not None:
            new_host = (urllib.parse.urlparse(resolved).hostname or "").lower()
            if new_host != "api.github.com":
                redirected.remove_header("Authorization")
                redirected.remove_unredirected_header("Authorization")
        return redirected


def build_asset_opener() -> urllib.request.OpenerDirector:
    """Return an opener that validates HTTPS + GitHub asset hosts across every redirect hop."""
    return urllib.request.build_opener(_SafeAssetRedirectHandler())


def sha256_file(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as f:
        while True:
            chunk = f.read(65536)
            if not chunk:
                break
            h.update(chunk)
    return h.hexdigest()


def extract_deb(deb_path: str, dest_dir: str) -> None:
    """Extract a .deb archive using dpkg-deb or ar+tar (with optional zstd fallback)."""
    os.makedirs(dest_dir, exist_ok=True)
    dpkg_deb = shutil.which("dpkg-deb")
    if dpkg_deb:
        subprocess.run([dpkg_deb, "-x", deb_path, dest_dir], check=True)
        return
    ar_bin = shutil.which("ar")
    tar_bin = shutil.which("tar")
    if not ar_bin or not tar_bin:
        raise RuntimeError("neither dpkg-deb nor ar+tar is available to extract .deb")
    with tempfile.TemporaryDirectory(prefix="autosync-deb-ar-") as ar_tmp:
        subprocess.run([ar_bin, "x", os.path.abspath(deb_path)], cwd=ar_tmp, check=True)
        data_tars = sorted(fn for fn in os.listdir(ar_tmp) if fn.startswith("data.tar"))
        if not data_tars:
            raise RuntimeError(f"no data.tar* member found inside {os.path.basename(deb_path)}")
        data_tar = os.path.join(ar_tmp, data_tars[0])
        res = subprocess.run([tar_bin, "-xf", data_tar, "-C", dest_dir], capture_output=True, text=True)
        if res.returncode != 0 and data_tar.endswith(".zst"):
            zstd_bin = shutil.which("zstd")
            if zstd_bin:
                p1 = subprocess.Popen([zstd_bin, "-dc", data_tar], stdout=subprocess.PIPE)
                p2 = subprocess.Popen([tar_bin, "-xf", "-", "-C", dest_dir], stdin=p1.stdout)
                assert p1.stdout is not None
                p1.stdout.close()
                rc2 = p2.wait()
                rc1 = p1.wait()
                if rc1 == 0 and rc2 == 0:
                    return
            raise RuntimeError(f"tar extraction failed for {data_tar}: {res.stderr.strip()}")
        if res.returncode != 0:
            raise RuntimeError(f"tar extraction failed for {data_tar}: {res.stderr.strip()}")


def verify_elf_x86_64_so(so_path: str) -> tuple[bool, str]:
    """Verify the static ELF64 little-endian ET_DYN EM_X86_64 header without executing code."""
    with open(so_path, "rb") as f:
        hdr = f.read(20)
    if len(hdr) < 20:
        return False, "file too short for ELF header"
    if hdr[:4] != b"\x7fELF":
        return False, "invalid ELF magic"
    ei_class = hdr[4]
    ei_data = hdr[5]
    if ei_class != 2:
        return False, f"expected ELFCLASS64 (2), got {ei_class}"
    if ei_data != 1:
        return False, f"expected ELFDATA2LSB (1), got {ei_data}"
    e_type, e_machine = struct.unpack("<HH", hdr[16:20])
    if e_type != 3:
        return False, f"expected ET_DYN (3), got {e_type}"
    if e_machine != 62:
        return False, f"expected EM_X86_64 (62), got {e_machine}"
    return True, "ELF64 LSB ET_DYN EM_X86_64"


def read_dt_needed(so_path: str) -> list[str]:
    """Statically inspect DT_NEEDED entries using readelf -d without invoking the dynamic loader."""
    readelf = shutil.which("readelf")
    if not readelf:
        raise RuntimeError("readelf not found in PATH; cannot statically verify DT_NEEDED")
    res = subprocess.run([readelf, "-d", so_path], capture_output=True, text=True)
    if res.returncode != 0:
        raise RuntimeError(f"readelf -d failed for {so_path}: {res.stderr.strip()}")
    return DT_NEEDED_RE.findall(res.stdout)
