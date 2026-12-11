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

import os
import sys
import tempfile
import unittest
import urllib.error

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import audit_catalog as audit  # noqa: E402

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


if __name__ == "__main__":
    unittest.main()
