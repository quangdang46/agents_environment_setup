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

import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import catalog_updater as cu  # noqa: E402


def assets(*names):
    return [{"name": n, "digest": "sha256:" + "a" * 64} for n in names]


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
        cu._release_cache.clear()
        cu.gh_latest_tag = lambda repo: "v2.0.0"

    def tearDown(self):
        cu.gh_latest_tag = self._latest
        cu.release_for = self._release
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


if __name__ == "__main__":
    unittest.main()
