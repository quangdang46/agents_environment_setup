#!/bin/sh
#
# AES bootstrap.
#
#   curl -fsSL <url> | sh -s -- --yes     # one command: install aes, then set up everything
#   curl -fsSL <url> | sh                 # bootstrap only: install aes, print next steps
#
# The bootstrap itself stays deliberately small. It:
#
#   1. parses flags and takes a lock so two one-liners cannot race
#   2. preflights the machine (platform, tools, prefix, disk) before mutating
#   3. downloads the aes binary from GitHub Releases and verifies its sha256
#   4. places it at $AES_PREFIX/bin/aes atomically, keeping the old binary
#      until the new one has proven it is aes at the requested version
#   5. with --yes / --non-interactive, hands over to `aes setup`, links
#      the shell environment, and asserts the installed selection with
#      scoped `aes verify` + `aes doctor`, so a new terminal just works
#
# All tool-installation logic lives in the Go binary. This script never
# decides what to install; it only gets aes onto the machine safely and
# orchestrates the handover.
#
# Everything informational goes to stderr so that piping this script's stdout
# into something else never captures log noise. Exit codes follow the aes
# contract: 0 done, 1 generic failure, 2 usage, 3 corrupt download/state,
# 4 unsupported platform, 5 a privileged step needs a human, 6 verification
# failed. The bootstrap returns the setup exit code unchanged.

set -eu

REPO="${AES_REPO:-quangdang46/agents_environment_setup}"
VERSION="${AES_VERSION:-latest}"
VERSION=${VERSION#v}
PREFIX="${AES_PREFIX:-}"
BASE_URL="${AES_BASE_URL:-}"

MODE="none"            # none | yes | noninteractive
DRY_RUN=0
ALLOW_UNPROVEN=0
FORCE=0
ONLY_LIST=""
EXCLUDE_LIST=""
ORIG_ARGS_Q=""         # shell-quoted original args, for the resume hint
TMP=""
LOCK_DIR=""
TTY_PATH="${AES_TTY:-/dev/tty}"
RETRY_DELAY="${AES_RETRY_DELAY:-5}"
case "$RETRY_DELAY" in *[!0-9]*) RETRY_DELAY=5 ;; esac

# ---------------------------------------------------------------- utilities

log()  { printf '%s\n' "$*" >&2; }
step() { printf '==> %s\n' "$*" >&2; }

# die_code CODE MSG... — every failure names its contract code; a bare
# `exit 1` for a checksum mismatch would make automation unable to tell
# "the download is corrupt" from "the network hiccuped".
die_code() {
    _code=$1; shift
    printf 'aes: error: %s\n' "$*" >&2
    exit "$_code"
}
die() { die_code 1 "$@"; }

usage_error() {
    printf 'aes: error: %s\n' "$*" >&2
    printf 'Try: install.sh --help\n' >&2
    exit 2
}

usage() {
    cat <<EOF
Usage: install.sh [options]

Install aes, and with --yes or --non-interactive also run the full setup.

  --yes              install aes, then run the full setup interactively
                     (sudo is asked once, on the terminal)
  --non-interactive  install aes, then run setup without prompting
                     (for CI; exits 5 when a privileged step needs a human)
  --dry-run          with setup: resolve and print the plan, install no tools
  --only <tool>      set up only this tool and its dependencies (repeatable)
  --exclude <tool>   leave this tool out of the setup (repeatable)
  --allow-unproven   include tools not yet proven on this platform
  --force            repair tools whose state disagrees with reality
  --version <v>      release to install (default: latest, or \$AES_VERSION)
  --prefix <dir>     install root (default: \$HOME/.aes, or \$AES_PREFIX)
  --base-url <u>     download base URL, for testing against a fixture server
  -h, --help         show this help

Without --yes/--non-interactive this script only installs aes itself and
prints the next steps, exactly as it always has.

Environment: AES_REPO, AES_VERSION, AES_PREFIX, AES_BASE_URL
EOF
}

# shell_quote ARG -> ARG as one safely quoted shell word.
shell_quote() {
    case "$1" in
        *[!A-Za-z0-9_@%+=:,./-]*)
            printf "'%s'" "$(printf '%s' "$1" | sed "s/'/'\\\\''/g")"
            ;;
        *)
            printf '%s' "$1"
            ;;
    esac
}

# sha256_of FILE -> lowercase hex digest on stdout.
# Linux ships sha256sum; macOS ships shasum. Either is fine, and the checksum
# is mandatory, so having neither is a hard error rather than a warning.
sha256_of() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$1" | awk '{print $1}'
    else
        die_code 1 "no sha256sum or shasum found; cannot verify the download. Install coreutils (e.g. sudo apt-get install -y coreutils) and run the same command again."
    fi
}

# binary_version PATH -> the version token PATH reports, or failure.
# Identity matters, not just exit code: a symlink to /bin/true exits 0 for
# --version, and a script printing "totally-aes 9.9.9" exits 0 too. The
# output must read `aes <version>`.
binary_version() {
    _out=$("$1" --version 2>/dev/null) || return 1
    # Word splitting is the point here: fields of "aes 0.2.0".
    # shellcheck disable=SC2086
    set -- $_out
    [ "${1:-}" = "aes" ] || return 1
    [ -n "${2:-}" ] || return 1
    printf '%s' "${2#v}"
}

# verify_binary PATH EXPECTED_VERSION -> 0 iff PATH is aes at that version.
verify_binary() {
    _got=$(binary_version "$1") || return 1
    [ "$_got" = "$2" ]
}

is_numeric_version() {
    case "$1" in
        ''|*[!0-9.]*|.*|*.|*..*) return 1 ;;
        *) return 0 ;;
    esac
}

# ver_lt A B -> 0 iff dotted-numeric A < B.
ver_lt() {
    awk -v a="$1" -v b="$2" 'BEGIN {
        na = split(a, A, "."); nb = split(b, B, ".")
        n = (na > nb ? na : nb)
        for (i = 1; i <= n; i++) {
            x = (i <= na ? A[i] : 0); y = (i <= nb ? B[i] : 0)
            if (x + 0 < y + 0) exit 0
            if (x + 0 > y + 0) exit 1
        }
        exit 1
    }'
}

# ------------------------------------------------------------ 1. detection

# The uname indirection exists so the arch trap below can be tested. Running
# the real detection logic against a real machine proves nothing about a
# machine that is not this one — and an unsupported arch must be tested on a
# machine that is otherwise perfectly supported.
uname_s() { printf '%s' "${AES_UNAME_S:-$(uname -s)}"; }
uname_m() { printf '%s' "${AES_UNAME_M:-$(uname -m)}"; }

detect_os() {
    _os=$(uname_s)
    case "$_os" in
        Darwin) printf 'darwin' ;;
        Linux)  printf 'linux' ;;
        *)      die_code 4 "unsupported OS '$_os' (aes supports darwin and linux)" ;;
    esac
}

# uname speaks a different architecture vocabulary than Go and than the
# release assets. Translate exactly once, here, and refuse anything unknown:
# a silent fallback would download the wrong binary and fail much later with
# a far less obvious error.
detect_arch() {
    _m=$(uname_m)
    case "$_m" in
        x86_64|amd64)  printf 'amd64' ;;
        arm64|aarch64) printf 'arm64' ;;
        *)             die_code 4 "unsupported architecture '$_m' (aes supports amd64 and arm64)" ;;
    esac
}

# ------------------------------------------------------------- 2. download

# release_base_url prints the directory the release's assets live in.
#
# The asset NAME is built separately, and the two are not the same string in
# the `latest` case — which is exactly the bug this pairing exists to make
# impossible to reintroduce.
#
# Measured 2026-10-23 against the published v0.1.0 release. The asset names
# carry a concrete version (`aes-0.1.0-darwin-arm64.tar.gz`); there is no
# `aes-latest-*` asset and there cannot be one, because the name is produced
# at build time from the tag. The old code interpolated `$VERSION` into the
# name, so `curl | sh` with no arguments asked for
#
#   releases/latest/download/aes-latest-darwin-arm64.tar.gz   -> 404
#
# while the file it meant was sitting next to it under its real name. The
# default invocation of the bootstrap was broken, and the 404 arrived after
# a successful platform detection and a checksum fetch, far from the cause.
release_base_url() {
    if [ -n "$BASE_URL" ]; then
        printf '%s' "${BASE_URL%/}"
    elif [ "$VERSION" = "latest" ] || [ "$VERSION" = "vlatest" ]; then
        printf 'https://github.com/%s/releases/latest/download' "$REPO"
    else
        # Release tags carry a leading v (`v0.1.0`) while the version segment
        # of the asset filename does not (`aes-0.1.0-...`). Keep the two forms
        # separate so normalising the caller's input never breaks the tag side
        # — that asymmetry was a real 404: the URL path was built from the
        # unstripped `v0.1.0` while the asset name came from stripped `0.1.0`,
        # and conversely.
        printf 'https://github.com/%s/releases/download/v%s' "$REPO" "$VERSION"
    fi
}

# asset_url ASSET
asset_url() {
    printf '%s/%s' "$(release_base_url)" "$1"
}

# resolve_latest_version prints the concrete version a `latest` release
# carries, read from the release's own checksums.txt.
#
# `latest` cannot be interpolated into an asset name; the name has to be
# discovered. checksums.txt is the right source rather than the release API:
# it is the same file the install verifies against a moment later, it needs no
# jq, and it travels through the same redirect the assets do — so a proxy or a
# mirror that serves the assets serves the answer too.
#
# The returned string is the version segment as it appears IN THE ASSET NAME,
# which is the only form the checksum lookup matches.
resolve_latest_version() {
    _checksums=$1
    _os=$2
    _arch=$3
    # The asset for this platform, if the release has one. Parsing the name
    # rather than trusting an arbitrary line: the file lists every platform,
    # and picking the first version-ish token would work only by luck.
    awk -v suffix="-$_os-$_arch.tar.gz" '
        { sub(/\r$/, "", $2) }
        $2 ~ /^aes-.*\.tar\.gz$/ && length($2) > length(suffix) \
            && substr($2, length($2) - length(suffix) + 1) == suffix {
            name = $2
            sub(/^aes-/, "", name)
            sub(/-[^-]*-[^-]*\.tar\.gz$/, "", name)
            print name
            exit
        }
    ' "$_checksums"
}

# download_once URL DEST — one attempt: curl first, wget as fallback.
# Choosing the downloader by presence alone meant a broken curl (proxy, TLS)
# failed the whole bootstrap while a working wget sat unused.
download_once() {
    _url=$1
    _dest=$2
    if command -v curl >/dev/null 2>&1; then
        if curl -fsSL --connect-timeout 15 --max-time 300 -o "$_dest" "$_url"; then
            return 0
        fi
        log "    curl failed for $_url"
    fi
    if command -v wget >/dev/null 2>&1; then
        case "$_url" in
            file://*) return 1 ;;  # wget cannot speak file://
        esac
        if wget -q --timeout=30 --tries=1 -O "$_dest" "$_url"; then
            return 0
        fi
        log "    wget failed for $_url"
    fi
    return 1
}

# download URL DEST — three attempts with backoff (5s, 15s at the default
# RETRY_DELAY). The first thing a new user runs must not hang forever on a
# stalled connection, nor die on the first transient failure.
download() {
    _attempt=1
    while [ "$_attempt" -le 3 ]; do
        if download_once "$1" "$2"; then
            return 0
        fi
        if [ "$_attempt" -lt 3 ]; then
            log "    retrying download (attempt $((_attempt + 1)) of 3)"
            sleep $((RETRY_DELAY * _attempt)) 2>/dev/null || sleep 0
        fi
        _attempt=$((_attempt + 1))
    done
    return 1
}

# ------------------------------------------------------------- 3. verify

# The checksum is not optional and it is checked before anything is
# extracted. A mismatch aborts with the binary never written to $PREFIX.
verify_checksum() {
    _file=$1
    _expected=$2

    _actual=$(sha256_of "$_file")
    if [ "$_actual" != "$_expected" ]; then
        die_code 3 "checksum mismatch for $(basename "$_file")
  expected: $_expected
  actual:   $_actual
The binary was NOT installed. If this repeats, do not trust this network."
    fi
    log "    checksum ok ($_actual)"
}

# A tar entry naming an absolute path or containing a '..' component can write
# outside the destination. That is code execution, not a cosmetic warning, so
# the archive is inspected before a single byte is extracted.
#
# Three checks, because each alone has a hole measured in testing:
#  - the listing itself must succeed (a failed listing is not a pass),
#  - entry names must not escape (GNU tar sanitises '../x' to 'x' in its
#    listing but warns "Removing leading ../" on stderr — that warning is
#    itself evidence of an escaping entry, so it is checked too),
#  - no link or device entries at all: a release asset needs exactly one
#    regular file, and a symlink entry is how extraction gets redirected.
assert_safe_archive() {
    _tarball=$1
    _list_err="$TMP/tar-list.err"
    if ! _names=$(tar -tzf "$_tarball" 2>"$_list_err"); then
        die_code 3 "could not list the downloaded archive (corrupt download?); nothing was installed"
    fi
    if grep -q 'Removing leading' "$_list_err" 2>/dev/null; then
        die_code 3 "archive contains an unsafe path entry; refusing to extract"
    fi
    if printf '%s\n' "$_names" | grep -qE '(^/|(^|/)\.\.(/|$)|^-)'; then
        die_code 3 "archive contains an unsafe path entry; refusing to extract"
    fi
    if ! _verbose=$(tar -tvzf "$_tarball" 2>/dev/null); then
        die_code 3 "could not inspect the downloaded archive; nothing was installed"
    fi
    if printf '%s\n' "$_verbose" | grep -qE '^[lhcbp]'; then
        die_code 3 "archive contains a link or device entry; refusing to extract"
    fi
}

# ------------------------------------------------------------ preflight

preflight() {
    step "checking this machine"
    OS=$(detect_os)
    ARCH=$(detect_arch)
    log "    platform $OS/$ARCH"

    if ! command -v tar >/dev/null 2>&1; then
        die_code 1 "tar is required but was not found. Install it (e.g. sudo apt-get install -y tar) and run the same command again."
    fi
    if ! command -v curl >/dev/null 2>&1 && ! command -v wget >/dev/null 2>&1; then
        die_code 1 "neither curl nor wget was found; cannot download. Install one (e.g. sudo apt-get install -y curl ca-certificates) and run the same command again."
    fi
    if ! command -v sha256sum >/dev/null 2>&1 && ! command -v shasum >/dev/null 2>&1; then
        die_code 1 "no sha256sum or shasum found; cannot verify the download. Install coreutils (e.g. sudo apt-get install -y coreutils) and run the same command again."
    fi
    if ! command -v mktemp >/dev/null 2>&1; then
        die_code 1 "mktemp is required but was not found. Install coreutils and run the same command again."
    fi

    if [ "$OS" = "linux" ] && [ -f /etc/os-release ]; then
        _distro=$(grep '^ID=' /etc/os-release 2>/dev/null | head -1 | cut -d= -f2 | tr -d '"')
        case "$_distro" in
            ubuntu|debian) ;;
            *)
                if ! command -v apt-get >/dev/null 2>&1; then
                    log "    warning: distro '${_distro:-unknown}' has no apt-get; package tools will fail, release tools can still install"
                fi
                ;;
        esac
    fi

    # The prefix must accept the binary before anything is downloaded:
    # discovering a read-only prefix after the download wastes the user's
    # time and buries the remedy in a raw mkdir error.
    if ! mkdir -p "$BIN_DIR" 2>/dev/null; then
        die_code 1 "cannot create $BIN_DIR. Check that the parent directory exists and is writable, or choose another install root with --prefix."
    fi
    if [ -d "$DEST" ]; then
        die_code 1 "$DEST exists as a directory, not a file. Move it aside and run the same command again."
    fi
    _probe="$BIN_DIR/.aes-write-test.$$"
    if ! (printf '' > "$_probe") 2>/dev/null; then
        die_code 1 "cannot write to $BIN_DIR. Check permissions, or choose another install root with --prefix."
    fi
    rm -f "$_probe"

    # Disk: the binary itself needs only tens of MiB on the prefix
    # filesystem, but a full setup installs gigabytes under HOME and /var.
    # The hard floor therefore applies to HOME and only when a setup will
    # actually run; a bootstrap-only install into a small tmpfs prefix is
    # legitimate and must not be refused.
    _prefix_avail_kb=$(df -Pk "$PREFIX" 2>/dev/null | awk 'NR == 2 {print $4}')
    case "$_prefix_avail_kb" in
        ''|*[!0-9]*) ;;
        *)
            if [ "$_prefix_avail_kb" -lt 65536 ]; then
                die_code 1 "less than 64 MiB free on the filesystem holding $PREFIX; free up space and run the same command again."
            fi
            ;;
    esac
    _avail_kb="${AES_DF_AVAIL_KB:-}"
    if [ -z "$_avail_kb" ]; then
        _avail_kb=$(df -Pk "$HOME_DIR" 2>/dev/null | awk 'NR == 2 {print $4}')
    fi
    case "$_avail_kb" in
        ''|*[!0-9]*) ;;
        *)
            if [ "$_avail_kb" -lt 2097152 ]; then
                if [ "$MODE" != "none" ]; then
                    die_code 1 "less than 2 GiB free on the filesystem holding $HOME_DIR; a full setup needs more room. Free up space and run the same command again."
                fi
                log "    warning: less than 2 GiB free under $HOME_DIR; a full setup may run out of disk"
            elif [ "$_avail_kb" -lt 8388608 ]; then
                log "    warning: less than 8 GiB free; a full setup may run out of disk"
            fi
            ;;
    esac
}

make_tmp() {
    _base="${TMPDIR:-/tmp}"
    TMP=$(mktemp -d "$_base/aes-install.XXXXXX" 2>/dev/null) || \
        TMP=$(mktemp -d "/tmp/aes-install.XXXXXX" 2>/dev/null) || \
        die_code 1 "cannot create a temporary directory under $_base or /tmp. Check TMPDIR and free space, then run the same command again."
}

# ------------------------------------------------------------ setup chain

resume_command() {
    printf 'curl -fsSL https://raw.githubusercontent.com/%s/main/install.sh | sh -s -- %s' "$REPO" "$ORIG_ARGS_Q"
}

# run_setup hands over to the Go binary. The bootstrap passes flags through
# and returns the setup exit code unchanged; it never interprets results.
run_setup() {
    set -- setup
    case "$MODE" in
        yes)            set -- "$@" --yes ;;
        noninteractive) set -- "$@" --non-interactive ;;
    esac
    [ "$DRY_RUN" = "1" ] && set -- "$@" --dry-run
    [ "$ALLOW_UNPROVEN" = "1" ] && set -- "$@" --allow-unproven
    [ "$FORCE" = "1" ] && set -- "$@" --force
    for _t in $ONLY_LIST; do set -- "$@" --only "$_t"; done
    for _t in $EXCLUDE_LIST; do set -- "$@" --exclude "$_t"; done

    JSON_FILE=""
    if grep -aq 'json-file' "$DEST" 2>/dev/null; then
        mkdir -p "$PREFIX/logs" 2>/dev/null || true
        JSON_FILE="$PREFIX/logs/bootstrap-$(date -u +%Y%m%dT%H%M%SZ 2>/dev/null || printf 'run').json"
        set -- "$@" --json-file "$JSON_FILE"
    fi

    step "running aes setup"
    _rc=0
    if [ "$MODE" = "yes" ]; then
        HOME="$HOME_DIR" AES_HOME="$PREFIX" PATH="$BIN_DIR:$PATH" "$DEST" "$@" <"$TTY_PATH" || _rc=$?
    else
        HOME="$HOME_DIR" AES_HOME="$PREFIX" PATH="$BIN_DIR:$PATH" "$DEST" "$@" </dev/null || _rc=$?
    fi

    if [ "$_rc" = "0" ] && [ "$DRY_RUN" = "0" ]; then
        step "linking your shell environment"
        _env_rc=0
        HOME="$HOME_DIR" AES_HOME="$PREFIX" PATH="$BIN_DIR:$PATH" "$DEST" env --write --link-shell </dev/null || _env_rc=$?
        if [ "$_env_rc" != "0" ]; then
            log "aes: error: tools are installed, but linking the shell environment failed (exit $_env_rc)."
            log "Open a terminal and run: $DEST env --write --link-shell"
            _rc=6
        fi
    fi

    # Phase 6: assert the selection just installed, scoped to it.
    # Setup's own smoke ran inside the setup process; verify and doctor
    # re-derive the answer in fresh processes against the linked
    # environment, which is the claim "a new terminal works" rests on.
    # The scope flags are the same ones setup received, so the assert
    # covers exactly what was installed — no more, no less. When setup
    # ran bare, --default spells that selection explicitly: a bare
    # doctor also judges tools earlier runs tracked, and phase 6 must
    # not fail this run for a previous run's drift.
    if [ "$_rc" = "0" ] && [ "$DRY_RUN" = "0" ]; then
        step "verifying the installed selection"
        _verify_rc=0
        set -- verify
        [ "$ALLOW_UNPROVEN" = "1" ] && set -- "$@" --allow-unproven
        if [ -z "$ONLY_LIST" ] && [ -z "$EXCLUDE_LIST" ]; then set -- "$@" --default; fi
        for _t in $ONLY_LIST; do set -- "$@" --only "$_t"; done
        for _t in $EXCLUDE_LIST; do set -- "$@" --exclude "$_t"; done
        HOME="$HOME_DIR" AES_HOME="$PREFIX" PATH="$BIN_DIR:$PATH" "$DEST" "$@" </dev/null || _verify_rc=$?
        if [ "$_verify_rc" != "0" ]; then
            log "aes: error: the installed selection did not verify (exit $_verify_rc). Run: $DEST doctor"
            _rc=6
        else
            set -- doctor
            [ "$ALLOW_UNPROVEN" = "1" ] && set -- "$@" --allow-unproven
            if [ -z "$ONLY_LIST" ] && [ -z "$EXCLUDE_LIST" ]; then set -- "$@" --default; fi
            for _t in $ONLY_LIST; do set -- "$@" --only "$_t"; done
            for _t in $EXCLUDE_LIST; do set -- "$@" --exclude "$_t"; done
            HOME="$HOME_DIR" AES_HOME="$PREFIX" PATH="$BIN_DIR:$PATH" "$DEST" "$@" </dev/null || _verify_rc=$?
            if [ "$_verify_rc" != "0" ]; then
                log "aes: error: doctor found problems with the installed selection (exit $_verify_rc)."
                _rc=6
            fi
        fi
    fi

    if [ "$_rc" = "0" ]; then
        if [ "$DRY_RUN" = "1" ]; then
            log ""
            log "Dry run complete — nothing was installed. Run the same command without --dry-run to set up for real."
        else
            log ""
            log "Done — your AI coding environment is ready."
            log "Open a NEW terminal so the updated PATH takes effect, then try: aes doctor"
        fi
    else
        log ""
        case "$_rc" in
            5) log "Setup stopped at a step that needs your sudo password. Nothing privileged ran." ;;
            6) log "Setup finished, but some tools did not verify. The summary above names them." ;;
            *) log "Setup did not finish (exit $_rc). Finished work is kept." ;;
        esac
        [ -n "$JSON_FILE" ] && log "Machine-readable report: $JSON_FILE"
    fi
    return "$_rc"
}

# -------------------------------------------------------- 4/5. place + run

on_exit() {
    _rc=$?
    [ -n "$TMP" ] && rm -rf "$TMP"
    [ -n "$LOCK_DIR" ] && rm -rf "$LOCK_DIR"
    if [ "$_rc" != "0" ] && [ "$_rc" != "2" ] && [ "$MODE" != "none" ]; then
        log ""
        log "To continue, run the same command again (finished work is kept):"
        log "    $(resume_command)"
    fi
    exit "$_rc"
}

main() {
    # Remember the original arguments, quoted, before parsing consumes them.
    for _a in "$@"; do
        ORIG_ARGS_Q="$ORIG_ARGS_Q $(shell_quote "$_a")"
    done
    ORIG_ARGS_Q=${ORIG_ARGS_Q# }

    while [ $# -gt 0 ]; do
        case "$1" in
            --version)
                [ $# -ge 2 ] || usage_error "option --version requires a value"
                [ -n "$2" ] || usage_error "option --version requires a non-empty value"
                VERSION=${2#v}
                [ -n "$VERSION" ] || usage_error "option --version requires a non-empty value"
                shift 2 ;;
            --prefix)
                [ $# -ge 2 ] || usage_error "option --prefix requires a value"
                [ -n "$2" ] || usage_error "option --prefix requires a non-empty value"
                PREFIX=$2
                shift 2 ;;
            --base-url)
                [ $# -ge 2 ] || usage_error "option --base-url requires a value"
                [ -n "$2" ] || usage_error "option --base-url requires a non-empty value"
                BASE_URL=$2
                shift 2 ;;
            --yes)
                [ "$MODE" != "noninteractive" ] || usage_error "--yes and --non-interactive cannot be combined; pick one"
                MODE="yes"
                shift ;;
            --non-interactive)
                [ "$MODE" != "yes" ] || usage_error "--yes and --non-interactive cannot be combined; pick one"
                MODE="noninteractive"
                shift ;;
            --dry-run)        DRY_RUN=1; shift ;;
            --allow-unproven) ALLOW_UNPROVEN=1; shift ;;
            --force)          FORCE=1; shift ;;
            --only|--exclude)
                _flag=$1
                [ $# -ge 2 ] || usage_error "option $_flag requires a value"
                case "$2" in
                    ''|*[!A-Za-z0-9._-]*) usage_error "invalid tool name '$2' for $_flag" ;;
                esac
                if [ "$_flag" = "--only" ]; then
                    ONLY_LIST="$ONLY_LIST $2"
                else
                    EXCLUDE_LIST="$EXCLUDE_LIST $2"
                fi
                shift 2 ;;
            -h|--help) usage; exit 0 ;;
            *) usage_error "unknown option '$1'" ;;
        esac
    done

    if [ "$MODE" = "none" ] && [ "$DRY_RUN" = "0" ] && \
       { [ -n "$ONLY_LIST" ] || [ -n "$EXCLUDE_LIST" ] || [ "$FORCE" = "1" ] || [ "$ALLOW_UNPROVEN" = "1" ]; }; then
        usage_error "setup flags need --yes or --non-interactive (or --dry-run for a plan only)"
    fi

    # Home: $HOME wins, then the passwd entry, then (with an explicit
    # prefix) the prefix's parent. A bare `set -u` crash on HOME helps no
    # one, and aes itself needs a home to verify against.
    HOME_DIR="${HOME:-}"
    if [ -z "$HOME_DIR" ]; then
        HOME_DIR=$(getent passwd "$(id -u)" 2>/dev/null | awk -F: '{print $6}')
    fi
    if [ -z "$PREFIX" ]; then
        [ -n "$HOME_DIR" ] || die_code 1 "cannot determine your home directory; set HOME or pass --prefix."
        PREFIX="$HOME_DIR/.aes"
    fi
    if [ -z "$HOME_DIR" ]; then
        HOME_DIR=$(dirname "$PREFIX")
    fi
    export HOME="$HOME_DIR"

    # A relative prefix installs fine but produces a useless PATH hint;
    # normalise once, here, so every later message is absolute. Physical
    # (pwd -P), not logical: the hint must name the directory the binary
    # actually lands in, and a logical $PWD can carry symlink components
    # (/var -> /private/var on macOS) or redundant slashes that make the
    # printed path a different string from the real one.
    case "$PREFIX" in
        /*) ;;
        *) PREFIX="$(pwd -P)/$PREFIX" ;;
    esac
    while [ "$PREFIX" != "/" ] && [ "${PREFIX%/}" != "$PREFIX" ]; do
        PREFIX=${PREFIX%/}
    done
    if [ "$PREFIX" = "/" ]; then
        usage_error "refusing to install into the filesystem root; pass a real --prefix"
    fi

    BIN_DIR="$PREFIX/bin"
    DEST="$BIN_DIR/aes"

    trap on_exit EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM

    if ! mkdir -p "$PREFIX" 2>/dev/null; then
        die_code 1 "cannot create $PREFIX. Check that the parent directory exists and is writable, or choose another install root with --prefix."
    fi

    # One bootstrap at a time per prefix. mkdir is atomic on POSIX, which
    # makes it a lock that needs no flock binary. The lock is pid-aware:
    # a holder that died without cleanup (hard kill, power loss) must
    # not block the resume command until a human deletes the lock by
    # hand — the one-command promise is that re-running the command
    # is the whole recovery (retest C-1).
    LOCK_DIR="$PREFIX/.bootstrap.lock"
    if ! mkdir "$LOCK_DIR" 2>/dev/null; then
        _pid=$(cat "$LOCK_DIR/pid" 2>/dev/null || printf '')
        case "$_pid" in
            ''|*[!0-9]*)
                # The holder may be between its mkdir and writing its
                # pid. Give it a moment and read again before judging
                # the lock stale.
                sleep 1 2>/dev/null || true
                _pid=$(cat "$LOCK_DIR/pid" 2>/dev/null || printf '')
                ;;
        esac
        _alive=0
        case "$_pid" in
            ''|*[!0-9]*) ;;
            *)
                # kill -0 alone misses a holder owned by another user
                # (EPERM reads as dead); /proc and ps answer for those.
                if kill -0 "$_pid" 2>/dev/null || [ -d "/proc/$_pid" ] || ps -p "$_pid" >/dev/null 2>&1; then
                    _alive=1
                fi
                ;;
        esac
        if [ "$_alive" = "1" ]; then
            LOCK_DIR=""
            die_code 1 "another aes bootstrap is already running for $PREFIX (pid $_pid). Wait for it to finish, then run the same command again."
        fi
        # Stale lock. Reclaim by atomic rename: only one reclaimer
        # wins the mv, so two processes racing to reclaim cannot both
        # end up holding the lock. A loser, or a fresh starter that
        # took the lock in the gap, refuses as a live holder would.
        _stale="$LOCK_DIR.stale.$$"
        if ! mv "$LOCK_DIR" "$_stale" 2>/dev/null; then
            LOCK_DIR=""
            die_code 1 "another aes bootstrap is already running for $PREFIX. Wait for it to finish, then run the same command again."
        fi
        rm -rf "$_stale"
        if ! mkdir "$LOCK_DIR" 2>/dev/null; then
            LOCK_DIR=""
            die_code 1 "another aes bootstrap is already running for $PREFIX. Wait for it to finish, then run the same command again."
        fi
        log "aes: reclaimed a stale bootstrap lock (previous pid ${_pid:-unknown} is not running)"
    fi
    printf '%s\n' "$$" > "$LOCK_DIR/pid" 2>/dev/null || true

    if [ "$MODE" = "yes" ]; then
        # In `curl | sh`, stdin is the script pipe, already consumed. All
        # interaction must go through the terminal device itself. The
        # probe opens the path and asks the kernel whether the fd is a
        # terminal (`-t`): existence plus writability also match a
        # regular file and /dev/null, and a regular file at the tty
        # path used to pass this probe only for aes to refuse with
        # exit 2 later (retest B-10). The `-e` guard comes first so
        # the `<>` open cannot CREATE a missing path and report a
        # phantom terminal.
        if [ ! -e "$TTY_PATH" ] || ! (exec 3<>"$TTY_PATH" && [ -t 3 ]) 2>/dev/null; then
            die_code 2 "--yes needs a terminal, but $TTY_PATH is not available. For automation use --non-interactive instead."
        fi
    fi

    preflight
    make_tmp

    step "fetching checksums.txt"
    download "$(asset_url "checksums.txt")" "$TMP/checksums.txt" \
        || die_code 1 "download failed: checksums.txt (is version '$VERSION' published, and is the network reachable?)"
    # A checksums.txt saved with CRLF line endings must parse the same as
    # one saved with LF; strip CR once instead of failing every lookup.
    tr -d '\r' < "$TMP/checksums.txt" > "$TMP/checksums.clean" && mv "$TMP/checksums.clean" "$TMP/checksums.txt"

    # `latest` is a URL segment, never a filename. The assets are named after
    # the tag they were built from — there is no aes-latest-*.tar.gz, and the
    # name cannot be interpolated because it is chosen at build time. So the
    # concrete version is read from the release itself, before the asset name
    # that depends on it is built.
    if [ "$VERSION" = "latest" ] || [ "$VERSION" = "vlatest" ]; then
        VERSION=$(resolve_latest_version "$TMP/checksums.txt" "$OS" "$ARCH")
        [ -n "$VERSION" ] || die_code 3 "could not determine the latest version for $OS/$ARCH from checksums.txt"
        log "    latest is $VERSION"
    fi

    ASSET="aes-$VERSION-$OS-$ARCH.tar.gz"

    # Match on the asset filename, not on line order: checksums.txt covers
    # every asset in the release and only one of them is ours.
    EXPECTED=$(awk -v want="$ASSET" '{ sub(/\r$/, "", $2) } $2 == want || $2 == "*"want { print $1; exit }' "$TMP/checksums.txt")
    [ -n "$EXPECTED" ] || die_code 3 "no checksum listed for $ASSET in checksums.txt; refusing to install an unverified binary"

    # Skip-if-current: a rerun on a finished machine should be fast and
    # should not depend on the network for this step. Version alone is not
    # enough to skip — a re-released or tampered binary can report the
    # right version with the wrong bytes — so the tarball digest recorded
    # at install time must also match the published checksum. Installs
    # made before the digest was recorded simply reinstall once.
    CURRENT=""
    if [ -x "$DEST" ] && [ ! -L "$DEST" ]; then
        CURRENT=$(binary_version "$DEST" 2>/dev/null || printf '')
    fi
    SKIP_DOWNLOAD=0
    if [ -n "$CURRENT" ] && [ "$CURRENT" = "$VERSION" ]; then
        _recorded=$(cat "$PREFIX/.bootstrap-digest" 2>/dev/null || printf '')
        if [ "$_recorded" = "$EXPECTED" ]; then
            SKIP_DOWNLOAD=1
            log "    aes $VERSION is already installed at $DEST"
        else
            log "    installed aes $VERSION does not match the published checksum; reinstalling"
        fi
    elif [ -n "$CURRENT" ] && is_numeric_version "$VERSION" && is_numeric_version "$CURRENT" && ver_lt "$VERSION" "$CURRENT"; then
        log "    warning: downgrading aes from $CURRENT to $VERSION (explicitly pinned)"
    fi

    if [ "$SKIP_DOWNLOAD" = "0" ]; then
        step "downloading $ASSET"
        download "$(asset_url "$ASSET")" "$TMP/aes.tar.gz" \
            || die_code 1 "download failed: $ASSET (is version '$VERSION' published, and is the network reachable?)"

        step "verifying checksum"
        verify_checksum "$TMP/aes.tar.gz" "$EXPECTED"

        step "extracting"
        assert_safe_archive "$TMP/aes.tar.gz"
        mkdir -p "$TMP/extract"
        if ! tar -xzf "$TMP/aes.tar.gz" -C "$TMP/extract" 2>"$TMP/tar-extract.err"; then
            die_code 3 "could not extract the downloaded archive; nothing was installed"
        fi
        if find "$TMP/extract" -type l -print 2>/dev/null | grep -q .; then
            die_code 3 "archive contains a symbolic link; refusing to install"
        fi
        if [ ! -f "$TMP/extract/aes" ] || [ -L "$TMP/extract/aes" ]; then
            die_code 3 "archive did not contain a regular 'aes' binary; nothing was installed"
        fi
        chmod +x "$TMP/extract/aes"

        # Verify BEFORE placing: the bytes that will become $DEST must
        # already prove they are aes at the requested version, so a bad
        # download can never displace a working installation.
        step "verifying downloaded binary"
        if ! verify_binary "$TMP/extract/aes" "$VERSION"; then
            _got=$(binary_version "$TMP/extract/aes" 2>/dev/null || printf 'unreadable')
            die_code 6 "downloaded binary failed verification (expected aes $VERSION, got '$_got'); your existing installation was left untouched"
        fi

        step "installing to $DEST"
        NEW="$BIN_DIR/.aes.new.$$"
        BAK=""
        cp "$TMP/extract/aes" "$NEW"
        chmod 0755 "$NEW"
        if [ -e "$DEST" ] || [ -L "$DEST" ]; then
            BAK="$BIN_DIR/.aes.bak.$$"
            mv "$DEST" "$BAK"
        fi
        mv "$NEW" "$DEST"
        if ! verify_binary "$DEST" "$VERSION"; then
            rm -f "$DEST"
            if [ -n "$BAK" ]; then
                mv "$BAK" "$DEST"
                die_code 6 "installed binary failed verification; the previous aes was restored"
            fi
            die_code 6 "installed binary failed verification; no aes was left in place"
        fi
        [ -n "$BAK" ] && rm -f "$BAK"
        printf '%s\n' "$EXPECTED" > "$PREFIX/.bootstrap-digest"
    fi

    step "verifying installation"
    if ! verify_binary "$DEST" "$VERSION"; then
        die_code 6 "$DEST does not report itself as aes $VERSION; run the same command again, or remove $DEST and retry"
    fi
    "$DEST" --version >&2

    if [ "$MODE" = "none" ] && [ "$DRY_RUN" = "0" ]; then
        log ""
        log "aes installed at $DEST"
        log "add it to your PATH:"
        log "    export PATH=\"$BIN_DIR:\$PATH\""
        log ""
        log "then run:  aes setup"
        log "or re-run this installer with --yes to set up everything in one command."
        return 0
    fi

    run_setup
}

# Run only when executed, not when sourced for its functions.
#
# Detecting "was I sourced" portably is not worth the cleverness: dash, bash
# and zsh disagree, and every version of the check I tried got the
# `sh -c '. install.sh'` case wrong (there $0 is the -c script's name, which
# is not the file). So the caller says so. The bootstrap's own test sets this
# before sourcing; nothing in the `curl | sh` path can, because there is no
# caller with a shell to set it.
if [ "${AES_INSTALL_LIB_ONLY:-}" != "1" ]; then
    main "$@"
fi
