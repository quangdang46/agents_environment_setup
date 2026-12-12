#!/usr/bin/env python3
"""Tests for audit_catalog.py's CI-gate surface: --only scoping and the
npm engines check.

The cases mirror the two breakages the gate exists to keep from
recurring: a release_tag bumped past an arch whose asset/sha no longer
match (lazygit/hex/br, 2026-12-04), and an npm pin whose engines.node
floor sits above the Node the catalog installs (wrangler 4.x on
Node 18). The gate scopes to the tools a PR touched, so the scoping
itself is load-bearing: a filter that matches nothing must abort, not
pass, and a filter that matches the wrong tool proves the wrong thing.

Run: python3 -m unittest scripts.test_audit_catalog -v
  or: python3 scripts/test_audit_catalog.py
"""

import io
import os
import sys
import tarfile
import tempfile
import unittest
import urllib.error

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import audit_catalog as audit  # noqa: E402


def tar_gz(members):
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:gz") as tf:
        for name, content in members.items():
            info = tarfile.TarInfo(name)
            info.size = len(content)
            tf.addfile(info, io.BytesIO(content))
    return buf.getvalue()

GOOD_SHA = "a" * 64
SHORT_SHA = "b" * 63

GITHUB_RELEASE = """name: {name}
description: fixture
category: git
install:
  linux:
    strategy: github-release
    repository: example/{name}
    release_tag: v1.0.0
    asset:
      amd64: {name}_1.0.0_linux_x86_64.tar.gz
      arm64: {name}_1.0.0_linux_arm64.tar.gz
    sha256:
      amd64: {sha}
      arm64: {arm_sha}
"""

NPM_TOOL = """name: {name}
description: fixture
category: infra
install:
  linux:
    strategy: npm
    npm_package: {coord}
  darwin:
    strategy: npm
    npm_package: {coord}
"""


class FixtureCatalog(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = self.tmp.name
        self._write("git", "lazygit", GITHUB_RELEASE.format(
            name="lazygit", sha=GOOD_SHA, arm_sha=SHORT_SHA))
        self._write("git", "hex", GITHUB_RELEASE.format(
            name="hex", sha=GOOD_SHA, arm_sha=GOOD_SHA))
        self._write("infra", "wrangler", NPM_TOOL.format(
            name="wrangler", coord="wrangler@4.172.1"))
        self._write("agent", "pi", NPM_TOOL.format(
            name="pi", coord='"@earendil-works/pi-coding-agent@1.9.0"'))
        self._write("infra", "loose", NPM_TOOL.format(
            name="loose", coord="loose-pkg"))
        self._write("shell", "atuin", GITHUB_RELEASE.format(
            name="atuin", sha=GOOD_SHA, arm_sha=GOOD_SHA))
        self._write("search", "ripgrep", GITHUB_RELEASE.format(
            name="ripgrep", sha=GOOD_SHA, arm_sha=GOOD_SHA).replace(
                "    sha256:", "    binary:\n      amd64: rg\n      arm64: rg\n    sha256:"))
        audit._binary_cache.clear()
        self.addCleanup(audit._binary_cache.clear)
        self._old_root = audit.ROOT
        audit.ROOT = self.root
        self.addCleanup(setattr, audit, "ROOT", self._old_root)

    def _write(self, category, name, text):
        path = os.path.join(self.root, category, name)
        os.makedirs(path)
        with open(os.path.join(path, "tool.yaml"), "w") as f:
            f.write(text)


class WantedTest(unittest.TestCase):
    def test_bare_and_full_names_match(self):
        self.assertTrue(audit.wanted("git/lazygit", {"lazygit"}))
        self.assertTrue(audit.wanted("git/lazygit", {"git/lazygit"}))
        self.assertFalse(audit.wanted("git/hex", {"lazygit"}))

    def test_no_filter_matches_everything(self):
        self.assertTrue(audit.wanted("git/hex", None))


class ParseOnlyTest(unittest.TestCase):
    def test_space_and_equals_forms(self):
        self.assertEqual(audit.parse_only(["--only", "a,b"]), {"a", "b"})
        self.assertEqual(audit.parse_only(["--only=a, b"]), {"a", "b"})
        self.assertIsNone(audit.parse_only(["--quiet"]))


class CoordinatesScopeTest(FixtureCatalog):
    def test_only_scopes_to_named_tool(self):
        rows = list(audit.coordinates({"hex"}))
        self.assertEqual({r[0] for r in rows}, {"git/hex"})
        self.assertEqual(len(rows), 2)

    def test_malformed_sha_is_yielded_not_skipped(self):
        # The 63-char sha must surface as a coordinate with the broken
        # digest: skipping it would shrink the denominator and report
        # a clean catalog over a truncated hash.
        rows = list(audit.coordinates({"lazygit"}))
        by_arch = {r[2]: r[6] for r in rows}
        self.assertEqual(by_arch["amd64"], GOOD_SHA)
        self.assertEqual(by_arch["arm64"], SHORT_SHA)

    def test_any_tool_matched(self):
        self.assertTrue(audit.any_tool_matched({"wrangler"}))
        self.assertTrue(audit.any_tool_matched({"infra/wrangler"}))
        self.assertFalse(audit.any_tool_matched({"nope"}))


class NpmPinsTest(FixtureCatalog):
    def test_pins_parse_scoped_and_plain(self):
        pins = {(p[0], p[2], p[3]) for p in audit.npm_pins({"wrangler", "pi"})}
        self.assertIn(("infra/wrangler", "wrangler", "4.172.1"), pins)
        self.assertIn(("agent/pi", "@earendil-works/pi-coding-agent", "1.9.0"), pins)

    def test_unpinned_npm_has_no_version(self):
        pins = list(audit.npm_pins({"loose"}))
        self.assertTrue(pins)
        self.assertTrue(all(p[3] is None for p in pins))


class EnginesTest(FixtureCatalog):
    def setUp(self):
        super().setUp()
        self._old_floor = audit._updater.node_floor_linux
        self._old_engines = audit._updater.npm_engines_node
        self.addCleanup(setattr, audit._updater, "node_floor_linux", self._old_floor)
        self.addCleanup(setattr, audit._updater, "npm_engines_node", self._old_engines)

    def test_pin_above_floor_is_a_violation(self):
        audit._updater.node_floor_linux = lambda: (18, 0, 0)
        audit._updater.npm_engines_node = lambda n, v: ">=22.12.0"
        bad = audit.engines_violations(list(audit.npm_pins({"wrangler"})))
        self.assertEqual(len(bad), 2)  # linux + darwin targets
        self.assertEqual(bad[0][5], (22, 12, 0))

    def test_pin_at_or_below_floor_passes(self):
        audit._updater.node_floor_linux = lambda: (22, 19, 0)
        audit._updater.npm_engines_node = lambda n, v: ">=22.12.0"
        self.assertEqual(audit.engines_violations(list(audit.npm_pins({"wrangler"}))), [])

    def test_unreadable_floor_aborts_instead_of_passing(self):
        audit._updater.node_floor_linux = lambda: None
        with self.assertRaises(audit.AuditApiError):
            audit.engines_violations(list(audit.npm_pins({"wrangler"})))

    def test_registry_failure_aborts_instead_of_passing(self):
        audit._updater.node_floor_linux = lambda: (22, 19, 0)

        def boom(name, version):
            raise urllib.error.URLError("registry unreachable")

        audit._updater.npm_engines_node = boom
        with self.assertRaises(audit.AuditApiError):
            audit.engines_violations(list(audit.npm_pins({"wrangler"})))


class ExpectedBinaryTest(FixtureCatalog):
    def test_tool_name_is_the_fallback(self):
        self.assertEqual(audit.expected_binary("shell/atuin", "linux", "amd64"),
                         "atuin")

    def test_binary_map_wins_over_tool_name(self):
        # ripgrep ships `rg`; the installer looks for the map entry,
        # so the gate must too.
        self.assertEqual(audit.expected_binary("search/ripgrep", "linux", "arm64"),
                         "rg")


class MemberCheckTest(FixtureCatalog):
    """The check the atuin server asset needed: digest-clean, payload-wrong."""

    def setUp(self):
        super().setUp()
        self._old_fetch = audit._updater.fetch_asset_bytes
        self._old_urls = audit.release_download_urls
        self.addCleanup(setattr, audit._updater, "fetch_asset_bytes", self._old_fetch)
        self.addCleanup(setattr, audit, "release_download_urls", self._old_urls)
        audit.release_download_urls = lambda repo, tag, cache: {}

    def _rows(self, only):
        return list(audit.coordinates(only))

    def test_archive_without_binary_is_missing(self):
        audit._updater.fetch_asset_bytes = lambda url: tar_gz(
            {"atuin-server-x86_64/atuin-server": b"s"})
        missing, bare, checked = audit.member_check(self._rows({"atuin"}), {})
        self.assertEqual(checked, 2)
        self.assertEqual(len(missing), 2)
        self.assertEqual(missing[0][1], "atuin")
        self.assertIn("no regular file named 'atuin'", missing[0][2])
        self.assertEqual(bare, [])

    def test_archive_with_binary_passes(self):
        audit._updater.fetch_asset_bytes = lambda url: tar_gz(
            {"atuin-x86_64/atuin": b"c"})
        missing, bare, checked = audit.member_check(self._rows({"atuin"}), {})
        self.assertEqual((missing, bare, checked), ([], [], 2))

    def test_binary_map_name_is_what_is_asserted(self):
        audit._updater.fetch_asset_bytes = lambda url: tar_gz({"rg": b"x"})
        missing, bare, checked = audit.member_check(self._rows({"ripgrep"}), {})
        self.assertEqual(missing, [])

    def test_bare_executable_is_noted_not_failed(self):
        audit._updater.fetch_asset_bytes = lambda url: b"\x7fELF" + b"\0" * 64
        missing, bare, checked = audit.member_check(self._rows({"atuin"}), {})
        self.assertEqual(missing, [])
        self.assertEqual(len(bare), 2)

    def test_unreadable_archive_is_missing_not_a_pass(self):
        audit._updater.fetch_asset_bytes = lambda url: b"garbage bytes"
        missing, bare, checked = audit.member_check(self._rows({"atuin"}), {})
        self.assertEqual(len(missing), 2)
        self.assertIn("unrecognized asset content", missing[0][2])

    def test_download_failure_aborts_instead_of_passing(self):
        def boom(url):
            raise OSError("cdn unreachable")

        audit._updater.fetch_asset_bytes = boom
        with self.assertRaises(audit.AuditApiError):
            audit.member_check(self._rows({"atuin"}), {})


class ProbeBinaryTest(unittest.TestCase):
    """The check the bun android pin needed: member present, unusable.

    bun-linux-x64-android-baseline.zip contains a `bun` whose ELF
    interpreter is /system/bin/linker64. Digest and member checks
    passed; execve fails ENOENT and every install exited 127. The
    probe must fail exactly that shape and nothing else — a binary
    that starts and exits nonzero for --version is runnable, and
    presence-only tools (srps, gofmt) must not false-fail the gate.
    """

    def test_missing_interpreter_is_unusable(self):
        data = tar_gz({"bun-linux-x64/bun":
                       b"#!/system/bin/linker64\necho hi\n"})
        ok, detail = audit.probe_binary(data, "bun")
        self.assertFalse(ok)
        self.assertIn("cannot execute", detail)

    def test_exit_127_is_unusable(self):
        data = tar_gz({"tool/tool": b"#!/bin/sh\nexit 127\n"})
        ok, detail = audit.probe_binary(data, "tool")
        self.assertFalse(ok)
        self.assertIn("127", detail)

    def test_started_binary_passes_whatever_its_exit_code(self):
        for code in (0, 1, 2):
            data = tar_gz({"tool/tool":
                           ("#!/bin/sh\necho 1.2.3\nexit %d\n" % code).encode()})
            ok, _detail = audit.probe_binary(data, "tool")
            self.assertTrue(ok, code)

    def test_bare_executable_is_probed_as_is(self):
        ok, _detail = audit.probe_binary(b"#!/bin/sh\necho ok\n", "tool")
        self.assertTrue(ok)

    def test_missing_member_is_not_a_probe_failure(self):
        # The member check owns that finding; the probe must not
        # double-report it as an exec failure.
        data = tar_gz({"other/other": b"x"})
        ok, _detail = audit.probe_binary(data, "tool")
        self.assertTrue(ok)


if __name__ == "__main__":
    unittest.main()
