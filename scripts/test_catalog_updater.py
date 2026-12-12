#!/usr/bin/env python3
"""Tests for catalog_updater.py's bump guards.

The cases mirror the 2026-12-04 bot commit that produced six dead
coordinates: a release_tag bumped past arches the asset picker could
not describe (lazygit `linux_x86_64`, hex `linux-x64` bare binary,
br `macos-x64`), and an npm bump (wrangler 4.x) whose engines.node
floor sat above the catalog's Node. Each test names the failure it
exists to keep from recurring.

Run: python3 -m unittest scripts.test_catalog_updater -v
  or: python3 scripts/test_catalog_updater.py
"""

import io
import os
import sys
import tarfile
import tempfile
import unittest
import zipfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import catalog_updater as cu  # noqa: E402


def assets(*names):
    return [{"name": n, "digest": "sha256:" + "a" * 64} for n in names]


def tar_gz(members):
    """tar.gz bytes; members maps name -> bytes, or ("symlink", target)."""
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:gz") as tf:
        for name, content in members.items():
            if isinstance(content, tuple):
                info = tarfile.TarInfo(name)
                info.type = tarfile.SYMTYPE
                info.linkname = content[1]
                tf.addfile(info)
            else:
                info = tarfile.TarInfo(name)
                info.size = len(content)
                tf.addfile(info, io.BytesIO(content))
    return buf.getvalue()


def zip_bytes(members):
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w") as zf:
        for name, content in members.items():
            zf.writestr(name, content)
    return buf.getvalue()


class PickAssetTest(unittest.TestCase):
    def test_lazygit_linux_x86_64(self):
        rel = assets(
            "lazygit_0.67.0_linux_x86_64.tar.gz",
            "lazygit_0.67.0_linux_arm64.tar.gz",
            "lazygit_0.67.0_darwin_x86_64.tar.gz",
            "lazygit_0.67.0_darwin_arm64.tar.gz",
            "checksums.txt",
        )
        self.assertEqual(cu.pick_asset(rel, "linux", "amd64"),
                         "lazygit_0.67.0_linux_x86_64.tar.gz")
        self.assertEqual(cu.pick_asset(rel, "darwin", "amd64"),
                         "lazygit_0.67.0_darwin_x86_64.tar.gz")

    def test_hex_bare_executable(self):
        rel = assets("hex-3.7.0-linux-x64", "hex-3.7.0-linux-arm64",
                     "hex-3.7.0-macos-arm64.zip")
        self.assertEqual(cu.pick_asset(rel, "linux", "amd64"),
                         "hex-3.7.0-linux-x64")
        self.assertEqual(cu.pick_asset(rel, "linux", "arm64"),
                         "hex-3.7.0-linux-arm64")

    def test_br_macos_x64(self):
        rel = assets("br-linux-x64.tar.gz", "br-linux-arm64.tar.gz",
                     "br-macos-x64.tar.gz", "br-macos-arm64.tar.gz")
        self.assertEqual(cu.pick_asset(rel, "darwin", "amd64"),
                         "br-macos-x64.tar.gz")
        self.assertEqual(cu.pick_asset(rel, "linux", "amd64"),
                         "br-linux-x64.tar.gz")

    def test_sidecars_are_not_payloads(self):
        rel = assets("tool-linux-x64.sha256", "tool-linux-x64.sig")
        self.assertIsNone(cu.pick_asset(rel, "linux", "amd64"))

    def test_wrong_platform_never_matches(self):
        rel = assets("tool-windows-x64.zip", "tool-linux-x64.tar.gz")
        self.assertEqual(cu.pick_asset(rel, "linux", "amd64"),
                         "tool-linux-x64.tar.gz")
        self.assertIsNone(cu.pick_asset(rel, "darwin", "amd64"))

    def test_bun_145_plain_build_wins_over_variants(self):
        # The real oven-sh/bun bun-v1.4.5 asset list, in the order the
        # release presents it. The 1.4.5 catalog bump pinned
        # bun-linux-x64-android-baseline.zip (ELF interpreter
        # /system/bin/linker64, exit 127 on Linux) and
        # bun-darwin-x64-baseline.zip because release order puts the
        # variant names ahead of the plain ones for the same arch
        # token. Every platform/arch must resolve to the plain build.
        rel = assets(
            "bun-darwin-aarch64-profile.zip", "bun-darwin-aarch64.zip",
            "bun-darwin-x64-baseline-profile.zip",
            "bun-darwin-x64-baseline.zip", "bun-darwin-x64-profile.zip",
            "bun-darwin-x64.zip",
            "bun-freebsd-aarch64-profile.zip", "bun-freebsd-aarch64.zip",
            "bun-freebsd-x64-baseline-profile.zip",
            "bun-freebsd-x64-baseline.zip", "bun-freebsd-x64-profile.zip",
            "bun-freebsd-x64.zip",
            "bun-linux-aarch64-android-profile.zip",
            "bun-linux-aarch64-android.zip",
            "bun-linux-aarch64-musl-profile.zip",
            "bun-linux-aarch64-musl.zip", "bun-linux-aarch64-profile.zip",
            "bun-linux-aarch64.zip",
            "bun-linux-x64-android-baseline-profile.zip",
            "bun-linux-x64-android-baseline.zip",
            "bun-linux-x64-android-profile.zip", "bun-linux-x64-android.zip",
            "bun-linux-x64-baseline-profile.zip",
            "bun-linux-x64-baseline.zip", "bun-linux-x64-musl-baseline-profile.zip",
            "bun-linux-x64-musl-baseline.zip",
            "bun-linux-x64-musl-profile.zip", "bun-linux-x64-musl.zip",
            "bun-linux-x64-profile.zip", "bun-linux-x64.zip",
            "bun-windows-aarch64-profile.zip", "bun-windows-aarch64.zip",
            "bun-windows-x64-baseline-profile.zip",
            "bun-windows-x64-baseline.zip", "bun-windows-x64-profile.zip",
            "bun-windows-x64.zip", "SHASUMS256.txt",
        )
        self.assertEqual(cu.pick_asset(rel, "linux", "amd64"),
                         "bun-linux-x64.zip")
        self.assertEqual(cu.pick_asset(rel, "linux", "arm64"),
                         "bun-linux-aarch64.zip")
        self.assertEqual(cu.pick_asset(rel, "darwin", "amd64"),
                         "bun-darwin-x64.zip")
        self.assertEqual(cu.pick_asset(rel, "darwin", "arm64"),
                         "bun-darwin-aarch64.zip")
        # Android assets are excluded outright, not just ranked last:
        # no candidate the member check walks may be one.
        for platform, arch in (("linux", "amd64"), ("linux", "arm64"),
                               ("darwin", "amd64"), ("darwin", "arm64")):
            for name in cu.pick_asset_candidates(rel, platform, arch):
                self.assertNotIn("android", name)
                self.assertNotIn("freebsd", name)

    def test_android_only_release_resolves_to_nothing(self):
        # A release whose only linux-x64 asset is the Android build
        # must skip the bump, never pin a binary that cannot start.
        rel = assets("bun-linux-x64-android.zip",
                     "bun-linux-x64-android-baseline.zip")
        self.assertIsNone(cu.pick_asset(rel, "linux", "amd64"))

    def test_variant_only_release_still_resolves(self):
        # musl/baseline rank behind plain, they are not excluded: an
        # upstream that ships only the variant (zoxide/btop ship only
        # musl) must keep resolving, including when `musl` is part of
        # the arch token itself.
        rel = assets("zoxide-0.11.0-x86_64-unknown-linux-musl.tar.gz",
                     "zoxide-0.11.0-aarch64-unknown-linux-musl.tar.gz")
        self.assertEqual(cu.pick_asset(rel, "linux", "amd64"),
                         "zoxide-0.11.0-x86_64-unknown-linux-musl.tar.gz")
        rel = assets("tool-linux-x64-musl.zip", "tool-linux-x64-baseline.zip")
        self.assertIn(cu.pick_asset(rel, "linux", "amd64"),
                      ("tool-linux-x64-musl.zip",
                       "tool-linux-x64-baseline.zip"))


class GithubReleaseUpdateTest(unittest.TestCase):
    def setUp(self):
        self._latest = cu.gh_latest_tag
        self._release = cu.release_for
        self._cache = dict(cu._release_cache)
        cu._release_cache.clear()
        cu.gh_latest_tag = lambda repo: "v2.0.0"

    def tearDown(self):
        cu.gh_latest_tag = self._latest
        cu.release_for = self._release
        cu._release_cache.clear()
        cu._release_cache.update(self._cache)

    def test_missing_declared_arch_skips_whole_tool(self):
        # The lazygit failure shape: new release exists, but one
        # declared arch cannot be described. The tag must not move.
        cu.release_for = lambda repo, tag: {"assets": assets(
            "tool-linux-arm64.tar.gz")}
        result, err = cu.github_release_update(
            "x/tool", "v1.0.0", {"linux": {"amd64", "arm64"}})
        self.assertIsNone(result)
        self.assertIn("not bumping", err)
        self.assertIn("linux/amd64", err)

    def test_all_declared_arches_resolve(self):
        cu.release_for = lambda repo, tag: {"assets": assets(
            "tool-linux-x64.tar.gz", "tool-linux-arm64.tar.gz")}
        result, err = cu.github_release_update(
            "x/tool", "v1.0.0", {"linux": {"amd64", "arm64"}})
        self.assertIsNone(err)
        tag, arches = result
        self.assertEqual(tag, "v2.0.0")
        self.assertEqual(arches["linux"]["amd64"][0], "tool-linux-x64.tar.gz")

    def test_missing_digest_skips(self):
        cu.release_for = lambda repo, tag: {"assets": [
            {"name": "tool-linux-x64.tar.gz", "digest": ""}]}
        orig = cu.asset_digest
        cu.asset_digest = lambda a, n: None
        try:
            result, err = cu.github_release_update(
                "x/tool", "v1.0.0", {"linux": {"amd64"}})
        finally:
            cu.asset_digest = orig
        self.assertIsNone(result)
        self.assertIn("no checksum", err)


class ArchiveMemberTest(unittest.TestCase):
    def test_nested_binary_counts(self):
        data = tar_gz({"atuin-x86_64/atuin": b"x", "atuin-x86_64/README.md": b"y"})
        self.assertTrue(cu.archive_contains_binary(data, "atuin"))

    def test_server_archive_lacks_client_binary(self):
        # The atuin failure shape: right arch token, archive holds the
        # server binary only.
        data = tar_gz({"atuin-server-x86_64/atuin-server": b"x"})
        self.assertFalse(cu.archive_contains_binary(data, "atuin"))

    def test_zip_member_counts(self):
        data = zip_bytes({"bin/tool": b"x"})
        self.assertTrue(cu.archive_contains_binary(data, "tool"))
        self.assertFalse(cu.archive_contains_binary(data, "other"))

    def test_symlink_member_does_not_count(self):
        # The installer's tar path requires a regular file; a symlink
        # named as the binary installs nothing.
        data = tar_gz({"tool": ("symlink", "elsewhere")})
        self.assertFalse(cu.archive_contains_binary(data, "tool"))

    def test_bare_executable_is_not_an_archive(self):
        self.assertIsNone(cu.archive_contains_binary(b"\x7fELF" + b"\0" * 64, "tool"))
        self.assertIsNone(cu.archive_contains_binary(b"#!/bin/sh\necho hi\n", "tool"))

    def test_garbage_is_unreadable_not_a_pass(self):
        with self.assertRaises(cu.ArchiveUnreadable):
            cu.archive_contains_binary(b"not an archive at all", "tool")

    def test_gzip_that_is_not_tar_is_unreadable(self):
        import gzip
        with self.assertRaises(cu.ArchiveUnreadable):
            cu.archive_contains_binary(gzip.compress(b"plain payload"), "tool")


class GithubReleaseMemberTest(unittest.TestCase):
    """The bump guard the atuin server asset needed."""

    def setUp(self):
        self._latest = cu.gh_latest_tag
        self._release = cu.release_for
        self._fetch = cu.fetch_asset_bytes
        cu._release_cache.clear()
        cu.gh_latest_tag = lambda repo: "v2.0.0"
        self.server = tar_gz({"atuin-server-x86_64/atuin-server": b"s"})
        self.client = tar_gz({"atuin-x86_64/atuin": b"c"})

    def tearDown(self):
        cu.gh_latest_tag = self._latest
        cu.release_for = self._release
        cu.fetch_asset_bytes = self._fetch
        cu._release_cache.clear()

    def _fetch_by_name(self, url):
        return self.server if "server" in url else self.client

    def test_picker_walks_past_server_asset_to_client(self):
        # Release order lists the server asset first; both match the
        # linux/amd64 token. The member check must land on the client.
        cu.release_for = lambda repo, tag: {"assets": assets(
            "atuin-server-x86_64-unknown-linux-gnu.tar.gz",
            "atuin-x86_64-unknown-linux-gnu.tar.gz")}
        cu.fetch_asset_bytes = self._fetch_by_name
        result, err = cu.github_release_update(
            "atuinsh/atuin", "v1.0.0", {"linux": {"amd64"}},
            {"linux": {"amd64": "atuin"}})
        self.assertIsNone(err)
        self.assertEqual(result[1]["linux"]["amd64"][0],
                         "atuin-x86_64-unknown-linux-gnu.tar.gz")

    def test_no_candidate_with_binary_skips_whole_tool(self):
        cu.release_for = lambda repo, tag: {"assets": assets(
            "atuin-server-x86_64-unknown-linux-gnu.tar.gz")}
        cu.fetch_asset_bytes = self._fetch_by_name
        result, err = cu.github_release_update(
            "atuinsh/atuin", "v1.0.0", {"linux": {"amd64"}},
            {"linux": {"amd64": "atuin"}})
        self.assertIsNone(result)
        self.assertIn("expected binary 'atuin'", err)
        self.assertIn("not bumping", err)

    def test_download_failure_skips_instead_of_guessing(self):
        cu.release_for = lambda repo, tag: {"assets": assets(
            "atuin-x86_64-unknown-linux-gnu.tar.gz")}

        def boom(url):
            raise OSError("network unreachable")

        cu.fetch_asset_bytes = boom
        result, err = cu.github_release_update(
            "atuinsh/atuin", "v1.0.0", {"linux": {"amd64"}},
            {"linux": {"amd64": "atuin"}})
        self.assertIsNone(result)
        self.assertIn("could not download", err)

    def test_bare_candidate_passes_without_members(self):
        cu.release_for = lambda repo, tag: {"assets": assets(
            "tool-linux-x64")}
        cu.fetch_asset_bytes = lambda url: b"\x7fELF" + b"\0" * 64
        result, err = cu.github_release_update(
            "x/tool", "v1.0.0", {"linux": {"amd64"}},
            {"linux": {"amd64": "tool"}})
        self.assertIsNone(err)
        self.assertEqual(result[1]["linux"]["amd64"][0], "tool-linux-x64")


class EnginesTest(unittest.TestCase):
    def test_engines_floor_shapes(self):
        self.assertEqual(cu.engines_floor(">=22.12.0"), (22, 12, 0))
        self.assertEqual(cu.engines_floor("^18"), (18, 0, 0))
        self.assertEqual(cu.engines_floor(">=16.0.0"), (16, 0, 0))
        self.assertEqual(cu.engines_floor(">=20 <23"), (20, 0, 0))
        self.assertEqual(cu.engines_floor("*"), (0, 0, 0))
        self.assertEqual(cu.engines_floor(None), (0, 0, 0))
        self.assertEqual(cu.engines_floor(">=22.19.0"), (22, 19, 0))

    def test_wrangler_shape_is_refused(self):
        orig_e, orig_f = cu.npm_engines_node, cu.node_floor_linux
        cu.npm_engines_node = lambda n, v: ">=22.12.0"
        cu.node_floor_linux = lambda: (18, 0, 0)
        try:
            allowed, reason = cu.npm_bump_decision("wrangler", "4.172.1")
        finally:
            cu.npm_engines_node, cu.node_floor_linux = orig_e, orig_f
        self.assertFalse(allowed)
        self.assertIn("22.12.0", reason)

    def test_compatible_bump_allowed(self):
        orig_e, orig_f = cu.npm_engines_node, cu.node_floor_linux
        cu.npm_engines_node = lambda n, v: ">=16"
        cu.node_floor_linux = lambda: (22, 19, 0)
        try:
            allowed, reason = cu.npm_bump_decision("codex", "0.176.0")
        finally:
            cu.npm_engines_node, cu.node_floor_linux = orig_e, orig_f
        self.assertTrue(allowed)
        self.assertIsNone(reason)


MANIFEST = """name: tool
verify:
  command: tool
  version:
    command: tool --version
    min: "1.0"
install:
  linux:
    strategy: github-release
    release_tag: v1.0.0
    repository: x/tool
    asset:
      amd64: tool-1.0.0-linux-x64.tar.gz
      arm64: tool-1.0.0-linux-arm64.tar.gz
    sha256:
      amd64: {sha}
      arm64: {sha}
""".format(sha="b" * 64)


class CheckFileTest(unittest.TestCase):
    def setUp(self):
        self._latest = cu.gh_latest_tag
        self._release = cu.release_for
        self._fetch = cu.fetch_asset_bytes
        cu._release_cache.clear()
        cu.gh_latest_tag = lambda repo: "v2.0.0"
        # check_file now proves archive contents before rewriting;
        # serve an archive that contains the expected binary.
        cu.fetch_asset_bytes = lambda url: tar_gz({"tool": b"x"})

    def tearDown(self):
        cu.gh_latest_tag = self._latest
        cu.release_for = self._release
        cu.fetch_asset_bytes = self._fetch
        cu._release_cache.clear()

    def _run(self, release_assets):
        cu.release_for = lambda repo, tag: {"assets": release_assets}
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "tool.yaml")
            with open(path, "w") as fh:
                fh.write(MANIFEST)
            report = []
            changed = cu.check_file(path, True, report)
            return changed, open(path).read(), report

    def test_partial_bump_never_writes(self):
        changed, text, report = self._run(assets("tool-linux-arm64.tar.gz"))
        self.assertFalse(changed)
        self.assertIn("release_tag: v1.0.0", text)
        self.assertTrue(any("SKIP" in r[3] for r in report))

    def test_full_bump_rewrites_tag_asset_and_sha(self):
        changed, text, report = self._run(assets(
            "tool-2.0.0-linux-x64.tar.gz", "tool-2.0.0-linux-arm64.tar.gz"))
        self.assertTrue(changed)
        self.assertIn("release_tag: v2.0.0", text)
        self.assertIn("tool-2.0.0-linux-x64.tar.gz", text)
        self.assertIn("a" * 64, text)
        self.assertNotIn("tool-1.0.0", text)

    def test_bump_to_wrong_payload_never_writes(self):
        # New release's amd64 archive holds a different binary (the
        # atuin-server shape at check_file level): the manifest must
        # stay at the old tag, byte for byte.
        cu.fetch_asset_bytes = lambda url: tar_gz({"tool-server": b"s"})
        changed, text, report = self._run(assets(
            "tool-2.0.0-linux-x64.tar.gz", "tool-2.0.0-linux-arm64.tar.gz"))
        self.assertFalse(changed)
        self.assertIn("release_tag: v1.0.0", text)
        self.assertTrue(any("expected binary" in r[3] for r in report))


if __name__ == "__main__":
    unittest.main()
