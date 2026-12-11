#!/bin/sh
#
# Shell-level tests for the tier-0 bootstrap.
#
# These run install.sh end to end against a fixture served over file://, so
# nothing here touches the network and nothing needs root. The real Go binary
# is built and installed, not a stub: the point is to prove the whole path
# works, and a fake would only prove the fake works.

set -eu

ROOT=$(cd "$(dirname "$0")/.." && pwd)
INSTALL_SH="$ROOT/install.sh"
WORK=$(mktemp -d "${TMPDIR:-/tmp}/aes-boot-test.XXXXXX")
trap 'rm -rf "$WORK"' EXIT INT TERM

PASS=0
FAIL=0

ok()   { PASS=$((PASS + 1)); printf '  ok   %s\n' "$1"; }
bad()  { FAIL=$((FAIL + 1)); printf '  FAIL %s\n' "$1"; [ $# -gt 1 ] && printf '       %s\n' "$2"; }
skip() { printf '  skip %s (%s)\n' "$1" "$2"; }

# detect mirrors install.sh's own mapping so the fixture is named the way the
# script will look for it.
case "$(uname -s)" in
    Darwin) OS=darwin ;;
    Linux)  OS=linux ;;
    *)      printf 'unsupported test host: %s\n' "$(uname -s)" >&2; exit 1 ;;
esac
case "$(uname -m)" in
    x86_64|amd64)  ARCH=amd64 ;;
    arm64|aarch64) ARCH=arm64 ;;
    *)            printf 'unsupported test arch: %s\n' "$(uname -m)" >&2; exit 1 ;;
esac

ASSET="aes-test-$OS-$ARCH.tar.gz"
SERVE="$WORK/serve"
BIN_DIR="$WORK/build"

mkdir -p "$SERVE" "$BIN_DIR"

# --------------------------------------------------------------- fixture

command -v go >/dev/null 2>&1 || { echo "go is required to build the fixture" >&2; exit 1; }

echo "building fixture ($OS/$ARCH)"
# The fixture binary must report the fixture version ("test"): install.sh
# verifies that the downloaded binary calls itself `aes <version>`, and a
# plain `go build` reports "dev", which is exactly the mismatch that check
# exists to catch.
(cd "$ROOT" && CGO_ENABLED=0 go build -ldflags "-X main.version=test" -o "$BIN_DIR/aes" ./cmd/aes)
tar -czf "$SERVE/$ASSET" -C "$BIN_DIR" aes

digest() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{print $1}'
    else
        shasum -a 256 "$1" | awk '{print $1}'
    fi
}

# A correct checksums.txt covering the real asset.
(cd "$SERVE" && printf '%s  %s\n' "$(digest "$SERVE/$ASSET")" "$ASSET" > checksums.txt)

run_install() {
    # $1 = prefix dir. Assets come from the file:// fixture, never GitHub.
    sh "$INSTALL_SH" --base-url "file://$SERVE" --version test --prefix "$1" 2>&1
}

# ----------------------------------------------------------------- tests

echo
echo "0. version spelling: v-prefixed and bare agree on one asset"
# Release tags carry the leading v (`v0.1.0`); the asset filename does not
# (`aes-0.1.0-linux-amd64.tar.gz`). A caller passing either spelling must
# resolve to the same asset, because the two forms were once mixed in the URL
# and the result was a 404 that surfaced only after platform detection
# succeeded.
for spec in "vtest vtest" "test test"; do
    # shellcheck disable=SC2086 # $spec is two words on purpose: version + label
    set -- $spec
    PREFIX="$WORK/vspelling-$1"
    OUT=$(sh "$INSTALL_SH" --base-url "file://$SERVE" --version "$1" --prefix "$PREFIX" 2>&1)
    if [ -x "$PREFIX/bin/aes" ]; then
        ok "--version $1 resolved and installed"
    else
        bad "--version $1 resolved and installed" "$OUT"
    fi
done

echo
echo "0b. the DEFAULT invocation (no --version) resolves the asset"
# This is the path `curl ... | sh` takes, and nothing above it covers it:
# every other case passes --version, so all of them are the pinned branch.
#
# Measured 2026-10-23 against the published release: with no --version the
# installer interpolated the word "latest" into the asset name
#
#   releases/latest/download/aes-latest-darwin-arm64.tar.gz   -> 404
#
# while the real asset next to it was aes-0.1.0-darwin-arm64.tar.gz. The
# default invocation of the bootstrap was broken, and every test here passed
# because every one of them named a version.
#
# The fixture's asset is aes-test-<os>-<arch>.tar.gz, so the version that has
# to be recovered from checksums.txt is "test".
# The fixture serves aes-test-<os>-<arch>.tar.gz; resolve_latest_version is
# what must turn that into the name the installer asks for. Asserting on the
# resolved VALUE keeps this a test of the logic rather than of the network —
# the failing mutation above hung for minutes reaching GitHub instead of
# reporting, which is a bad way to learn.
RESOLVED=$(AES_INSTALL_LIB_ONLY=1 sh -c '. "$1"; resolve_latest_version "$2" "$3" "$4"' _ "$INSTALL_SH" \
    "$SERVE/checksums.txt" "$OS" "$ARCH")
if [ "$RESOLVED" = "test" ]; then
    ok "checksums.txt yields the version the asset name carries"
else
    bad "checksums.txt yields the version the asset name carries" \
        "resolved '$RESOLVED', want 'test'"
fi

PREFIX="$WORK/latest"
OUT=$(sh "$INSTALL_SH" --base-url "file://$SERVE" --prefix "$PREFIX" 2>&1)
if [ -x "$PREFIX/bin/aes" ] && "$PREFIX/bin/aes" --version >/dev/null 2>&1; then
    ok "no --version resolved the asset and installed"
else
    bad "no --version resolved the asset and installed" "$OUT"
fi

echo
echo "1. matching checksum -> binary placed and runs"
PREFIX="$WORK/ok"
OUT=$(run_install "$PREFIX" || true)
if [ -x "$PREFIX/bin/aes" ] && "$PREFIX/bin/aes" --version >/dev/null 2>&1; then
    ok "binary placed at $PREFIX/bin/aes and executes"
else
    bad "binary placed and runs" "$OUT"
fi

echo
echo "2. checksum mismatch -> aborts, binary NOT placed"
BAD="$WORK/badserver"
cp -r "$SERVE" "$BAD"
# Corrupt the recorded digest, not the asset: the download succeeds and the
# checksum gate is what must catch it.
printf '%s  %s\n' "0000000000000000000000000000000000000000000000000000000000000000" "$ASSET" > "$BAD/checksums.txt"
PREFIX="$WORK/mismatch"
OUT=$(sh "$INSTALL_SH" --base-url "file://$BAD" --version test --prefix "$PREFIX" 2>&1 || true)
# The absence of the file is the contract, not the error text.
if [ ! -e "$PREFIX/bin/aes" ]; then
    ok "no binary placed on checksum mismatch"
else
    bad "no binary placed on checksum mismatch" "binary exists at $PREFIX/bin/aes"
fi
case "$OUT" in
    *"checksum mismatch"*) ok "error names the checksum mismatch" ;;
    *)                     bad "error names the checksum mismatch" "$OUT" ;;
esac

echo
echo "3. unknown architecture -> clear error, no download attempted"
EMPTY="$WORK/empty"
mkdir -p "$EMPTY"
PREFIX="$WORK/badarch"
# An empty server means any attempt to download would produce a different
# error. Asserting the arch error therefore proves nothing was fetched.
OUT=$(AES_UNAME_M=ppc64 sh "$INSTALL_SH" --base-url "file://$EMPTY" --version test --prefix "$PREFIX" 2>&1 || true)
case "$OUT" in
    *"unsupported architecture"*) ok "error names the unsupported architecture" ;;
    *)                            bad "error names the unsupported architecture" "$OUT" ;;
esac
case "$OUT" in
    *"checksums.txt"*) bad "no download was attempted" "script got as far as downloading" ;;
    *)                 ok "no download was attempted" ;;
esac

echo
echo "4. unsupported OS -> clear error"
PREFIX="$WORK/bados"
OUT=$(AES_UNAME_S=Plan9 sh "$INSTALL_SH" --base-url "file://$EMPTY" --version test --prefix "$PREFIX" 2>&1 || true)
case "$OUT" in
    *"unsupported OS"*) ok "error names the unsupported OS" ;;
    *)                  bad "error names the unsupported OS" "$OUT" ;;
esac

echo
echo "5. path traversal in the archive -> rejected, nothing extracted"
if command -v python3 >/dev/null 2>&1; then
    EVIL="$WORK/evilserver"
    mkdir -p "$EVIL"
    python3 - "$SERVE/$ASSET" "$EVIL/$ASSET" <<'PY'
import sys, tarfile, io, os
src, dst = sys.argv[1], sys.argv[2]
# A correct tarball plus one '../evil' entry. The checksum stays valid on
# purpose: the archive-inspection gate, not the digest, is what must catch
# this one.
with tarfile.open(src) as tin, tarfile.open(dst, "w:gz") as tout:
    for m in tin.getmembers():
        data = tin.extractfile(m).read() if m.isfile() else b""
        tout.addfile(m, io.BytesIO(data))
    payload = b"pwned\n"
    info = tarfile.TarInfo("../evil")
    info.size = len(payload)
    tout.addfile(info, io.BytesIO(payload))
PY
    (cd "$EVIL" && printf '%s  %s\n' "$(digest "$EVIL/$ASSET")" "$ASSET" > checksums.txt)
    PREFIX="$WORK/evil"
    OUT=$(sh "$INSTALL_SH" --base-url "file://$EVIL" --version test --prefix "$PREFIX" 2>&1 || true)
    case "$OUT" in
        *"unsafe path"*) ok "archive with a ../ entry is rejected" ;;
        *)               bad "archive with a ../ entry is rejected" "$OUT" ;;
    esac
    # The prefix directory itself now exists (preflight creates it before
    # the download), so assert on the payload: no binary placed, and no
    # regular file named "evil" anywhere under $WORK outside the fixture
    # server directory.
    if [ ! -e "$PREFIX/bin/aes" ] && [ -z "$(find "$WORK" -name evil -type f 2>/dev/null)" ]; then
        ok "nothing was extracted"
    else
        bad "nothing was extracted" "binary or ../evil present"
    fi
else
    skip "archive with a ../ entry is rejected" "python3 not available"
fi

echo
echo "6. temp directory is left clean"
if [ -z "$(find "${TMPDIR:-/tmp}" -maxdepth 1 -name 'aes-install.*' 2>/dev/null)" ]; then
    ok "no aes-install.* temp directories remain"
else
    bad "no aes-install.* temp directories remain" "found leftovers in ${TMPDIR:-/tmp}"
fi

echo
echo "7. the installed binary finds its own catalog (not just --version)"
# `aes --version` never touches the catalog, so it is structurally blind to a
# binary that cannot find its own data. That is not hypothetical: it is
# exactly how a released binary once shipped without a way to locate
# tools/, and `aes --version` passed the whole time.
#
# Run from OUTSIDE the checkout with a clean HOME, so the answer cannot come
# from the working tree. This is the assertion the earlier tests lacked.
LOOP_HOME="$WORK/loop"
mkdir -p "$LOOP_HOME"
# Same fixture and flags as run_install, but with a clean HOME and the
# working directory outside the checkout, so nothing can be answered from the
# working tree. env -i is deliberate: a fixture that inherits the caller's
# environment is not testing a clean machine.
(
  cd "${TMPDIR:-/tmp}" || exit 1
  env -i PATH="/usr/bin:/bin" HOME="$LOOP_HOME" AES_CATALOG_SOURCE=embedded \
    sh "$INSTALL_SH" --base-url "file://$SERVE" --version test \
    --prefix "$LOOP_HOME/.aes" >/dev/null 2>&1
) || true
if [ -x "$LOOP_HOME/.aes/bin/aes" ]; then
  # From a directory that is not the checkout, with a clean environment.
  # AES_CATALOG_SOURCE=embedded keeps the assertion honest: this test exists
  # to prove the catalog TRAVELLED WITH THE BINARY, and remote mode would
  # answer from the network instead — passing even if the embed were broken.
  LIST=$(cd "${TMPDIR:-/tmp}" && env -i PATH="$LOOP_HOME/.aes/bin:/usr/bin:/bin" HOME="$LOOP_HOME" \
    AES_CATALOG_SOURCE=embedded \
    "$LOOP_HOME/.aes/bin/aes" list --json 2>/dev/null)
  COUNT=$(printf '%s' "$LIST" | grep -o '"name"' | wc -l | tr -d ' ')
  if [ "$COUNT" -gt 0 ]; then
    ok "installed binary listed $COUNT tools with no checkout in reach"
  else
    bad "installed binary listed $COUNT tools with no checkout in reach" \
        "the catalog did not travel with the binary"
  fi
else
  bad "installed binary finds its own catalog" "no binary at $LOOP_HOME/.aes/bin/aes"
fi

echo
echo "8. usage validation: missing/empty values and bad combinations -> exit 2"
run_rc() { RC=0; OUT=$("$@" 2>&1) || RC=$?; }
run_rc sh "$INSTALL_SH" --version
if [ "$RC" = "2" ]; then case "$OUT" in *"requires a value"*) ok "--version without a value is a usage error" ;; *) bad "--version without a value is a usage error" "$OUT" ;; esac; else bad "--version without a value is a usage error" "exit $RC: $OUT"; fi
run_rc sh "$INSTALL_SH" --prefix ''
if [ "$RC" = "2" ]; then ok "--prefix '' is refused (never installs into /bin)"; else bad "--prefix '' is refused" "exit $RC: $OUT"; fi
run_rc sh "$INSTALL_SH" --version ''
if [ "$RC" = "2" ]; then ok "--version '' is refused, not silently latest"; else bad "--version '' is refused" "exit $RC: $OUT"; fi
run_rc sh "$INSTALL_SH" --prefix /
if [ "$RC" = "2" ]; then ok "--prefix / is refused"; else bad "--prefix / is refused" "exit $RC: $OUT"; fi
run_rc sh "$INSTALL_SH" --easy-mode
if [ "$RC" = "2" ]; then ok "unknown flag is a usage error"; else bad "unknown flag is a usage error" "exit $RC: $OUT"; fi
run_rc sh "$INSTALL_SH" --yes --non-interactive
if [ "$RC" = "2" ]; then ok "--yes with --non-interactive is a usage error"; else bad "--yes with --non-interactive is a usage error" "exit $RC: $OUT"; fi
run_rc sh "$INSTALL_SH" --only jq
if [ "$RC" = "2" ]; then ok "--only without a setup mode is a usage error"; else bad "--only without a setup mode is a usage error" "exit $RC: $OUT"; fi
run_rc sh "$INSTALL_SH" --only 'jq;rm'
if [ "$RC" = "2" ]; then ok "tool names with shell metacharacters are refused"; else bad "tool names with shell metacharacters are refused" "exit $RC: $OUT"; fi
HELP_OUT="$WORK/help.out"; HELP_ERR="$WORK/help.err"
sh "$INSTALL_SH" --help >"$HELP_OUT" 2>"$HELP_ERR"; RC=$?
if [ "$RC" = "0" ] && grep -q 'Usage: install.sh' "$HELP_OUT"; then ok "--help prints usage to stdout, exit 0"; else bad "--help prints usage to stdout, exit 0" "exit $RC"; fi

echo
echo "9. exit-code contract: checksum -> 3, unsupported platform -> 4"
run_rc sh "$INSTALL_SH" --base-url "file://$BAD" --version test --prefix "$WORK/mismatch2"
if [ "$RC" = "3" ]; then ok "checksum mismatch exits 3"; else bad "checksum mismatch exits 3" "exit $RC: $OUT"; fi
RC=0; OUT=$(AES_UNAME_M=ppc64 sh "$INSTALL_SH" --base-url "file://$EMPTY" --version test --prefix "$WORK/badarch2" 2>&1) || RC=$?
if [ "$RC" = "4" ]; then ok "unsupported architecture exits 4"; else bad "unsupported architecture exits 4" "exit $RC: $OUT"; fi

echo
echo "10. CRLF checksums.txt parses"
CRLF="$WORK/crlfserver"
cp -r "$SERVE" "$CRLF"
printf '%s  %s\r\n' "$(digest "$CRLF/$ASSET")" "$ASSET" > "$CRLF/checksums.txt"
PREFIX="$WORK/crlf"
run_rc sh "$INSTALL_SH" --base-url "file://$CRLF" --version test --prefix "$PREFIX"
if [ "$RC" = "0" ] && [ -x "$PREFIX/bin/aes" ]; then ok "CRLF checksums.txt installs"; else bad "CRLF checksums.txt installs" "exit $RC: $OUT"; fi

echo
echo "11. binary identity: links and wrong versions are refused"
if command -v python3 >/dev/null 2>&1; then
    SYMSRV="$WORK/symserver"; mkdir -p "$SYMSRV"
    python3 - "$SYMSRV/$ASSET" <<'PY'
import sys, tarfile
with tarfile.open(sys.argv[1], "w:gz") as t:
    info = tarfile.TarInfo("aes")
    info.type = tarfile.SYMTYPE
    info.linkname = "/bin/true"
    t.addfile(info)
PY
    (cd "$SYMSRV" && printf '%s  %s\n' "$(digest "$SYMSRV/$ASSET")" "$ASSET" > checksums.txt)
    PREFIX="$WORK/symlink"
    run_rc sh "$INSTALL_SH" --base-url "file://$SYMSRV" --version test --prefix "$PREFIX"
    if [ "$RC" = "3" ] && [ ! -e "$PREFIX/bin/aes" ]; then ok "symlink aes entry is rejected, nothing placed"; else bad "symlink aes entry is rejected" "exit $RC: $OUT"; fi

    WRONGSRV="$WORK/wrongserver"; mkdir -p "$WRONGSRV/stage"
    printf '#!/bin/sh\necho "aes 9.9.9"\n' > "$WRONGSRV/stage/aes"
    chmod +x "$WRONGSRV/stage/aes"
    tar -czf "$WRONGSRV/$ASSET" -C "$WRONGSRV/stage" aes
    (cd "$WRONGSRV" && printf '%s  %s\n' "$(digest "$WRONGSRV/$ASSET")" "$ASSET" > checksums.txt)
    PREFIX="$WORK/wrongver"
    run_rc sh "$INSTALL_SH" --base-url "file://$WRONGSRV" --version test --prefix "$PREFIX"
    if [ "$RC" = "6" ] && [ ! -e "$PREFIX/bin/aes" ]; then ok "binary reporting the wrong version exits 6, nothing placed"; else bad "binary reporting the wrong version exits 6" "exit $RC: $OUT"; fi

    # Rollback contract: a bad download must not displace a working aes.
    PREFIX="$WORK/rollback"
    run_rc sh "$INSTALL_SH" --base-url "file://$SERVE" --version test --prefix "$PREFIX"
    run_rc sh "$INSTALL_SH" --base-url "file://$WRONGSRV" --version test --prefix "$PREFIX"
    if [ "$RC" = "6" ] && [ "$("$PREFIX/bin/aes" --version 2>/dev/null)" = "aes test" ]; then
        ok "failed verification leaves the previous aes in place"
    else
        bad "failed verification leaves the previous aes in place" "exit $RC: $OUT"
    fi

    # A pre-existing symlink at DEST is replaced, never followed.
    PREFIX="$WORK/destlink"
    mkdir -p "$PREFIX/bin"
    ln -s /bin/true "$PREFIX/bin/aes"
    run_rc sh "$INSTALL_SH" --base-url "file://$SERVE" --version test --prefix "$PREFIX"
    if [ "$RC" = "0" ] && [ ! -L "$PREFIX/bin/aes" ] && [ "$("$PREFIX/bin/aes" --version 2>/dev/null)" = "aes test" ]; then
        ok "symlink at DEST is replaced by the real binary"
    else
        bad "symlink at DEST is replaced by the real binary" "exit $RC: $OUT"
    fi
else
    skip "binary identity cases" "python3 not available"
fi

echo
echo "12. rerun skips the download; downgrade warns"
PREFIX="$WORK/rerun"
run_rc sh "$INSTALL_SH" --base-url "file://$SERVE" --version test --prefix "$PREFIX"
INODE1=$(stat -c %i "$PREFIX/bin/aes" 2>/dev/null || stat -f %i "$PREFIX/bin/aes")
run_rc sh "$INSTALL_SH" --base-url "file://$SERVE" --version test --prefix "$PREFIX"
INODE2=$(stat -c %i "$PREFIX/bin/aes" 2>/dev/null || stat -f %i "$PREFIX/bin/aes")
case "$OUT" in *"already installed"*) ok "rerun reports already installed" ;; *) bad "rerun reports already installed" "$OUT" ;; esac
if [ "$INODE1" = "$INODE2" ]; then ok "rerun does not replace the binary"; else bad "rerun does not replace the binary" "inode $INODE1 -> $INODE2"; fi
if [ ! -e "$PREFIX/.bootstrap.lock" ]; then ok "bootstrap lock is cleaned up after success"; else bad "bootstrap lock is cleaned up after success" "lock remains"; fi

for V in 1.0 0.9; do
    mkdir -p "$WORK/ver-$V/build" "$WORK/ver-$V/serve"
    (cd "$ROOT" && CGO_ENABLED=0 go build -ldflags "-X main.version=$V" -o "$WORK/ver-$V/build/aes" ./cmd/aes)
    tar -czf "$WORK/ver-$V/serve/aes-$V-$OS-$ARCH.tar.gz" -C "$WORK/ver-$V/build" aes
    (cd "$WORK/ver-$V/serve" && printf '%s  %s\n' "$(digest "$WORK/ver-$V/serve/aes-$V-$OS-$ARCH.tar.gz")" "aes-$V-$OS-$ARCH.tar.gz" > checksums.txt)
done
PREFIX="$WORK/downgrade"
run_rc sh "$INSTALL_SH" --base-url "file://$WORK/ver-1.0/serve" --version 1.0 --prefix "$PREFIX"
run_rc sh "$INSTALL_SH" --base-url "file://$WORK/ver-0.9/serve" --version 0.9 --prefix "$PREFIX"
case "$OUT" in *"downgrading aes from 1.0 to 0.9"*) ok "downgrade warns explicitly" ;; *) bad "downgrade warns explicitly" "$OUT" ;; esac
if [ "$("$PREFIX/bin/aes" --version 2>/dev/null)" = "aes 0.9" ]; then ok "explicitly pinned downgrade still installs"; else bad "explicitly pinned downgrade still installs" "$OUT"; fi

echo
echo "13. lock, relative prefix, DEST-is-directory, TMPDIR fallback, HOME unset"
PREFIX="$WORK/locked"
mkdir -p "$PREFIX/.bootstrap.lock"
printf '%s\n' "$$" > "$PREFIX/.bootstrap.lock/pid"
run_rc sh "$INSTALL_SH" --base-url "file://$SERVE" --version test --prefix "$PREFIX"
if [ "$RC" = "1" ]; then case "$OUT" in *"already running"*) ok "held lock refuses a second bootstrap" ;; *) bad "held lock refuses a second bootstrap" "$OUT" ;; esac; else bad "held lock refuses a second bootstrap" "exit $RC: $OUT"; fi
rm -rf "$PREFIX/.bootstrap.lock"
run_rc sh "$INSTALL_SH" --base-url "file://$SERVE" --version test --prefix "$PREFIX"
if [ "$RC" = "0" ] && [ -x "$PREFIX/bin/aes" ]; then ok "bootstrap proceeds once the lock is gone"; else bad "bootstrap proceeds once the lock is gone" "exit $RC: $OUT"; fi

# A lock whose holder died without cleanup (hard kill) is reclaimed,
# not a manual chore: the resume command is the whole recovery (C-1).
PREFIX="$WORK/stale-lock"
mkdir -p "$PREFIX/.bootstrap.lock"
sleep 0.1 & _dead=$!
wait "$_dead" 2>/dev/null
printf '%s\n' "$_dead" > "$PREFIX/.bootstrap.lock/pid"
run_rc sh "$INSTALL_SH" --base-url "file://$SERVE" --version test --prefix "$PREFIX"
if [ "$RC" = "0" ] && [ -x "$PREFIX/bin/aes" ]; then case "$OUT" in *"reclaimed a stale bootstrap lock"*) ok "stale lock with a dead pid is reclaimed" ;; *) bad "stale lock with a dead pid is reclaimed" "$OUT" ;; esac; else bad "stale lock with a dead pid is reclaimed" "exit $RC: $OUT"; fi
if [ ! -e "$PREFIX/.bootstrap.lock" ]; then ok "reclaimed lock is cleaned up after success"; else bad "reclaimed lock is cleaned up after success" "lock remains"; fi

RC=0; OUT=$(cd "$WORK" && sh "$INSTALL_SH" --base-url "file://$SERVE" --version test --prefix relp 2>&1) || RC=$?
# The hint must name the physical directory the binary landed in. $WORK is
# mktemp's spelling of it, which on macOS carries a trailing-slash TMPDIR
# (//) and symlink components (/var -> /private/var, /tmp -> /private/tmp);
# expecting that spelling verbatim asserts the test's string, not the
# install. Canonicalise the expectation the same way install.sh does, and
# tie the hint to the binary that is really there.
WORK_PHYS=$(cd "$WORK" && pwd -P)
if [ "$RC" = "0" ] && [ -x "$WORK_PHYS/relp/bin/aes" ]; then
    case "$OUT" in *"export PATH=\"$WORK_PHYS/relp/bin:"*) ok "relative prefix prints an absolute PATH hint" ;; *) bad "relative prefix prints an absolute PATH hint" "exit $RC: $OUT" ;; esac
else
    bad "relative prefix prints an absolute PATH hint" "exit $RC, binary at $WORK_PHYS/relp/bin/aes missing or not executable: $OUT"
fi

PREFIX="$WORK/destdir"
mkdir -p "$PREFIX/bin/aes"
run_rc sh "$INSTALL_SH" --base-url "file://$SERVE" --version test --prefix "$PREFIX"
if [ "$RC" = "1" ]; then case "$OUT" in *"exists as a directory"*) ok "DEST as a directory fails in preflight" ;; *) bad "DEST as a directory fails in preflight" "$OUT" ;; esac; else bad "DEST as a directory fails in preflight" "exit $RC: $OUT"; fi

PREFIX="$WORK/tmpfallback"
RC=0; OUT=$(TMPDIR="$WORK/no-such-tmpdir" sh "$INSTALL_SH" --base-url "file://$SERVE" --version test --prefix "$PREFIX" 2>&1) || RC=$?
if [ "$RC" = "0" ] && [ -x "$PREFIX/bin/aes" ]; then ok "broken TMPDIR falls back instead of dying"; else bad "broken TMPDIR falls back instead of dying" "exit $RC: $OUT"; fi

PREFIX="$WORK/nohome"
RC=0; OUT=$(env -i PATH="/usr/bin:/bin" AES_RETRY_DELAY=0 sh "$INSTALL_SH" --base-url "file://$SERVE" --version test --prefix "$PREFIX" 2>&1) || RC=$?
if [ "$RC" = "0" ] && [ -x "$PREFIX/bin/aes" ]; then ok "HOME unset with explicit prefix installs and verifies"; else bad "HOME unset with explicit prefix installs and verifies" "exit $RC: $OUT"; fi
RC=0; OUT=$(env -i PATH="/usr/bin:/bin" sh "$INSTALL_SH" --help 2>&1) || RC=$?
if [ "$RC" = "0" ]; then case "$OUT" in *"Usage: install.sh"*) ok "HOME unset --help still works" ;; *) bad "HOME unset --help still works" "$OUT" ;; esac; else bad "HOME unset --help still works" "exit $RC: $OUT"; fi

echo
echo "14. download fallback: broken curl, working wget"
if command -v python3 >/dev/null 2>&1 && command -v wget >/dev/null 2>&1; then
    HTTPSRV="$WORK/httpserve"
    cp -r "$SERVE" "$HTTPSRV"
    PORT=18773
    python3 -m http.server "$PORT" --directory "$HTTPSRV" >/dev/null 2>&1 &
    SRV_PID=$!
    READY=0
    _i=0
    while [ "$_i" -lt 20 ]; do
        if wget -qO- "http://127.0.0.1:$PORT/checksums.txt" >/dev/null 2>&1; then READY=1; break; fi
        sleep 1 2>/dev/null || true
        _i=$((_i + 1))
    done
    if [ "$READY" = "1" ]; then
        FAKEBIN="$WORK/fakebin"
        mkdir -p "$FAKEBIN"
        printf '#!/bin/sh\necho "curl: (22) simulated failure" >&2\nexit 22\n' > "$FAKEBIN/curl"
        chmod +x "$FAKEBIN/curl"
        PREFIX="$WORK/wgetfallback"
        # wget's own directory stays on PATH: on macOS wget lives in
        # /opt/homebrew/bin, and a PATH of /usr/bin:/bin alone hides the
        # very fallback this case exists to prove. The fake curl still
        # wins because FAKEBIN comes first.
        WGET_DIR=$(dirname "$(command -v wget)")
        RC=0; OUT=$(PATH="$FAKEBIN:$WGET_DIR:/usr/bin:/bin" AES_RETRY_DELAY=0 sh "$INSTALL_SH" --base-url "http://127.0.0.1:$PORT" --version test --prefix "$PREFIX" 2>&1) || RC=$?
        if [ "$RC" = "0" ] && [ -x "$PREFIX/bin/aes" ]; then ok "curl failure falls back to wget"; else bad "curl failure falls back to wget" "exit $RC: $OUT"; fi
    else
        skip "curl failure falls back to wget" "local HTTP fixture did not start"
    fi
    kill "$SRV_PID" 2>/dev/null || true
else
    skip "curl failure falls back to wget" "python3 or wget not available"
fi

echo
echo "15. one-command chaining with a fake aes"
FAKESRV="$WORK/fakeserver"
mkdir -p "$FAKESRV/stage"
cat > "$FAKESRV/stage/aes" <<'FAKE'
#!/bin/sh
case "${1:-}" in
    --version) echo "aes test" ;;
    setup)
        printf 'setup args: %s\n' "$*" >> "$FAKE_LOG"
        IFS= read -r line || line="EOF"
        printf 'setup stdin: %s\n' "$line" >> "$FAKE_LOG"
        exit "${FAKE_SETUP_RC:-0}" ;;
    env)
        printf 'env args: %s\n' "$*" >> "$FAKE_LOG"
        exit 0 ;;
    verify)
        printf 'verify args: %s\n' "$*" >> "$FAKE_LOG"
        exit "${FAKE_VERIFY_RC:-0}" ;;
    doctor)
        printf 'doctor args: %s\n' "$*" >> "$FAKE_LOG"
        exit "${FAKE_DOCTOR_RC:-0}" ;;
    *) echo "fake aes: unknown command ${1:-}" >&2; exit 2 ;;
esac
FAKE
chmod +x "$FAKESRV/stage/aes"
tar -czf "$FAKESRV/$ASSET" -C "$FAKESRV/stage" aes
(cd "$FAKESRV" && printf '%s  %s\n' "$(digest "$FAKESRV/$ASSET")" "$ASSET" > checksums.txt)

FAKESUDO="$WORK/fakesudo"
mkdir -p "$FAKESUDO"
# shellcheck disable=SC2016 # $FAKE_LOG must expand when the fake sudo runs, not now
printf '#!/bin/sh\necho "sudo called: $*" >> "$FAKE_LOG"\nexit 0\n' > "$FAKESUDO/sudo"
chmod +x "$FAKESUDO/sudo"

# The --yes chain needs a REAL terminal at AES_TTY: install.sh probes
# the fd with -t, and a regular file is refused (retest B-10). A pty
# driver provides one and feeds the marker line once the fake setup
# is waiting on it.
cat > "$WORK/pty_run.py" <<'PYEOF'
import os, pty, subprocess, sys, threading, time

master, slave = pty.openpty()
slave_name = os.ttyname(slave)
env = dict(os.environ)
env["AES_TTY"] = slave_name

def feed():
    log = env.get("FAKE_LOG", "")
    deadline = time.time() + 30
    while time.time() < deadline:
        try:
            with open(log) as fh:
                if "setup args" in fh.read():
                    break
        except OSError:
            pass
        time.sleep(0.05)
    os.write(master, b"tty-marker\n")

threading.Thread(target=feed, daemon=True).start()
proc = subprocess.run(sys.argv[1:], env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
sys.stdout.write(proc.stdout.decode("utf-8", "replace"))
sys.exit(proc.returncode)
PYEOF
FAKE_LOG="$WORK/fake-yes.log"; : > "$FAKE_LOG"
PREFIX="$WORK/chain-yes"
RC=0; OUT=$(FAKE_LOG="$FAKE_LOG" FAKE_SETUP_RC=0 PATH="$FAKESUDO:$PATH" python3 "$WORK/pty_run.py" sh "$INSTALL_SH" --base-url "file://$FAKESRV" --version test --prefix "$PREFIX" --yes --only jq 2>&1) || RC=$?
if [ "$RC" = "0" ]; then ok "--yes chain exits 0"; else bad "--yes chain exits 0" "exit $RC: $OUT"; fi
if grep -q 'setup args: setup --yes --only jq' "$FAKE_LOG"; then ok "--yes and --only reach aes setup"; else bad "--yes and --only reach aes setup" "$(cat "$FAKE_LOG")"; fi
if grep -q 'setup stdin: tty-marker' "$FAKE_LOG"; then ok "setup stdin comes from the tty, not the script pipe"; else bad "setup stdin comes from the tty" "$(cat "$FAKE_LOG")"; fi
if grep -q 'env args: env --write --link-shell' "$FAKE_LOG"; then ok "shell environment is linked after setup"; else bad "shell environment is linked after setup" "$(cat "$FAKE_LOG")"; fi
if grep -q 'verify args: verify --only jq' "$FAKE_LOG"; then ok "phase 6 verifies the installed selection scoped"; else bad "phase 6 verifies the installed selection scoped" "$(cat "$FAKE_LOG")"; fi
if grep -q 'doctor args: doctor --only jq' "$FAKE_LOG"; then ok "phase 6 doctors the installed selection scoped"; else bad "phase 6 doctors the installed selection scoped" "$(cat "$FAKE_LOG")"; fi
if grep -q 'sudo called' "$FAKE_LOG"; then bad "bootstrap itself never calls sudo" "$(cat "$FAKE_LOG")"; else ok "bootstrap itself never calls sudo"; fi
case "$OUT" in *"Done — your AI coding environment is ready"*) ok "--yes prints the plain-language done summary" ;; *) bad "--yes prints the plain-language done summary" "$OUT" ;; esac

# A bare one-liner (no --only/--exclude) asserts the default selection
# explicitly: phase 6 must name --default so a bare doctor's tracked
# widening cannot fail this run for a previous run's drift (C-2).
FAKE_LOG="$WORK/fake-default.log"; : > "$FAKE_LOG"
PREFIX="$WORK/chain-default"
RC=0; OUT=$(FAKE_LOG="$FAKE_LOG" FAKE_SETUP_RC=0 PATH="$FAKESUDO:$PATH" sh "$INSTALL_SH" --base-url "file://$FAKESRV" --version test --prefix "$PREFIX" --non-interactive 2>&1) || RC=$?
if [ "$RC" = "0" ]; then ok "bare chain exits 0"; else bad "bare chain exits 0" "exit $RC: $OUT"; fi
if grep -q 'verify args: verify --default' "$FAKE_LOG"; then ok "phase 6 verifies the default selection explicitly"; else bad "phase 6 verifies the default selection explicitly" "$(cat "$FAKE_LOG")"; fi
if grep -q 'doctor args: doctor --default' "$FAKE_LOG"; then ok "phase 6 doctors the default selection explicitly"; else bad "phase 6 doctors the default selection explicitly" "$(cat "$FAKE_LOG")"; fi

FAKE_LOG="$WORK/fake-ni.log"; : > "$FAKE_LOG"
PREFIX="$WORK/chain-ni"
RC=0; OUT=$(FAKE_LOG="$FAKE_LOG" FAKE_SETUP_RC=5 PATH="$FAKESUDO:$PATH" sh "$INSTALL_SH" --base-url "file://$FAKESRV" --version test --prefix "$PREFIX" --non-interactive --only jq 2>&1) || RC=$?
if [ "$RC" = "5" ]; then ok "setup exit 5 propagates through the bootstrap"; else bad "setup exit 5 propagates" "exit $RC: $OUT"; fi
if grep -q 'setup stdin: EOF' "$FAKE_LOG"; then ok "non-interactive setup stdin is /dev/null"; else bad "non-interactive setup stdin is /dev/null" "$(cat "$FAKE_LOG")"; fi
case "$OUT" in *"To continue, run the same command again"*"--non-interactive"*) ok "failure prints a resume command with the original flags" ;; *) bad "failure prints a resume command" "$OUT" ;; esac
# Resume: rerunning the same command picks up where it stopped.
RC=0; OUT=$(FAKE_LOG="$FAKE_LOG" FAKE_SETUP_RC=0 PATH="$FAKESUDO:$PATH" sh "$INSTALL_SH" --base-url "file://$FAKESRV" --version test --prefix "$PREFIX" --non-interactive --only jq 2>&1) || RC=$?
if [ "$RC" = "0" ]; then case "$OUT" in *"already installed"*) ok "resume rerun skips the download and finishes" ;; *) bad "resume rerun skips the download and finishes" "$OUT" ;; esac; else bad "resume rerun finishes" "exit $RC: $OUT"; fi

FAKE_LOG="$WORK/fake-dry.log"; : > "$FAKE_LOG"
PREFIX="$WORK/chain-dry"
RC=0; OUT=$(FAKE_LOG="$FAKE_LOG" FAKE_SETUP_RC=0 sh "$INSTALL_SH" --base-url "file://$FAKESRV" --version test --prefix "$PREFIX" --dry-run --only jq 2>&1) || RC=$?
if [ "$RC" = "0" ] && grep -q -- '--dry-run' "$FAKE_LOG"; then ok "--dry-run reaches setup"; else bad "--dry-run reaches setup" "exit $RC: $OUT $(cat "$FAKE_LOG")"; fi
if grep -q 'env args:' "$FAKE_LOG"; then bad "dry run does not link the shell" "$(cat "$FAKE_LOG")"; else ok "dry run does not link the shell"; fi
if grep -q 'verify args:' "$FAKE_LOG"; then bad "dry run does not verify a selection it did not install" "$(cat "$FAKE_LOG")"; else ok "dry run does not verify a selection it did not install"; fi

# Phase 6 failure is a verification failure of the whole one-liner: the
# bootstrap must not print Done over a selection that does not verify.
FAKE_LOG="$WORK/fake-verifyfail.log"; : > "$FAKE_LOG"
PREFIX="$WORK/chain-verifyfail"
RC=0; OUT=$(FAKE_LOG="$FAKE_LOG" FAKE_SETUP_RC=0 FAKE_VERIFY_RC=6 PATH="$FAKESUDO:$PATH" sh "$INSTALL_SH" --base-url "file://$FAKESRV" --version test --prefix "$PREFIX" --non-interactive --only jq 2>&1) || RC=$?
if [ "$RC" = "6" ]; then ok "scoped verify failure exits 6"; else bad "scoped verify failure exits 6" "exit $RC: $OUT"; fi
case "$OUT" in *"Done — your AI coding environment is ready"*) bad "verify failure does not print Done" "$OUT" ;; *) ok "verify failure does not print Done" ;; esac
if grep -q 'doctor args:' "$FAKE_LOG"; then bad "doctor is skipped after a verify failure" "$(cat "$FAKE_LOG")"; else ok "doctor is skipped after a verify failure"; fi

FAKE_LOG="$WORK/fake-doctorfail.log"; : > "$FAKE_LOG"
PREFIX="$WORK/chain-doctorfail"
RC=0; OUT=$(FAKE_LOG="$FAKE_LOG" FAKE_SETUP_RC=0 FAKE_DOCTOR_RC=6 PATH="$FAKESUDO:$PATH" sh "$INSTALL_SH" --base-url "file://$FAKESRV" --version test --prefix "$PREFIX" --non-interactive --only jq 2>&1) || RC=$?
if [ "$RC" = "6" ]; then ok "scoped doctor failure exits 6"; else bad "scoped doctor failure exits 6" "exit $RC: $OUT"; fi

PREFIX="$WORK/chain-notty"
RC=0; OUT=$(AES_TTY="$WORK/no-such-tty" sh "$INSTALL_SH" --base-url "file://$FAKESRV" --version test --prefix "$PREFIX" --yes 2>&1) || RC=$?
if [ "$RC" = "2" ]; then case "$OUT" in *"--non-interactive instead"*) ok "--yes without a tty is a usage error naming the alternative" ;; *) bad "--yes without a tty names the alternative" "$OUT" ;; esac; else bad "--yes without a tty is a usage error" "exit $RC: $OUT"; fi

# A regular file at the tty path exists and is writable, and used to
# pass the probe; aes then refused later with exit 2. The probe asks
# the kernel (-t on the opened fd), so the refusal happens here,
# naming the alternative (retest B-10).
printf 'tty-marker\n' > "$WORK/faketty"
PREFIX="$WORK/chain-filetty"
RC=0; OUT=$(AES_TTY="$WORK/faketty" sh "$INSTALL_SH" --base-url "file://$FAKESRV" --version test --prefix "$PREFIX" --yes 2>&1) || RC=$?
if [ "$RC" = "2" ]; then case "$OUT" in *"--non-interactive instead"*) ok "--yes with a regular file as tty is refused at the probe" ;; *) bad "--yes with a regular file as tty names the alternative" "$OUT" ;; esac; else bad "--yes with a regular file as tty is refused" "exit $RC: $OUT"; fi

# --------------------------------------------------------------- summary

echo
echo "passed: $PASS   failed: $FAIL"
[ "$FAIL" -eq 0 ] || exit 1
