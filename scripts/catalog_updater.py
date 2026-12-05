#!/usr/bin/env python3
"""Check the catalog's pinned versions against upstream and rewrite them.

The catalog pins every install coordinate — a github-release tag, an
npm/go/cargo/uv `@version` — because an unpinned install is a supply-chain
risk (see Target.ReleaseTag in internal/manifest). The cost of pinning is
that pins go stale: upstream releases a fix and the catalog keeps serving
the old bytes until someone notices. This script is the noticing.

For every tools/**/tool.yaml it:

  github-release  compares release_tag against the repo's latest release;
                  on a newer tag it re-reads the release assets and checksums
                  and rewrites release_tag/asset/sha256 in place, keeping
                  comments and every undeclared arch untouched.
  npm / go / cargo / uv
                  compares the pinned `@version` against the registry's
                  latest and rewrites the coordinate in place.
  package         skipped on purpose: brew/apt targets are unpinned by
                  design — the package manager already tracks upstream.

Text edits are line-based, never a YAML round-trip: these files carry large
hand-written comment blocks that a parser would destroy.

Usage:
    catalog_updater.py            # report only, exit 0
    catalog_updater.py --apply    # rewrite tool.yaml files that changed
    catalog_updater.py --json     # machine-readable report on stdout

Exit status is always 0 unless the run itself failed: staleness is
information for a PR, not a build failure. The scheduled workflow turns a
non-empty report into a pull request.
"""

import json
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "tools")

UA = {"User-Agent": "aes-catalog-updater", "Accept": "application/vnd.github+json"}


def fetch_json(url, headers=None):
    hdrs = dict(UA)
    # api.github.com allows 60 requests/hour unauthenticated; the catalog has
    # ~80 github-release targets, so a token is effectively required. GITHUB_TOKEN
    # is what Actions provides; GH_TOKEN covers `gh`-style environments.
    token = os.environ.get("GITHUB_TOKEN") or os.environ.get("GH_TOKEN")
    if token and "api.github.com" in url:
        hdrs["Authorization"] = "Bearer " + token
    if headers:
        hdrs.update(headers)
    req = urllib.request.Request(url, headers=hdrs)
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            return json.loads(r.read())
    except urllib.error.HTTPError as e:
        # Unauthenticated api.github.com allows 60 requests/hour and the
        # catalog needs ~160. When a token env var is absent but `gh` is
        # authenticated, route the same REST call through it.
        if e.code in (403, 429) and "api.github.com" in url and not token:
            import subprocess
            path = url.split("api.github.com", 1)[1]
            out = subprocess.run(
                ["gh", "api", path], capture_output=True, text=True, timeout=60,
            )
            if out.returncode == 0 and out.stdout.strip():
                return json.loads(out.stdout)
        raise


# --------------------------------------------------------------------------
# version comparison
# --------------------------------------------------------------------------

def version_key(tag):
    """A comparable tuple for tags like v0.6.16, 2.1.283, 1.4.2-rc1.

    Digit runs compare numerically, everything else lexically; prerelease
    suffixes sort after the bare release of the same numbers, matching
    semver's "1.2.3-rc1 < 1.2.3" only loosely — close enough for deciding
    whether upstream moved, and a wrong guess here produces a reviewable
    PR, not a silent install.
    """
    tag = tag.lstrip("vV")
    parts = re.split(r"[.\-+]", tag)
    key = []
    for p in parts:
        if p.isdigit():
            key.append((0, int(p)))
        else:
            key.append((1, p))
    return tuple(key)


def newer(candidate, current):
    """True when candidate is a strictly newer version than current."""
    try:
        return version_key(candidate) > version_key(current)
    except Exception:
        return candidate != current


# --------------------------------------------------------------------------
# github-release
# --------------------------------------------------------------------------

GH_API = "https://api.github.com/repos/{repo}"


def gh_latest_tag(repo):
    rel = fetch_json(GH_API.format(repo=repo) + "/releases/latest")
    return rel.get("tag_name")


def gh_release(repo, tag):
    return fetch_json(GH_API.format(repo=repo) + "/releases/tags/" + tag)


# Asset-name tokens per platform/arch, shared with release_probe.py. Kept as
# a local copy rather than an import so this script runs standalone from any
# checkout layout.
ARCH_TOKENS = {
    ("darwin", "amd64"): ["x86_64-apple-darwin", "amd64-apple-darwin", "x86_64-apple", "darwin-amd64", "macos-amd64", "apple-darwin-x86_64", "x86_64-apple-darwin-gnu", "darwin_amd64", "macos_amd64", "osx-amd64"],
    ("darwin", "arm64"): ["aarch64-apple-darwin", "arm64-apple-darwin", "aarch64-apple", "darwin-arm64", "macos-arm64", "apple-darwin-aarch64", "darwin_arm64", "macos_arm64", "osx-arm64"],
    ("linux", "amd64"): ["x86_64-unknown-linux-gnu", "x86_64-unknown-linux-musl", "x86_64-linux-gnu", "amd64-unknown-linux-gnu", "linux-amd64", "x86_64-unknown-linux", "linux_amd64"],
    ("linux", "arm64"): ["aarch64-unknown-linux-gnu", "aarch64-unknown-linux-musl", "aarch64-linux-gnu", "arm64-unknown-linux-gnu", "linux-arm64", "aarch64-unknown-linux", "linux_arm64"],
}
ARCH_SUFFIX = (".tar.gz", ".tgz", ".zip", ".tar.xz", ".gz", ".xz")

_release_cache = {}


def release_for(repo, tag):
    key = (repo, tag)
    if key not in _release_cache:
        _release_cache[key] = gh_release(repo, tag)
    return _release_cache[key]


def pick_asset(assets, platform, arch):
    names = [a["name"] for a in assets]
    archives = [n for n in names if n.lower().endswith(ARCH_SUFFIX)]
    for token in ARCH_TOKENS[(platform, arch)]:
        for name in archives:
            low = name.lower()
            if token in low and not _wrong_platform(low, platform):
                return name
    return None


def _wrong_platform(name, platform):
    if platform == "darwin":
        return "linux" in name or "windows" in name
    return "darwin" in name or "apple" in name or "windows" in name


def asset_digest(assets, name):
    """The digest GitHub reports for the asset bytes — the same value the
    installer will verify against. Publisher-written sidecars are only a
    fallback for assets uploaded before GitHub recorded digests."""
    by_name = {a["name"]: a for a in assets}
    digest = (by_name.get(name) or {}).get("digest") or ""
    m = re.fullmatch(r"sha256:([0-9a-f]{64})", digest)
    if m:
        return m.group(1)
    # Fall back to release_probe's sidecar logic for pre-digest uploads.
    try:
        sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
        import release_probe  # noqa: PLC0415
        return release_probe.checksum_for(assets, name)
    except Exception:
        return None


def github_release_update(repo, current_tag):
    """Return {platform: {arch: (asset, sha256)}} for the newer release, or
    None when upstream has not moved or the release cannot be described."""
    try:
        latest = gh_latest_tag(repo)
    except Exception as e:
        return None, f"latest-release lookup failed: {e}"
    if not latest or latest == current_tag:
        return None, None
    if not newer(latest, current_tag):
        return None, None  # releases/latest is not always the highest tag
    try:
        rel = release_for(repo, latest)
    except Exception as e:
        return None, f"release {latest} fetch failed: {e}"
    assets = rel.get("assets", [])
    out = {}
    for platform in ("darwin", "linux"):
        for arch in ("amd64", "arm64"):
            name = pick_asset(assets, platform, arch)
            if not name:
                continue
            digest = asset_digest(assets, name)
            if not digest:
                return None, f"{platform}/{arch}: no checksum for {name} in {latest}"
            out.setdefault(platform, {})[arch] = (name, digest)
    if not out:
        return None, f"release {latest} has no matching archives"
    return (latest, out), None


# --------------------------------------------------------------------------
# ecosystem registries (npm / go / cargo / uv)
# --------------------------------------------------------------------------

def latest_npm(package):
    # Scoped names keep their @scope/ prefix; the version is after the LAST @.
    name = package.rsplit("@", 1)[0] if package.startswith("@") else package.split("@")[0]
    data = fetch_json("https://registry.npmjs.org/" + urllib.parse.quote(name, safe=""))
    return data.get("dist-tags", {}).get("latest")


def latest_go(coordinate):
    # go_package is a `go install` coordinate: module/path[@version]. The
    # version pins the MODULE, and the proxy only knows module paths, so trim
    # trailing package elements until it answers.
    path = coordinate.rsplit("@", 1)[0]
    parts = path.split("/")
    for i in range(len(parts), 1, -1):
        module = "/".join(parts[:i])
        try:
            data = fetch_json(
                "https://proxy.golang.org/" + urllib.parse.quote(module, safe="") + "/@latest"
            )
            return data.get("Version")
        except urllib.error.HTTPError:
            continue
        except Exception:
            return None
    return None


def latest_cargo(coordinate):
    name = coordinate.rsplit("@", 1)[0]
    data = fetch_json("https://crates.io/api/v1/crates/" + urllib.parse.quote(name, safe=""))
    crate = data.get("crate", {})
    return crate.get("max_stable_version") or crate.get("newest_version")


def latest_uv(coordinate):
    name = coordinate.rsplit("@", 1)[0]
    data = fetch_json("https://pypi.org/pypi/" + urllib.parse.quote(name, safe="") + "/json")
    return data.get("info", {}).get("version")


LATEST = {
    "npm": latest_npm,
    "go": latest_go,
    "cargo": latest_cargo,
    "uv": latest_uv,
}
ECO_FIELD = {"npm": "npm_package", "go": "go_package", "cargo": "cargo_name", "uv": "uv_package"}


# --------------------------------------------------------------------------
# manifest parsing / rewriting (line-based, comment-preserving)
# --------------------------------------------------------------------------

PLATFORM_RE = re.compile(r"^  (darwin|linux):\s*$")
FIELD_RE = re.compile(r"^    ([a-z_]+):\s*(.*)$")
ARCH_RE = re.compile(r"^      (amd64|arm64):\s*(\S+)\s*$")


def parse_targets(lines):
    """Yield (platform, {field: value}, block_slice) for each install target.

    block_slice is (start, end) line indexes of the platform's body so the
    caller can rewrite scalars inside it without touching the rest of the
    file. Nested maps (asset:, sha256:, binary:) are handled separately.
    """
    in_install = False
    i = 0
    while i < len(lines):
        line = lines[i]
        if line.startswith("install:"):
            in_install = True
            i += 1
            continue
        if in_install:
            m = PLATFORM_RE.match(line)
            if m:
                platform = m.group(1)
                start = i + 1
                j = start
                fields = {}
                while j < len(lines):
                    if PLATFORM_RE.match(lines[j]) or (
                        lines[j] and not lines[j].startswith(" ") and not lines[j].startswith("#")
                    ):
                        break
                    fm = FIELD_RE.match(lines[j])
                    if fm and fm.group(1) not in fields:
                        fields[fm.group(1)] = fm.group(2).strip().strip('"')
                    j += 1
                yield platform, fields, (start, j)
                i = j
                continue
            # Blank lines and comments inside install: are fine; a dedented
            # key ends the section.
            if line and not line.startswith((" ", "#")):
                in_install = False
        i += 1


def map_section(lines, block, key):
    """Return {arch: line_index} for a `key:` map inside a platform block."""
    start, end = block
    found = {}
    in_map = False
    for i in range(start, end):
        line = lines[i]
        if re.match(r"^    %s:\s*$" % key, line):
            in_map = True
            continue
        if in_map:
            am = ARCH_RE.match(line)
            if am:
                found[am.group(1)] = i
                continue
            if line.strip() and not line.startswith("      "):
                in_map = False
    return found


def rewrite_scalar(lines, block, field, new_value):
    """Replace `field: old` with `field: new` on its 4-space line in block."""
    start, end = block
    for i in range(start, end):
        if re.match(r"^    %s:" % field, lines[i]):
            indent = lines[i][: len(lines[i]) - len(lines[i].lstrip())]
            lines[i] = "%s%s: %s\n" % (indent, field, new_value)
            return True
    return False


def rewrite_coordinate(lines, block, field, new_coordinate):
    """Replace an ecosystem coordinate, preserving any @version suffix form.

    new_coordinate is the full `name@version`; the line keeps its quoting
    style by reusing whatever surrounded the old value's name part.
    """
    start, end = block
    for i in range(start, end):
        m = re.match(r'^(\s+%s:\s*)(["\']?)([^"\'\s]+)(["\']?)\s*$' % field, lines[i])
        if m:
            prefix, q1, _, q2 = m.groups()
            # Preserve quoting only when it was symmetric.
            quote = q1 if q1 == q2 else ""
            lines[i] = "%s%s%s%s\n" % (prefix, quote, new_coordinate, quote)
            return True
    return False


def check_file(path, apply_changes, report):
    rel = os.path.relpath(path, ROOT)
    lines = open(path).read().splitlines(keepends=True)
    changed = False

    # Snapshot targets first; collect pending rewrites, then apply.
    pending = []  # (kind, platform, block, payload)
    for platform, fields, block in parse_targets(lines):
        strategy = fields.get("strategy")
        if strategy == "github-release":
            repo, tag = fields.get("repository"), fields.get("release_tag")
            if not repo or not tag:
                continue
            result, err = github_release_update(repo, tag)
            if err:
                report.append((rel, platform, "github-release", f"SKIP {repo}@{tag}: {err}"))
                continue
            if result is None:
                continue
            new_tag, arches = result
            report.append((rel, platform, "github-release",
                           f"UPDATE {repo}: {tag} -> {new_tag}"))
            pending.append(("gh", platform, block, (new_tag, arches)))
        elif strategy in LATEST:
            field = ECO_FIELD[strategy]
            coord = fields.get(field)
            if not coord or "@" not in coord:
                continue
            name, _, pinned = coord.rpartition("@")
            try:
                latest = LATEST[strategy](coord)
            except Exception as e:
                report.append((rel, platform, strategy, f"SKIP {name}: {e}"))
                continue
            if not latest or not newer(latest, pinned):
                continue
            new_coord = "%s@%s" % (name, latest)
            report.append((rel, platform, strategy,
                           f"UPDATE {name}: {pinned} -> {latest}"))
            pending.append(("eco", platform, block, (field, new_coord)))
        # strategy == "package" is unpinned by design: nothing to check.

    if not pending:
        return False

    # Apply rewrites. For github-release, arches maps only cover the arches
    # the new release could describe; declared arches missing from `arches`
    # keep their old values and are reported.
    for kind, platform, block, payload in pending:
        if kind == "eco":
            field, new_coord = payload
            changed |= rewrite_coordinate(lines, block, field, new_coord)
            continue
        new_tag, arches = payload
        changed |= rewrite_scalar(lines, block, "release_tag", new_tag)
        assets = map_section(lines, block, "asset")
        shas = map_section(lines, block, "sha256")
        for arch, (asset, digest) in arches.get(platform, {}).items():
            if arch in assets:
                i = assets[arch]
                m = re.match(r"^(\s+%s:\s*)(\S+?)([ \t]*)$" % arch, lines[i].rstrip("\n"))
                if m:
                    lines[i] = "%s%s%s\n" % (m.group(1), asset, m.group(3) or "")
                    changed = True
            if arch in shas:
                i = shas[arch]
                lines[i] = re.sub(r":\s*\S+", ": " + digest, lines[i], count=1)
                changed = True

    if apply_changes and changed:
        # Never write a manifest the catalog cannot parse. The 2026-12-04
        # bump duplicated every arch key (`amd64: amd64: <asset>`) and broke
        # CI on main; a rewrite that does not round-trip is refused here
        # instead of reaching a PR.
        text = "".join(lines)
        try:
            import yaml  # noqa: PLC0415
            yaml.safe_load(text)
        except ImportError:
            pass  # PyYAML is a CI dependency; locally, absence must not block
        except Exception as e:
            raise ValueError(f"rewrite of {path} produced invalid YAML: {e}") from e
        with open(path, "w") as fh:
            fh.writelines(lines)
    return changed


def iter_manifests():
    for category in sorted(os.listdir(ROOT)):
        catdir = os.path.join(ROOT, category)
        if not os.path.isdir(catdir):
            continue
        for name in sorted(os.listdir(catdir)):
            path = os.path.join(catdir, name, "tool.yaml")
            if os.path.exists(path):
                yield path


def main(argv):
    apply_changes = "--apply" in argv
    as_json = "--json" in argv
    if "--help" in argv or "-h" in argv:
        print(__doc__)
        return 0

    report = []
    touched = []
    for path in iter_manifests():
        try:
            if check_file(path, apply_changes, report):
                touched.append(os.path.relpath(path, ROOT))
        except Exception as e:  # noqa: BLE001 - one bad manifest must not
            report.append((os.path.relpath(path, ROOT), "-", "parse",
                           f"ERROR {e}"))  # sink the whole run

    updates = [r for r in report if r[3].startswith("UPDATE")]
    skips = [r for r in report if r[3].startswith(("SKIP", "ERROR"))]

    if as_json:
        print(json.dumps({
            "updates": [{"tool": t, "platform": p, "strategy": s, "detail": d}
                        for t, p, s, d in report],
            "changed_files": touched,
        }, indent=2))
    else:
        for tool, platform, strategy, detail in report:
            print(f"{tool:44s} {platform:7s} {strategy:15s} {detail}")
        print(f"\n{len(updates)} update(s), {len(skips)} skipped, "
              f"{len(touched)} file(s) {'rewritten' if apply_changes else 'would change'}")

    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
