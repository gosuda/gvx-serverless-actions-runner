"""Verify the pinned upstream release without extracting or executing any files."""

import hashlib
import io
from pathlib import Path
import re
import stat
import tarfile
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, build_opener
import zipfile

TARGETS = ("linux-amd64", "linux-arm64", "darwin-arm64", "windows-amd64", "windows-arm64")


class GitHubRedirects(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        url = urlsplit(newurl)
        if url.scheme != "https" or url.netloc not in (
            "github.com",
            "release-assets.githubusercontent.com",
            "objects.githubusercontent.com",
        ):
            raise ValueError("Unexpected release download redirect")
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def download(url):
    print(f"Checking {url.rsplit('/', 1)[-1]}", flush=True)
    with build_opener(GitHubRedirects).open(url, timeout=60) as response:
        return response.read()


def members(data, windows):
    if windows:
        with zipfile.ZipFile(io.BytesIO(data)) as archive:
            for entry in archive.infolist():
                kind = stat.S_IFMT(entry.external_attr >> 16)
                yield entry.filename.replace("\\", "/"), kind in (0, stat.S_IFREG) and entry.file_size > 0
    else:
        with tarfile.open(fileobj=io.BytesIO(data), mode="r:gz") as archive:
            for entry in archive:
                yield entry.name, entry.isfile() and entry.size > 0


def verify_release(version, fetch):
    if not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+(?:[-+][a-zA-Z0-9.+-]+)?", version):
        raise ValueError("Invalid RUNGVX_VERSION")
    base = f"https://github.com/gfire-sigs/gvx/releases/download/{version}/"
    sums = fetch(base + "SHA256SUMS").decode().splitlines()

    for target in TARGETS:
        windows = target.startswith("windows-")
        root = f"rungvx-{version}-{target}"
        asset = root + (".zip" if windows else ".tar.gz")
        expected = root + ("/rungvx.exe" if windows else "/rungvx")
        pattern = re.compile(r"([a-fA-F0-9]{64})\s+\*?" + re.escape(asset))
        hashes = [match[1].lower() for line in sums if (match := pattern.fullmatch(line))]
        if len(hashes) != 1:
            raise ValueError(f"Expected one checksum for {asset}")
        data = fetch(base + asset)
        if hashlib.sha256(data).hexdigest() != hashes[0]:
            raise ValueError(f"Checksum mismatch for {asset}")

        matches = []
        for path, regular in members(data, windows):
            if path.startswith("/") or ".." in path.split("/") or "\\" in path or ":" in path:
                raise ValueError(f"Unsafe archive path in {asset}")
            if windows:
                # Expand-Binary compares ZIP paths case-insensitively. Count all
                # such entries, while requiring the canonical release spelling.
                if path.casefold() == expected.casefold():
                    matches.append(path == expected and regular)
            elif path in (expected, "./" + expected):
                matches.append(regular)
        if matches != [True]:
            raise ValueError(f"Expected exactly one nonempty file at archive path {expected}")


if __name__ == "__main__":
    pin = Path(__file__).resolve().parents[1] / "RUNGVX_VERSION"
    version = pin.read_text(encoding="ascii").removesuffix("\n")
    verify_release(version, download)
    print(f"Verified {version} for {', '.join(TARGETS)}")
