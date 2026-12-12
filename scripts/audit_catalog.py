#!/usr/bin/env python3
"""Audit every github-release coordinate in the catalog against GitHub.

Why this exists, in the shape it actually happened.

A manifest's `sha256:` is the one thing standing between a user and whatever
bytes the release URL serves today. Eight coordinates (of 198 at the time; the
catalog has changed since and the count this script prints is computed, never
hardcoded) were wrong on 2026-09-30 — across beads, dcg, sbh and uv — and every one of them
would have failed at install time with a checksum mismatch, on a machine that
had done nothing wrong. Three of the four tools were `tested: true`.

scripts/release_probe.py is how those values were originally read, and it is
not wrong to use: it reads the release's own `.sha256` sidecar, then a combined
checksums file, then falls back to GitHub's `digest` field. The gap is that all
three of those are things the *publisher* wrote, and a re-uploaded asset leaves
the old sidecar describing bytes that are no longer there. The value is
trustworthy about what the publisher intended and not necessarily about what the
URL now serves.

So this checks the thing that decides the install: the digest GitHub reports for
the asset, at the tag the manifest PINS. Not `releases/latest` — a moving
target will make a correct manifest look wrong and send someone to "fix" a value
that was right, which is how `uv` lost a correct linux/amd64 hash in this very
session.

Usage:
    python3 scripts/audit_catalog.py            # report, exit 1 on any mismatch
    python3 scripts/audit_catalog.py --quiet    # summary only
    python3 scripts/audit_catalog.py --only lazygit,git/hex
                                                # scope to named tools
    python3 scripts/audit_catalog.py --engines  # also check npm engines
    python3 scripts/audit_catalog.py --only wrangler --engines-all
                                                # engines over every npm pin
    python3 scripts/audit_catalog.py --members  # full audit + archives
    python3 scripts/audit_catalog.py --only bun --probe
                                                # + exec-probe linux/amd64

The scoped forms exist for the CI gate: a catalog PR proves the tools it
touched, at the pins it declares, without paying for the whole catalog —
and a PR that moves the `node` tool's floor re-proves every npm pin
against the new floor (--engines-all), because that is the change that
can break tools it did not touch.

Scoped audits also open the archives: a digest match proves the
manifest describes the bytes, not that it describes the right bytes.
atuin's amd64 coordinates named the server asset with the server
archive's own sha256 — every digest check passed, and every install
died on "archive does not contain the expected binary". A scoped run
downloads each in-scope asset and asserts the archive contains a
regular file with the expected binary's name (the manifest `binary:`
map, else the tool name); bare-executable assets are noted and
skipped. Full audits do the same with --members.

--probe goes one step further for linux/amd64 coordinates when the
audit itself runs on linux/amd64 (the CI runner): the expected
binary is extracted and executed once (`--version`, scratch HOME,
10s timeout). Member presence is still not proof the binary can
start — the bun 1.4.5 bump pinned bun-linux-x64-android-baseline.zip,
whose archive contains a perfectly good `bun` linked against
Android's /system/bin/linker64; digest and member checks passed and
every install exited 127. The probe fails ONLY on evidence the
binary cannot execute here (exec format/interpreter error, exit
127): a tool whose --version exits nonzero, prints nothing, or
hangs still started, and judging its version spelling is the
manifest probe's job, not the gate's.

Requires `gh` on PATH and authenticated (or GH_TOKEN/GITHUB_TOKEN set).
Exits 1 when any coordinate is wrong, 2 when the audit could not measure
(API failure, unreadable node floor), so it is usable as a gate and not
only as a thing to read. Both nonzero exits must block a merge: exit 2
means nothing was proven.
"""

import io
import json
import os
import platform
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import urllib.error
import zipfile

# The engines arithmetic lives in catalog_updater.py, where the bump
# guard uses it. Importing it here keeps one computation of "the lowest
# Node this range admits" and "the catalog's node floor" — two copies
# would drift, and the drift would be silent exactly when the gate
# matters.
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import catalog_updater as _updater  # noqa: E402


class AuditApiError(Exception):
    """The GitHub API call itself failed (auth, rate limit, network).

    Distinct from a coordinate being wrong: an API failure means the
    audit measured nothing, and reporting it as 155 mismatches — the
    old behavior when `gh` was unauthenticated — teaches the reader
    to ignore the checker exactly when it matters.
    """

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "tools")

# A platform block: "  darwin:" or "  linux:", then its body at 4 spaces.
PLATFORM_BLOCK = re.compile(r"^  (darwin|linux):\n((?:    .*\n|\n)*)", re.M)
ARCH_ENTRY = re.compile(r"^      (amd64|arm64):\s*(\S+)\s*$", re.M)
SHA_ENTRY = re.compile(r"^      (amd64|arm64):\s*([0-9a-f]{64})\s*$", re.M)

# A sha256 line that is present but not a 64-char hex digest. This is a finding
# in its own right, and it must not be silently skipped: a mutation that
# truncated a hash to 63 characters made the audit report "197 coordinates, 0
# mismatches" — a smaller denominator and a clean bill of health, which is the
# worst possible output for a checker to produce.
MALFORMED_SHA = re.compile(r"^      (amd64|arm64):\s*([0-9a-f]{1,63}|[0-9a-f]{65,})\s*$", re.M)


def section(block, key):
    """The body of a nested `key:` at 4 spaces, or "" when absent."""
    m = re.search(r"^    %s:\n((?:      .*\n|\n)*)" % key, block, re.M)
    return m.group(1) if m else ""


def scalar(block, key):
    m = re.search(r"^    %s:\s*(\S+)" % key, block, re.M)
    return m.group(1) if m else None


def wanted(tool_id, only):
    """True when tool_id ("category/name") passes the --only filter.

    Entries may be bare names ("lazygit") or full ids ("git/lazygit");
    the CI gate derives ids from changed paths, a human types names.
    """
    if not only:
        return True
    return tool_id in only or tool_id.rsplit("/", 1)[-1] in only


def any_tool_matched(only):
    """True when any --only entry names a tool directory that exists."""
    for category in sorted(os.listdir(ROOT)):
        catdir = os.path.join(ROOT, category)
        if not os.path.isdir(catdir):
            continue
        for name in sorted(os.listdir(catdir)):
            if wanted(f"{category}/{name}", only) and os.path.exists(
                    os.path.join(catdir, name, "tool.yaml")):
                return True
    return False


def coordinates(only=None):
    """Every (tool, os, arch, repo, tag, asset, sha) the catalog declares."""
    for category in sorted(os.listdir(ROOT)):
        catdir = os.path.join(ROOT, category)
        if not os.path.isdir(catdir):
            continue
        for name in sorted(os.listdir(catdir)):
            if not wanted(f"{category}/{name}", only):
                continue
            path = os.path.join(catdir, name, "tool.yaml")
            if not os.path.exists(path):
                continue
            text = open(path).read()
            if "strategy: github-release" not in text:
                continue
            for m in PLATFORM_BLOCK.finditer(text):
                os_name, block = m.group(1), m.group(2)
                tag, repo = scalar(block, "release_tag"), scalar(block, "repository")
                # No release_tag means `releases/latest`, which cannot be
                # audited at all: the bytes move and a mismatch is
                # indistinguishable from a stale manifest. That is a finding in
                # its own right, reported by the caller.
                if not tag or not repo:
                    continue
                assets = dict(ARCH_ENTRY.findall(section(block, "asset")))
                sha_block = section(block, "sha256")
                shas = dict(SHA_ENTRY.findall(sha_block))
                broken = dict(MALFORMED_SHA.findall(sha_block))
                for arch in sorted(set(assets) & set(broken) - set(shas)):
                    yield (f"{category}/{name}", os_name, arch, repo, tag,
                           assets[arch], broken[arch])
                for arch in sorted(set(assets) & set(shas)):
                    yield (f"{category}/{name}", os_name, arch, repo, tag,
                           assets[arch], shas[arch])


def unpinned(only=None):
    """github-release targets with no release_tag, which cannot be pinned."""
    found = []
    for category in sorted(os.listdir(ROOT)):
        catdir = os.path.join(ROOT, category)
        if not os.path.isdir(catdir):
            continue
        for name in sorted(os.listdir(catdir)):
            if not wanted(f"{category}/{name}", only):
                continue
            path = os.path.join(catdir, name, "tool.yaml")
            if not os.path.exists(path):
                continue
            text = open(path).read()
            if "strategy: github-release" not in text or "release_tag:" in text:
                continue
            found.append(f"{category}/{name}")
    return found


def npm_pins(only=None):
    """Every (tool, os, package, version) an npm target pins.

    version is None when the coordinate carries no @version: an unpinned
    npm install resolves to whatever the registry serves that day, which
    is the same unauditable shape as a github-release target with no
    release_tag, and the gate reports it the same way.
    """
    for category in sorted(os.listdir(ROOT)):
        catdir = os.path.join(ROOT, category)
        if not os.path.isdir(catdir):
            continue
        for name in sorted(os.listdir(catdir)):
            tool_id = f"{category}/{name}"
            if not wanted(tool_id, only):
                continue
            path = os.path.join(catdir, name, "tool.yaml")
            if not os.path.exists(path):
                continue
            text = open(path).read()
            if "strategy: npm" not in text:
                continue
            for m in PLATFORM_BLOCK.finditer(text):
                os_name, block = m.group(1), m.group(2)
                if scalar(block, "strategy") != "npm":
                    continue
                coord = scalar(block, "npm_package")
                if not coord:
                    continue
                coord = coord.strip("\"'")
                # Scoped names keep their @scope/ prefix; the version is
                # after the LAST @ (catalog_updater.latest_npm splits
                # the same way).
                if coord.startswith("@"):
                    pkg, sep, version = coord.rpartition("@")
                    if not sep or not version:
                        pkg, version = coord, None
                elif "@" in coord:
                    pkg, version = coord.split("@", 1)
                    version = version or None
                else:
                    pkg, version = coord, None
                yield (tool_id, os_name, pkg, version)


def engines_violations(pins):
    """[(tool, os, pkg, version, engines, need, floor)] above the floor.

    The check the wrangler 4.x bump needed: a pin whose engines.node
    lower bound sits above the Node the catalog installs verifies
    cleanly and dies at startup. Raises AuditApiError when the floor
    cannot be read or the registry cannot answer — a gate that cannot
    measure must say so (exit 2), never report a clean catalog.
    """
    floor = _updater.node_floor_linux()
    if floor is None:
        raise AuditApiError(
            "cannot read the node tool's linux floor from "
            "tools/runtime/node/tool.yaml; the engines check measured "
            "nothing")
    bad = []
    seen = {}
    for tool_id, os_name, pkg, version in pins:
        if version is None:
            continue  # reported as unpinned by the caller
        key = (pkg, version)
        if key not in seen:
            try:
                seen[key] = _updater.npm_engines_node(pkg, version)
            except (urllib.error.URLError, ValueError) as e:
                raise AuditApiError(
                    f"npm registry lookup for {pkg}@{version} failed: {e}"
                ) from e
        engines = seen[key]
        need = _updater.engines_floor(engines)
        if need > floor:
            bad.append((tool_id, os_name, pkg, version, engines, need, floor))
    return bad


def gh_ready():
    """None when `gh api` can be trusted to answer, else the reason not."""
    if shutil.which("gh") is None:
        return "`gh` is not on PATH"
    out = subprocess.run(["gh", "auth", "status"],
                         capture_output=True, text=True)
    if out.returncode != 0 and not (os.environ.get("GH_TOKEN")
                                    or os.environ.get("GITHUB_TOKEN")):
        return ("`gh` is not authenticated (run `gh auth login`, or set "
                "GH_TOKEN); without auth every lookup fails and the audit "
                "would report the whole catalog as missing")
    return None


def _release_json(repo, tag, cache):
    """The release payload for (repo, tag), None when the tag is absent.

    Raises AuditApiError for every other failure — auth, rate limit,
    network, malformed JSON — so the caller can abort instead of
    counting an environment problem as catalog damage.
    """
    key = (repo, tag)
    if key not in cache:
        out = subprocess.run(
            ["gh", "api", f"repos/{repo}/releases/tags/{tag}"],
            capture_output=True, text=True,
        )
        if out.returncode != 0:
            err = (out.stderr or out.stdout or "").strip()
            if "HTTP 404" in err or "Not Found" in err:
                cache[key] = None
            else:
                raise AuditApiError(
                    f"gh api repos/{repo}/releases/tags/{tag} failed: "
                    f"{err.splitlines()[-1] if err else 'exit ' + str(out.returncode)}")
        else:
            try:
                cache[key] = json.loads(out.stdout)
            except ValueError as e:
                raise AuditApiError(
                    f"gh api repos/{repo}/releases/tags/{tag} returned "
                    f"unparseable output: {e}") from e
    return cache[key]


def release_assets(repo, tag, cache):
    """{asset: digest} for a release, None when the tag does not exist."""
    rel = _release_json(repo, tag, cache)
    if rel is None:
        return None
    return {a["name"]: a.get("digest", "") for a in rel.get("assets", [])}


def release_download_urls(repo, tag, cache):
    """{asset: browser_download_url}, {} when the tag does not exist."""
    rel = _release_json(repo, tag, cache)
    if rel is None:
        return {}
    return {a["name"]: a.get("browser_download_url", "")
            for a in rel.get("assets", [])}


_binary_cache = {}


def expected_binary(tool_id, os_name, arch):
    """The filename the installer looks for inside the tool's archive.

    The manifest's per-arch `binary:` map wins; the tool name is the
    fallback — Action.binaryName's two sources, in its order.
    """
    if tool_id not in _binary_cache:
        path = os.path.join(ROOT, *tool_id.split("/"), "tool.yaml")
        text = open(path).read()
        m = re.search(r"^name:\s*(\S+)", text, re.M)
        name = m.group(1) if m else tool_id.rsplit("/", 1)[-1]
        per_os = {}
        for pm in PLATFORM_BLOCK.finditer(text):
            bins = dict(ARCH_ENTRY.findall(section(pm.group(2), "binary")))
            assets = dict(ARCH_ENTRY.findall(section(pm.group(2), "asset")))
            per_os[pm.group(1)] = {a: bins.get(a, name) for a in assets}
        _binary_cache[tool_id] = per_os
    return _binary_cache[tool_id][os_name][arch]


def member_check(rows, cache, bytes_cache=None):
    """Archive-member verdicts for coordinates present upstream.

    rows are coordinates whose asset exists at the pinned tag. Each
    asset is downloaded and opened: the archive must contain a
    regular file whose basename is the expected binary, mirroring
    the installer's extraction. Returns (missing, bare, checked):
    missing is [(row, want, detail)] for archives without the binary
    or unreadable as archives, bare is [row] for bare executables
    (no member list exists; the installer installs the bytes as-is).
    A download failure raises AuditApiError — a gate that cannot
    fetch the bytes measured nothing and must say so.
    """
    missing, bare, checked = [], [], 0
    seen = {}
    for row in rows:
        tool, os_name, arch, repo, tag, asset, _declared = row
        want = expected_binary(tool, os_name, arch)
        key = (repo, tag, asset, want)
        if key not in seen:
            url = release_download_urls(repo, tag, cache).get(asset) or \
                f"https://github.com/{repo}/releases/download/{tag}/{asset}"
            try:
                data = _updater.fetch_asset_bytes(url)
            except Exception as e:  # noqa: BLE001 - any fetch failure is unmeasured
                raise AuditApiError(
                    f"downloading {asset} from {repo}@{tag} failed: {e}") from e
            if bytes_cache is not None:
                # Shared with probe_check so a scoped gate downloads
                # each asset once, however many checks open it.
                bytes_cache[key] = data
            try:
                seen[key] = _updater.archive_contains_binary(data, want)
            except _updater.ArchiveUnreadable as e:
                seen[key] = e
        verdict = seen[key]
        checked += 1
        if verdict is None:
            bare.append(row)
        elif isinstance(verdict, _updater.ArchiveUnreadable):
            missing.append((row, want, str(verdict)))
        elif not verdict:
            missing.append((row, want,
                            "archive contains no regular file named "
                            f"{want!r}"))
    return missing, bare, checked


def extract_binary(data, want):
    """The expected binary's bytes out of an asset, or None.

    None means the archive holds no regular file named `want` (the
    member check already reports that); a bare-executable asset IS
    the binary, so its bytes come back as-is.
    """
    kind = _updater.sniff_asset_kind(data[:32])
    if kind == "bare":
        return data
    try:
        if kind == "zip":
            zf = zipfile.ZipFile(io.BytesIO(data))
            for info in zf.infolist():
                if not info.is_dir() and \
                        info.filename.rsplit("/", 1)[-1] == want:
                    return zf.read(info)
            return None
        if kind in ("xz", "gz"):
            mode = "r:xz" if kind == "xz" else "r:gz"
            tf = tarfile.open(fileobj=io.BytesIO(data), mode=mode)
            for member in tf.getmembers():
                if member.isfile() and \
                        member.name.rsplit("/", 1)[-1] == want:
                    fh = tf.extractfile(member)
                    return fh.read() if fh else None
            return None
    except Exception:  # noqa: BLE001 - unreadable is the member check's finding
        return None
    return None


def probe_binary(data, want):
    """(ok, detail): can this binary start on this machine at all?

    Runs `<binary> --version` once in a scratch HOME with a 10s
    budget. Only exec-level failure counts against the coordinate —
    OSError from execve (missing interpreter such as Android's
    /system/bin/linker64, wrong-arch ENOEXEC) or exit 127 (the
    dynamic loader refusing). Any other exit code, and even a
    timeout, proves the binary started; whether --version is the
    right spelling is the manifest's verify probe, already proven
    by Layer 1/2, and re-judging it here would fail tools like
    srps/gofmt whose version output is presence-only by design.
    """
    blob = extract_binary(data, want)
    if blob is None:
        return True, "no binary member to probe (member check reports it)"
    with tempfile.TemporaryDirectory(prefix="aes-probe-") as tmp:
        path = os.path.join(tmp, want)
        with open(path, "wb") as fh:
            fh.write(blob)
        os.chmod(path, 0o755)
        env = {"PATH": os.environ.get("PATH", "/usr/bin:/bin"),
               "HOME": tmp}
        try:
            proc = subprocess.run(
                [path, "--version"], cwd=tmp, env=env,
                stdin=subprocess.DEVNULL, capture_output=True,
                text=True, timeout=10)
        except OSError as e:
            return False, f"binary cannot execute here: {e}"
        except subprocess.TimeoutExpired:
            return True, "started (still running at 10s; killed)"
        if proc.returncode == 127:
            tail = (proc.stderr or proc.stdout or "").strip().splitlines()
            return False, ("binary exited 127"
                           + (f": {tail[-1]}" if tail else ""))
        return True, f"started (exit {proc.returncode})"


def probe_check(rows, cache, bytes_cache=None):
    """Exec-probe verdicts for linux/amd64 rows. (bad, checked, skipped)

    Only linux/amd64 coordinates, and only when this audit runs on
    linux/amd64 — the CI catalog-gate runner. Elsewhere every row is
    skipped and counted, never silently passed: the caller prints
    the skip so a green gate on the wrong host does not read as
    proof. A download failure raises AuditApiError, same contract
    as member_check.
    """
    rows = [r for r in rows if r[1] == "linux" and r[2] == "amd64"]
    if platform.system() != "Linux" or \
            platform.machine() not in ("x86_64", "AMD64"):
        return [], 0, len(rows)
    bad, checked = [], 0
    seen = {}
    for row in rows:
        tool, os_name, arch, repo, tag, asset, _declared = row
        want = expected_binary(tool, os_name, arch)
        key = (repo, tag, asset, want)
        if key not in seen:
            data = (bytes_cache or {}).get(key)
            if data is None:
                url = release_download_urls(repo, tag, cache).get(asset) or \
                    f"https://github.com/{repo}/releases/download/{tag}/{asset}"
                try:
                    data = _updater.fetch_asset_bytes(url)
                except Exception as e:  # noqa: BLE001
                    raise AuditApiError(
                        f"downloading {asset} from {repo}@{tag} failed: {e}"
                    ) from e
            seen[key] = probe_binary(data, want)
        ok, detail = seen[key]
        checked += 1
        if not ok:
            bad.append((row, want, detail))
    return bad, checked, 0


def parse_only(argv):
    """The --only tool filter as a set, or None for the whole catalog."""
    for i, arg in enumerate(argv):
        if arg == "--only" and i + 1 < len(argv):
            return {t.strip() for t in argv[i + 1].split(",") if t.strip()}
        if arg.startswith("--only="):
            return {t.strip() for t in arg[7:].split(",") if t.strip()}
    return None


def main():
    quiet = "--quiet" in sys.argv
    only = parse_only(sys.argv)
    engines_all = "--engines-all" in sys.argv
    check_engines = engines_all or "--engines" in sys.argv

    cache = {}
    rows = list(coordinates(only))
    pins = list(npm_pins(None if engines_all else only)) if check_engines else []
    loose = unpinned(only)
    check_probe = "--probe" in sys.argv

    if only and not any_tool_matched(only):
        # A gate scoped to tools that do not exist proves nothing and
        # must not read as a pass: the usual cause is a typo in the
        # workflow's changed-tool derivation.
        print(f"audit aborted: --only {sorted(only)} matched no catalog tool",
              file=sys.stderr)
        return 2

    if rows:
        not_ready = gh_ready()
        if not_ready:
            print(f"audit aborted: {not_ready}", file=sys.stderr)
            return 2
    bad = 0
    present = []

    for tool, os_name, arch, repo, tag, asset, declared in rows:
        try:
            digests = release_assets(repo, tag, cache)
        except AuditApiError as e:
            print(f"API-ERROR     {e}", file=sys.stderr)
            print("audit aborted: the catalog was not measured; "
                  "fix the API failure and re-run", file=sys.stderr)
            return 2
        if digests is None:
            if not quiet:
                print(f"TAG-MISSING   {tool:34s} {os_name}/{arch}  {repo}@{tag}")
            bad += 1
            continue
        actual = digests.get(asset, "").replace("sha256:", "")
        if not actual:
            if not quiet:
                print(f"ASSET-MISSING {tool:34s} {os_name}/{arch}  {asset!r} "
                      f"is not in {repo}@{tag}")
            bad += 1
            continue
        present.append((tool, os_name, arch, repo, tag, asset, declared))
        if actual != declared:
            if not quiet:
                print(f"SHA-WRONG     {tool:34s} {os_name}/{arch}  {asset}")
                print(f"               declared {declared}")
                print(f"               upstream {actual}")
            bad += 1

    # Archive-member check: the digest proves the manifest describes
    # the bytes; opening the archive proves it describes the RIGHT
    # bytes. atuin's server asset passed every digest check while
    # containing no `atuin` at all. Runs for scoped (--only) audits —
    # the CI gate proves the tools a PR touched, contents included —
    # and for full audits that ask with --members.
    check_members = only is not None or "--members" in sys.argv
    members_bad = 0
    members_checked = 0
    bytes_cache = {}
    if check_members and present:
        try:
            missing, bare, members_checked = member_check(
                present, cache, bytes_cache)
        except AuditApiError as e:
            print(f"API-ERROR     {e}", file=sys.stderr)
            print("audit aborted: archive contents were not measured; "
                  "fix the failure and re-run", file=sys.stderr)
            return 2
        for (tool, os_name, arch, repo, tag, asset, _d), want, detail in missing:
            members_bad += 1
            if not quiet:
                print(f"BINARY-MISSING {tool:33s} {os_name}/{arch}  {asset}")
                print(f"               {detail}")
        if bare and not quiet:
            print(f"\nBARE-ASSET    {len(bare)} asset(s) are bare executables "
                  f"(no archive members to check):")
            for tool, os_name, arch, repo, tag, asset, _d in bare:
                print(f"               {tool} {os_name}/{arch} {asset}")

    if loose and not quiet:
        print(f"\nUNPINNED      {len(loose)} github-release target(s) with no "
              f"release_tag, which cannot be audited:")
        for t in loose:
            print(f"               {t}")

    engines_bad = 0
    npm_loose = [p for p in pins if p[3] is None]
    if check_engines:
        try:
            violations = engines_violations(pins)
        except AuditApiError as e:
            print(f"API-ERROR     {e}", file=sys.stderr)
            print("audit aborted: the engines check measured nothing; "
                  "fix the failure and re-run", file=sys.stderr)
            return 2
        for tool_id, os_name, pkg, version, engines, need, floor in violations:
            engines_bad += 1
            if not quiet:
                print(f"ENGINES-BAD   {tool_id:34s} {os_name}  {pkg}@{version} "
                      f"engines.node {engines!r} needs Node "
                      f"{'.'.join(map(str, need))}+, above catalog node "
                      f"floor {'.'.join(map(str, floor))}")
        if npm_loose and not quiet:
            print(f"\nUNPINNED-NPM  {len(npm_loose)} npm target(s) with no "
                  f"@version pin, which cannot be audited:")
            for tool_id, os_name, pkg, _ in npm_loose:
                print(f"               {tool_id} {os_name} {pkg}")

    # Exec probe (--probe): member presence proved the archive holds
    # a file with the right name; the bun android pin proved that is
    # not the same as a binary that can start. linux/amd64 rows
    # only, on a linux/amd64 host only; skips are printed, not hidden.
    probe_bad = 0
    probe_checked = 0
    probe_skipped = 0
    if check_probe and present:
        try:
            unusable, probe_checked, probe_skipped = probe_check(
                present, cache, bytes_cache)
        except AuditApiError as e:
            print(f"API-ERROR     {e}", file=sys.stderr)
            print("audit aborted: binary probes were not measured; "
                  "fix the API failure and re-run", file=sys.stderr)
            return 2
        for (tool, os_name, arch, repo, tag, asset, _d), want, detail in unusable:
            probe_bad += 1
            if not quiet:
                print(f"BINARY-UNUSABLE {tool:31s} {os_name}/{arch}  {asset}")
                print(f"               {want}: {detail}")

    print(f"coordinates: {len(rows)}  mismatches: {bad}  unpinned: {len(loose)}")
    if check_members:
        print(f"archive members: checked {members_checked}  "
              f"missing binary: {members_bad}")
    if check_probe:
        print(f"binary probes: checked {probe_checked}  "
              f"unusable: {probe_bad}  skipped (host not linux/amd64): "
              f"{probe_skipped}")
    if check_engines:
        print(f"npm pins: {len(pins)}  engines violations: {engines_bad}  "
              f"unpinned: {len(npm_loose)}")
    return 1 if (bad or members_bad or probe_bad or engines_bad
                 or npm_loose) else 0


if __name__ == "__main__":
    sys.exit(main())
