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

import io
import json
import os
import re
import sys
import tarfile
import urllib.error
import urllib.parse
import urllib.request
import zipfile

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
    ("darwin", "amd64"): ["x86_64-apple-darwin", "amd64-apple-darwin", "x86_64-apple", "darwin-amd64", "macos-amd64", "apple-darwin-x86_64", "x86_64-apple-darwin-gnu", "darwin_amd64", "macos_amd64", "osx-amd64", "macos-x64", "darwin-x64", "macos_x64", "darwin_x64", "darwin-x86_64", "macos-x86_64", "osx-x64", "darwin_x86_64", "macos_x86_64"],
    ("darwin", "arm64"): ["aarch64-apple-darwin", "arm64-apple-darwin", "aarch64-apple", "darwin-arm64", "macos-arm64", "apple-darwin-aarch64", "darwin_arm64", "macos_arm64", "osx-arm64", "darwin-aarch64", "macos-aarch64"],
    ("linux", "amd64"): ["x86_64-unknown-linux-gnu", "x86_64-unknown-linux-musl", "x86_64-linux-gnu", "amd64-unknown-linux-gnu", "linux-amd64", "x86_64-unknown-linux", "linux_amd64", "linux_x86_64", "linux-x64", "linux-x86_64", "linux_x64", "x86_64-linux", "amd64-linux"],
    ("linux", "arm64"): ["aarch64-unknown-linux-gnu", "aarch64-unknown-linux-musl", "aarch64-linux-gnu", "arm64-unknown-linux-gnu", "linux-arm64", "aarch64-unknown-linux", "linux_arm64", "linux_aarch64", "linux-aarch64"],
}
ARCH_SUFFIX = (".tar.gz", ".tgz", ".zip", ".tar.xz", ".gz", ".xz")
# Assets that are never the installable payload: checksums, signatures and
# metadata sidecars. Bare executables (hex, br-style single-file releases)
# carry none of ARCH_SUFFIX, so pick_asset falls back to them explicitly
# instead of reporting "no matching archives" forever.
NON_ASSET_SUFFIX = (".sha256", ".sha512", ".sig", ".asc", ".txt", ".json",
                    ".sbom", ".pem", ".crt", ".md", ".yml", ".yaml", ".exe",
                    ".msi", ".dmg", ".pkg")

_release_cache = {}


def release_for(repo, tag):
    key = (repo, tag)
    if key not in _release_cache:
        _release_cache[key] = gh_release(repo, tag)
    return _release_cache[key]


# Variant words that mark a non-plain build of the same platform/arch:
# bun publishes bun-linux-x64.zip beside -baseline (no-AVX2), -musl,
# -profile (profiling symbols) and combinations thereof. None is the
# build a general catalog should pin when the plain one exists, but
# each is still installable, so they rank BEHIND the plain asset
# instead of being excluded — a tool that only ships a musl asset
# (zoxide, btop) must keep resolving. A variant word that is part of
# the matched arch token itself (x86_64-unknown-linux-musl) does not
# count: that token is the plain spelling for those upstreams.
VARIANT_TOKENS = ("baseline", "profile", "debug", "musl")


def _variant_penalty(low_name, token):
    rest = low_name.replace(token, "", 1)
    words = re.split(r"[^a-z0-9]+", rest)
    return sum(1 for w in words if w in VARIANT_TOKENS)


def pick_asset_candidates(assets, platform, arch):
    """Every asset name matching the arch tokens, best first.

    Order is archives before bare executables, arch tokens in
    ARCH_TOKENS order, then plain builds before variant builds
    (VARIANT_TOKENS), then names where the arch token ends the stem
    (`bun-linux-x64.zip`) before names carrying extra suffix words,
    then release order. The variant ranking is the bun 1.4.5 lesson:
    release order put bun-linux-x64-android-baseline.zip ahead of
    bun-linux-x64.zip for the same `linux-x64` token, the archive
    really contained a `bun`, and the pin installed an Android
    binary (interpreter /system/bin/linker64, exit 127) on Linux.
    Android/freebsd assets are excluded outright by _wrong_platform;
    baseline/musl/profile/debug merely rank last among equals.

    The full list exists because a token match is not proof of
    payload: atuin publishes atuin-server-x86_64-unknown-linux-gnu
    beside atuin-x86_64-unknown-linux-gnu, both match the linux/amd64
    token, and release order put the server first. The archive-member
    check below walks this list until an asset actually contains the
    binary the manifest expects.
    """
    names = [a["name"] for a in assets]
    archives = [n for n in names if n.lower().endswith(ARCH_SUFFIX)]
    # Bare executables: a release asset that is the binary itself (hex
    # publishes `hex-3.7.0-linux-x64` with no archive wrapper). Anything
    # with a sidecar/metadata suffix is excluded; archives win ties so
    # existing behavior for archive releases is unchanged.
    bare = [n for n in names
            if n not in archives
            and not n.lower().endswith(NON_ASSET_SUFFIX)
            and "checksum" not in n.lower()]
    scored = []
    seen = set()
    for cls, candidates in enumerate((archives, bare)):
        for seq, name in enumerate(candidates):
            low = name.lower()
            if _wrong_platform(low, platform):
                continue
            for token_idx, token in enumerate(ARCH_TOKENS[(platform, arch)]):
                if token not in low:
                    continue
                if name in seen:
                    break
                seen.add(name)
                after = low.split(token, 1)[1]
                plain_stem = after == "" or after.startswith(
                    tuple(s for s in ARCH_SUFFIX))
                scored.append((cls, token_idx,
                               _variant_penalty(low, token),
                               0 if plain_stem else 1, seq, name))
                break
    scored.sort(key=lambda s: s[:5])
    return [s[5] for s in scored]


def pick_asset(assets, platform, arch):
    candidates = pick_asset_candidates(assets, platform, arch)
    return candidates[0] if candidates else None


# Operating systems that are neither linux nor darwin. An asset naming
# one is never the payload for either catalog platform, however well
# its arch token matches: bun-linux-x64-android.zip matches the
# linux/amd64 token `linux-x64` and installs a binary linked against
# Android's /system/bin/linker64. Excluded, not merely deprioritised —
# there is no machine this catalog targets where it runs.
_FOREIGN_OS = ("windows", "android", "freebsd", "openbsd", "netbsd",
               "illumos", "solaris")


def _wrong_platform(name, platform):
    if any(os_name in name for os_name in _FOREIGN_OS):
        return True
    if platform == "darwin":
        return "linux" in name
    return "darwin" in name or "apple" in name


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


# --------------------------------------------------------------------------
# archive-member verification
#
# A coordinate can be internally consistent and still install nothing:
# atuin's amd64 assets named atuin-server-*.tar.gz with the server
# archive's own sha256, so the digest gate passed and every install
# died at "archive does not contain the expected binary". The digest
# proves the bytes are the ones the manifest describes; only opening
# the archive proves the manifest describes the right bytes. The
# functions here mirror internal/installer/archive.go: format is
# sniffed from content (zip, then xz, then bare executable, else
# gzip-tar), and the expected binary must appear as a regular file
# whose basename matches — a symlink member does not count, because
# the installer's tar path requires TypeReg.
# --------------------------------------------------------------------------

class ArchiveUnreadable(Exception):
    """Asset bytes claim to be an archive the installer cannot unpack."""


_EXECUTABLE_MAGICS = (
    b"\x7fELF",                    # ELF
    b"\xfe\xed\xfa\xce", b"\xfe\xed\xfa\xcf",  # Mach-O 32/64 BE
    b"\xce\xfa\xed\xfe", b"\xcf\xfa\xed\xfe",  # Mach-O 32/64 LE
    b"\xca\xfe\xba\xbe", b"\xbe\xba\xfe\xca",  # Mach-O universal
    b"#!/bin", b"#!/usr", b"#!/bas",          # shebang scripts
)


def sniff_asset_kind(head):
    """'zip' | 'xz' | 'gz' | 'bare' | 'unknown', from the first bytes."""
    if head[:2] == b"PK":
        return "zip"
    if head[:6] == b"\xfd7zXZ\x00":
        return "xz"
    for magic in _EXECUTABLE_MAGICS:
        if head[:len(magic)] == magic:
            return "bare"
    if head[:2] == b"\x1f\x8b":
        return "gz"
    return "unknown"


def archive_member_names(data):
    """Regular-file member names of an asset, or None for a bare binary.

    None means the asset IS the executable (the installer installs it
    as-is under the expected name), so there is no member list to
    check. Raises ArchiveUnreadable for bytes the installer would
    also refuse: a corrupt zip/xz, or a gzip stream that is not a
    tar — those coordinates cannot install and must not read as a
    pass.
    """
    kind = sniff_asset_kind(data[:32])
    if kind == "bare":
        return None
    if kind == "zip":
        try:
            zf = zipfile.ZipFile(io.BytesIO(data))
            return [i.filename for i in zf.infolist() if not i.is_dir()]
        except (zipfile.BadZipFile, RuntimeError) as e:
            raise ArchiveUnreadable(f"unreadable zip: {e}") from e
    if kind in ("xz", "gz"):
        mode = "r:xz" if kind == "xz" else "r:gz"
        try:
            tf = tarfile.open(fileobj=io.BytesIO(data), mode=mode)
            return [m.name for m in tf.getmembers() if m.isfile()]
        except (tarfile.TarError, EOFError, OSError) as e:
            raise ArchiveUnreadable(f"unreadable {kind} tar: {e}") from e
    raise ArchiveUnreadable(
        f"unrecognized asset content (head {data[:8].hex()}); the "
        f"installer would refuse these bytes as a corrupt gzip")


def archive_contains_binary(data, want):
    """True/False, or None when the asset is a bare executable.

    The match is on the member basename, so a version-directory
    wrapper ("atuin-1.0-linux/atuin") counts, exactly as in the
    installer.
    """
    names = archive_member_names(data)
    if names is None:
        return None
    return any(n.rsplit("/", 1)[-1] == want for n in names)


def fetch_asset_bytes(url):
    """Download a release asset's bytes."""
    req = urllib.request.Request(url, headers={"User-Agent": "aes-catalog-updater"})
    with urllib.request.urlopen(req, timeout=180) as r:
        return r.read()


def asset_download_url(assets, name, repo, tag):
    for a in assets:
        if a.get("name") == name and a.get("browser_download_url"):
            return a["browser_download_url"]
    return f"https://github.com/{repo}/releases/download/{tag}/{name}"


def github_release_update(repo, current_tag, declared, binaries=None):
    """Return (new_tag, {platform: {arch: (asset, sha256)}}) for the newer
    release, or None when upstream has not moved.

    `declared` is {platform: {arch, ...}} — the arches the manifest
    currently pins. Every declared arch must resolve to an asset with a
    digest at the new tag; if any cannot, the whole tool is skipped.
    Bumping release_tag while leaving one arch's asset/sha at the old
    release is how the 2026-12-04 bot commit produced six dead
    coordinates (lazygit/hex 404, br stale sha): the manifest then
    describes bytes that do not exist at the tag it names.

    `binaries` is {platform: {arch: expected_binary}} — the filename
    the installer will look for inside the archive (the manifest's
    `binary:` map, else the tool name). When given, a candidate asset
    must also PROVE it contains that binary before the bump is
    written: token-matching asset names are walked in pick order, the
    first whose archive contains the binary wins, and a tool where no
    candidate qualifies is skipped whole. Without this, the picker
    happily re-pins atuin's server asset on every bump — right arch
    token, right digest, wrong payload. When `binaries` is None the
    member check is skipped (unit tests for the older guards).
    """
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
    for platform, arches in declared.items():
        for arch in sorted(arches):
            candidates = pick_asset_candidates(assets, platform, arch)
            if not candidates:
                return None, (f"declared arch {platform}/{arch} has no matching "
                              f"asset in {latest}; not bumping {current_tag}")
            if binaries is None:
                name = candidates[0]
                digest = asset_digest(assets, name)
                if not digest:
                    return None, (f"{platform}/{arch}: no checksum for {name} in "
                                  f"{latest}; not bumping {current_tag}")
                out.setdefault(platform, {})[arch] = (name, digest)
                continue
            want = binaries.get(platform, {}).get(arch)
            chosen = None
            tried = []
            for name in candidates:
                digest = asset_digest(assets, name)
                if not digest:
                    tried.append(f"{name} (no checksum)")
                    continue
                url = asset_download_url(assets, name, repo, latest)
                try:
                    data = fetch_asset_bytes(url)
                except Exception as e:  # noqa: BLE001 - unproven is unproven
                    return None, (f"{platform}/{arch}: could not download {name} "
                                  f"from {latest} to prove its contents ({e}); "
                                  f"not bumping {current_tag}")
                try:
                    contains = archive_contains_binary(data, want)
                except ArchiveUnreadable as e:
                    tried.append(f"{name} ({e})")
                    continue
                if contains is False:
                    tried.append(f"{name} (no {want!r} member)")
                    continue
                chosen = (name, digest)
                break
            if chosen is None:
                return None, (f"{platform}/{arch}: no asset in {latest} contains "
                              f"the expected binary {want!r} (tried "
                              f"{'; '.join(tried)}); not bumping {current_tag}")
            out.setdefault(platform, {})[arch] = chosen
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


def npm_engines_node(name, version):
    """The `engines.node` range a specific npm release declares, or None."""
    data = fetch_json(
        "https://registry.npmjs.org/"
        + urllib.parse.quote(name, safe="") + "/" + urllib.parse.quote(version, safe="")
    )
    return (data.get("engines") or {}).get("node")


def _version_tuple(text):
    parts = []
    for p in text.split("."):
        digits = re.match(r"\d+", p)
        parts.append(int(digits.group()) if digits else 0)
    while len(parts) < 3:
        parts.append(0)
    return tuple(parts[:3])


def engines_floor(range_str):
    """Lowest Node version an engines range admits, as a tuple.

    Handles the shapes registries actually publish: ">=22.12.0", "^18",
    ">=16.0.0", "18.x", ">=20 <23" (lower bound wins), "*" / "" / None
    (no constraint). Only the lower bound matters here: it is compared
    against the catalog's node floor to decide whether the bumped tool
    can even start on the Node aes installs.
    """
    if not range_str:
        return (0, 0, 0)
    bounds = []
    for m in re.finditer(r"(>=|>|<=|<|\^|~)?\s*v?(\d+(?:\.\d+){0,2})", range_str):
        if m.group(1) in ("<", "<="):
            continue  # an upper bound is not a floor
        bounds.append(_version_tuple(m.group(2)))
    return max(bounds) if bounds else (0, 0, 0)


def node_floor_linux():
    """The linux verify floor of the catalog's `node` tool, as a tuple.

    Parsed line-based from tools/runtime/node/tool.yaml (the `min:` map
    under verify.version). Returns None when it cannot be read, in
    which case the engines check is skipped rather than guessed.
    """
    path = os.path.join(ROOT, "runtime", "node", "tool.yaml")
    try:
        text = open(path).read()
    except OSError:
        return None
    m = re.search(r"^\s+min:\s*\n(?:\s+.*\n)*?\s+linux:\s*\"?([0-9][0-9.]*)\"?",
                  text, re.M)
    if not m:
        m = re.search(r"^\s+min:\s*\"?([0-9][0-9.]*)\"?\s*$", text, re.M)
    return _version_tuple(m.group(1)) if m else None


def npm_bump_decision(name, latest):
    """(allowed, reason) for bumping an npm pin to `latest`.

    A bump whose engines.node lower bound sits above the catalog's node
    floor installs cleanly and then dies at startup — wrangler 4.x on
    Node 18 is the measured case. Such bumps are skipped with the
    reason reported; a human can still pin them deliberately (some
    packages ship native binaries whose engines field overstates the
    runtime need, which is exactly the judgement a bot must not make).
    """
    engines = npm_engines_node(name, latest)
    need = engines_floor(engines)
    floor = node_floor_linux()
    if floor is not None and need > floor:
        return False, (f"engines.node {engines!r} needs Node "
                       f"{'.'.join(map(str, need))}+, above catalog node "
                       f"floor {'.'.join(map(str, floor))}")
    return True, None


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


def verify_gh_rewrite(lines, block, platform, new_tag, arches, declared):
    """Prove a staged github-release rewrite describes the new release.

    Returns an error string, or None when every declared arch in the
    rewritten block names the asset and digest the new release
    published for it and release_tag is the new tag.
    """
    start, end = block
    tag_seen = None
    for i in range(start, end):
        m = re.match(r"^    release_tag:\s*(\S+)\s*$", lines[i])
        if m:
            tag_seen = m.group(1)
            break
    if tag_seen != new_tag:
        return f"release_tag is {tag_seen!r}, expected {new_tag!r}"
    assets = map_section(lines, block, "asset")
    shas = map_section(lines, block, "sha256")
    for arch in sorted(declared.get(platform, ())):
        want = arches.get(platform, {}).get(arch)
        if want is None:
            return f"declared arch {platform}/{arch} missing from new release data"
        asset, digest = want
        if arch not in assets or arch not in shas:
            return f"declared arch {platform}/{arch} lost its asset/sha256 line"
        am = ARCH_RE.match(lines[assets[arch]])
        sm = ARCH_RE.match(lines[shas[arch]])
        if not am or am.group(2) != asset:
            return f"{platform}/{arch} asset is {am.group(2) if am else None!r}, expected {asset!r}"
        if not sm or sm.group(2) != digest:
            return f"{platform}/{arch} sha256 does not match the new release digest"
    return None


def manifest_binaries(lines, block, declared_arches):
    """{arch: expected binary} for one platform block.

    The manifest's `binary:` map wins per arch; the tool name is the
    fallback — the same two sources, in the same order, as
    Action.binaryName in internal/installer.
    """
    name = None
    for line in lines:
        m = re.match(r"^name:\s*(\S+)\s*$", line)
        if m:
            name = m.group(1)
            break
    declared_bins = {}
    for arch, idx in map_section(lines, block, "binary").items():
        am = ARCH_RE.match(lines[idx])
        if am:
            declared_bins[arch] = am.group(2)
    return {arch: declared_bins.get(arch, name) for arch in declared_arches}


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
            declared = {platform: set(map_section(lines, block, "asset"))}
            if not declared[platform]:
                report.append((rel, platform, "github-release",
                               f"SKIP {repo}@{tag}: no asset map to check against"))
                continue
            binaries = {platform: manifest_binaries(lines, block,
                                                    declared[platform])}
            result, err = github_release_update(repo, tag, declared, binaries)
            if err:
                report.append((rel, platform, "github-release", f"SKIP {repo}@{tag}: {err}"))
                continue
            if result is None:
                continue
            new_tag, arches = result
            report.append((rel, platform, "github-release",
                           f"UPDATE {repo}: {tag} -> {new_tag}"))
            pending.append(("gh", platform, block, (new_tag, arches, declared)))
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
            if strategy == "npm":
                try:
                    allowed, reason = npm_bump_decision(name, latest)
                except Exception as e:
                    report.append((rel, platform, strategy,
                                   f"SKIP {name}: engines check failed: {e}"))
                    continue
                if not allowed:
                    report.append((rel, platform, strategy,
                                   f"SKIP {name}: {pinned} -> {latest} refused: {reason}"))
                    continue
            new_coord = "%s@%s" % (name, latest)
            report.append((rel, platform, strategy,
                           f"UPDATE {name}: {pinned} -> {latest}"))
            pending.append(("eco", platform, block, (field, new_coord)))
        # strategy == "package" is unpinned by design: nothing to check.

    if not pending:
        return False

    # Apply rewrites. A github-release rewrite is staged on a scratch
    # copy and verified before it lands: every declared arch must end
    # up naming the new release's asset with the new release's digest,
    # and release_tag must be the new tag. A rewrite that cannot prove
    # that is refused whole — the previous behavior (bump the tag,
    # keep old asset/sha for arches the picker missed) is what created
    # the dead coordinates this guard exists to prevent.
    for kind, platform, block, payload in pending:
        if kind == "eco":
            field, new_coord = payload
            changed |= rewrite_coordinate(lines, block, field, new_coord)
            continue
        new_tag, arches, declared = payload
        scratch = list(lines)
        rewrite_scalar(scratch, block, "release_tag", new_tag)
        assets = map_section(scratch, block, "asset")
        shas = map_section(scratch, block, "sha256")
        for arch, (asset, digest) in arches.get(platform, {}).items():
            if arch in assets:
                i = assets[arch]
                m = re.match(r"^(\s+%s:\s*)(\S+?)([ \t]*)$" % arch, scratch[i].rstrip("\n"))
                if m:
                    scratch[i] = "%s%s%s\n" % (m.group(1), asset, m.group(3) or "")
            if arch in shas:
                i = shas[arch]
                scratch[i] = re.sub(r":\s*\S+", ": " + digest, scratch[i], count=1)
        err = verify_gh_rewrite(scratch, block, platform, new_tag, arches, declared)
        if err:
            report.append((rel, platform, "github-release",
                           f"SKIP rewrite refused: {err}"))
            continue
        lines[:] = scratch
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
