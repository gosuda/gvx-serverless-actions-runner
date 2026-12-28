"""Offline fixtures for the RUNGVX_VERSION pull request check."""

import hashlib
import io
from pathlib import Path
import tempfile
import unittest
import zipfile

from scripts.tests.install import TARGETS, archive
from scripts.verify_rungvx import GitHubRedirects, verify_release

VERSION = "v1.2.3"
BASE = f"https://github.com/gfire-sigs/gvx/releases/download/{VERSION}/"


class ReleaseTest(unittest.TestCase):
    def setUp(self):
        self.files = {}
        self.requests = []
        with tempfile.TemporaryDirectory() as folder:
            for system, arch in TARGETS:
                name = f"rungvx-{VERSION}-{system}-{arch}"
                path = Path(folder) / f"{name}.tar.gz"
                archive(path, f"{name}/rungvx", "")
                self.files[BASE + path.name] = path.read_bytes()
        for arch in ("amd64", "arm64"):
            name = f"rungvx-{VERSION}-windows-{arch}"
            buffer = io.BytesIO()
            with zipfile.ZipFile(buffer, "w") as z:
                z.writestr(f"{name}/rungvx.exe", b"windows fixture")
            self.files[BASE + name + ".zip"] = buffer.getvalue()
        self.sums = self.checksums()

    def checksums(self):
        return "".join(
            f"{hashlib.sha256(data).hexdigest()}  {url.split('/')[-1]}\n" for url, data in self.files.items()
        ).encode()

    def fetch(self, url):
        self.requests.append(url)
        if url == BASE + "SHA256SUMS":
            return self.sums
        if url not in self.files:
            raise FileNotFoundError(url)
        return self.files[url]

    def test_official_assets(self):
        verify_release(VERSION, self.fetch)
        self.assertCountEqual(self.requests, [BASE + "SHA256SUMS", *self.files])

    def test_missing_or_changed_archive(self):
        for url, contents in list(self.files.items()):
            with self.subTest(missing=url):
                del self.files[url]
                with self.assertRaises(FileNotFoundError):
                    verify_release(VERSION, self.fetch)
            with self.subTest(corrupt=url):
                self.files[url] = contents + b"modified"
                with self.assertRaisesRegex(ValueError, "Checksum mismatch"):
                    verify_release(VERSION, self.fetch)
            self.files[url] = contents

    def test_wrong_path_despite_matching_hash(self):
        for target, sibling in (
            ("linux-amd64.tar.gz", "linux-arm64.tar.gz"),
            ("windows-arm64.zip", "windows-amd64.zip"),
        ):
            with self.subTest(target=target):
                expected = BASE + f"rungvx-{VERSION}-{target}"
                other = BASE + f"rungvx-{VERSION}-{sibling}"
                original = self.files[expected]
                self.files[expected] = self.files[other]
                self.sums = self.checksums()
                with self.assertRaisesRegex(ValueError, "archive path"):
                    verify_release(VERSION, self.fetch)
                self.files[expected] = original
                self.sums = self.checksums()

    def test_windows_requires_the_exact_installer_path(self):
        originals = self.files.copy()
        for arch in ("amd64", "arm64"):
            root = f"rungvx-{VERSION}-windows-{arch}"
            member = f"{root}/rungvx.exe"
            for paths in (
                ("./" + member,),
                (member.upper(),),
                (member, member.upper()),
                (member.upper().replace("/", "\\"), member),
            ):
                with self.subTest(arch=arch, paths=paths):
                    buffer = io.BytesIO()
                    with zipfile.ZipFile(buffer, "w") as z:
                        for path in paths:
                            z.writestr(path, b"windows fixture")
                    self.files = {**originals, BASE + root + ".zip": buffer.getvalue()}
                    self.sums = self.checksums()
                    with self.assertRaisesRegex(ValueError, f"archive path {root}/"):
                        verify_release(VERSION, self.fetch)

    def test_unexpected_redirect_is_blocked(self):
        for url in ("http://github.com/file", "https://example.org/file"):
            with self.subTest(url=url), self.assertRaisesRegex(ValueError, "redirect"):
                GitHubRedirects().redirect_request(None, None, None, None, None, url)

    def test_missing_or_duplicate_checksum(self):
        original = self.sums
        first = original.splitlines(keepends=True)[0]
        for sums in (original[len(first) :], original + first):
            with self.subTest(sums=sums), self.assertRaisesRegex(ValueError, "one checksum"):
                self.sums = sums
                verify_release(VERSION, self.fetch)

    def test_invalid_pin_never_downloads(self):
        for version in ("", "../v1.2.3", "v1.2.3\nextra", "v1.2.3?file=other"):
            with self.subTest(version=version), self.assertRaises(ValueError):
                verify_release(version, self.fetch)
        self.assertEqual(self.requests, [])
