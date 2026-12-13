// Package verifier decides whether a tool is present and new enough.
//
// Verify is the ground truth. It reads the machine — PATH and the tool's own
// version output — and nothing else. It never reads the state file: state is a
// cache written from these results, so a verifier that consulted it would be
// checking its own homework and could never detect drift.
//
// A normal outcome is not an error. A tool that is not installed returns
// StatusMissing, and a tool that is too old returns StatusStale. Verify returns
// no error at all; the only thing it can report is what it found.
//
// # Platform independence
//
// Verify takes a *manifest.Tool and nothing else, and that is deliberate. The
// per-GOOS variance in a manifest lives in Tool.Install — the same tool may
// install from a GitHub release on Linux and from brew on macOS — while
// Tool.Verify and Tool.Provides are declared once for every platform. A binary
// is on PATH or it is not, no matter how it got there, so verification needs no
// host and no strategy lookup.
package verifier

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	aesexec "github.com/quangdang46/agents_environment_setup/internal/exec"
	"github.com/quangdang46/agents_environment_setup/internal/manifest"
	"github.com/quangdang46/agents_environment_setup/internal/platform"
)

// Status is the outcome of verifying one tool.
type Status string

const (
	// StatusOK means present, and — when the tool declares a version probe —
	// the probe printed a version at or above any declared minimum. A tool
	// that declares no version command at all (presence-only, e.g. srps
	// whose binary has no version flag) verifies as OK on presence alone,
	// because presence was the only claim being made. A tool that DOES
	// declare a probe does not get that pass: see StatusUnknown.
	StatusOK Status = "ok"
	// StatusMissing means a declared binary does not resolve on PATH.
	StatusMissing Status = "missing"
	// StatusStale means present but below the declared minimum.
	StatusStale Status = "stale"
	// StatusUnknown means present, with a version probe declared, but the
	// version could not be read — the version command failed, or exited 0
	// having printed no version on either stream. This holds whether or
	// not a minimum is declared: a probe that ran and produced no version
	// is a broken probe (or a broken tool), and reporting OK would record
	// an "installed" state with an empty version that no later run could
	// distinguish from a verified one (the R7 shape: a tool recorded
	// installed with version "" while its probe never proved anything).
	// Only a tool with no version command declared at all is exempt —
	// there, presence is the whole claim.
	//
	// This is deliberately not StatusOK and not StatusStale. Calling it OK
	// claims the tool meets a minimum nobody checked, and calling it Stale
	// claims it is too old, which would make aes reinstall a working tool on
	// every run. Neither is knowable from what is on the machine.
	//
	// aes setup treats this as a warning so the North Star still runs to
	// completion; aes doctor reports it as an anomaly.
	StatusUnknown Status = "unknown"
)

// Result is what Verify found. It is a value, not a pointer, so callers can
// put it in a table without ceremony.
type Result struct {
	Tool    string
	Status  Status
	Version string // raw, when detected; empty when none could be
	Path    string // resolved path of the primary binary
	// ProbeFailed reports that the version command RAN and exited non-zero —
	// the binary exists and does not work.
	//
	// It is separate from Status because StatusUnknown covers both this and
	// "the tool ran but printed something unreadable", and the two want
	// opposite treatment: an unreadable version is a warning, a broken binary
	// is something to roll back. A timeout is neither, and never sets this —
	// a slow binary is not a broken one, and rolling a working install back
	// over a slow probe is how a repair becomes damage.
	ProbeFailed bool
	// ProbeError is why the probe did not produce a version, verbatim from
	// the exec layer. Discarding it left `aes setup` saying "installed but
	// verification says unknown", which is true and useless: the refusal a
	// container's seccomp profile produces (EPERM on a syscall the binary
	// needs) reads identically to a tool printing garbage.
	//
	// It is a string rather than an error because Result is a value copied
	// into tables and JSON, and because the message is for a human reading a
	// failure report — the error's type is not the interesting part.
	ProbeError string
	// ShadowedBy is the path of a same-named binary that PATH resolves
	// before Path, whose version probe ran and exited non-zero, while the
	// binary at Path answered the probe. Empty when nothing shadows the
	// tool.
	//
	// Measured 2026-12-11: /opt/hatch/bin/vercel and /opt/hatch/bin/tailscale
	// are platform CLIs that share names with catalog tools and exit 2 on
	// the version probe. A verifier that stops at the first resolution
	// reports the impostor's failure as the tool's verdict, so setup's
	// post-install verify rolled back a correct apt install of tailscale on
	// every run — the install could never converge, and the report said
	// "unknown" without naming the binary responsible.
	//
	// When ShadowedBy is set, Path and Version describe the binary that
	// answered, and the Status is that binary's verdict. The shadowing is
	// still a fact about the machine — a shell that has not sourced
	// ~/.aes/env.sh runs the impostor — so it is carried here for doctor to
	// report, rather than being silently stepped over.
	ShadowedBy string
	// ShadowedProbeError is why the shadowing binary's probe failed,
	// verbatim from the exec layer, in the same shape as ProbeError. The
	// remedy differs by cause — a usage error means the binary is a
	// different program, a permission error means it is a broken copy — and
	// the reader cannot tell them apart from the path alone.
	ShadowedProbeError string
	// UnreadCandidates are same-named binaries the shadowing walk never
	// probed because its shared time budget ran out (see walkBudget).
	// Non-empty means the shadow question is undetermined, not answered:
	// a working binary may sit behind them. Reported rather than
	// silently dropped, because "no candidate answered" and "no
	// candidate was read" want different responses from the reader.
	UnreadCandidates []string
	// Companions carries the per-binary verdicts for every provides
	// entry other than the primary binary, in manifest order. A tool's
	// Status aggregates them (see verifyInner): a companion that does
	// not run is not a working tool, whatever the primary printed.
	Companions []CompanionResult
}

// CompanionResult is the verdict for one companion binary — a provides
// entry other than the primary binary.
//
// It mirrors Result's shape per binary because a companion fails in the
// same ways a primary does: missing, shadowed, broken, stale, or
// present with an unreadable version. PresenceOnly marks the one shape
// a primary cannot have: a companion with no declared probe, verified
// by existence alone. The flag is carried so no consumer mistakes that
// existence check for a probe that ran.
type CompanionResult struct {
	Name    string
	Status  Status
	Version string // raw, when the companion's probe read one
	Path    string // resolved path of the binary the verdict came from
	// PresenceOnly reports that the manifest declares no probe for this
	// companion, so Status rests on existence alone.
	PresenceOnly bool
	// ProbeFailed reports that the companion's probe ran and exited
	// non-zero (and was not rescued by the shadowing walk): the binary
	// exists and does not work. It feeds Result.ProbeFailed, because a
	// broken companion is a broken install in the same way a broken
	// primary is.
	ProbeFailed bool
	// ProbeError is why the companion's probe produced no version,
	// verbatim, in the same shape as Result.ProbeError.
	ProbeError string
	// ShadowedBy / ShadowedProbeError name a same-named binary earlier
	// on PATH that does not answer the companion's probe, while the
	// binary at Path does — the primary's shadowing semantics, applied
	// to the companion's name.
	ShadowedBy         string
	ShadowedProbeError string
	// UnreadCandidates are same-named binaries the companion's walk
	// never probed because the shared walk budget ran out.
	UnreadCandidates []string
}

// versionRe finds the first dotted-integer run in a line, plus any trailing
// pre-release letters.
//
// The letters are captured so the reported version is what the tool actually
// printed. tmux ships "tmux 3.6b"; matching digits alone yields "3.6", which
// compares correctly but quietly loses the "b" from anything the user sees in
// `aes list` or a doctor report.
//
// Capturing the suffix is what makes leadingInt below necessary rather than
// decorative: a component of "6b" must compare as 6, because Atoi("6b") fails
// and a failed parse that read as 0 would turn 3.6b into 3.0 — below any 3.x
// minimum, reported stale on every run and reinstalled forever. The regex and
// leadingInt are one change, not two.
//
// The match is deliberately lenient about surrounding text — every tool formats
// its version differently and one parser has to cover all of them — and strict
// about not inventing: with no digits there is no version, and the caller gets
// an empty string rather than a guess.
var versionRe = regexp.MustCompile(`\d+(?:\.\d+)*(?:[a-z]+)?`)

// gitHashRe matches a git commit hash as it appears in a version string:
// `commit=<40 hex>`, or a short form `commit=<7+ hex>`. It is used to reject
// the token before versionRe sees it, because versionRe would otherwise take
// the hash's leading digits as a version.
//
// The `commit=` prefix is required. A bare 40-hex string is not necessarily a
// hash — it could be a build identifier that happens to be all hex — and the
// cost of rejecting a real version is far higher than the cost of a hash
// slipping through, which is only a wrong version on a tool that also prints
// its real one.
var gitHashRe = regexp.MustCompile(`(?i)\bcommit=[0-9a-f]{7,40}\b`)

// namedVersionRe matches a version that a tool has explicitly labelled, such
// as `version=0.65.1` or `version: 0.65.1`.
//
// It is preferred over versionRe when both are present, because a labelled
// version is the tool's own claim about itself, while the first dotted run
// on a line is often a date. `lazygit --version` prints
// `commit=<hash>, build date=2026-09-13T05:42:30Z, ..., version=0.65.1, ...`:
// after the hash is removed, versionRe takes "2026" from the build date, which
// is a year, not a version, and the tool is reported as version 2026.
//
// The separator class allows one or more quotes, and the label is anchored
// to the start of the line or a boundary that cannot be part of another
// word — a comma, a space, or the line start. Debian-built lazygit prints:
//
//	commit=, build date=, build source='debian', version='0.57.0+ds1-1', ..., git version=2.53.0
//
// Both words are "version" and both are followed by `=`. Without the quote in
// the separator class the first is skipped (the quote follows the `=`), and
// without the anchor the second matches instead — so the tool is reported at
// version 2.53.0, which is GIT's version, while its own 0.57.0 is on the same
// line. That is the failure this pattern is shaped around: not a wrong number
// on a hard line, but the right pattern applied to a tool's neighbour.
//
// The anchor must exclude `git version=` and its kin (`gog version=`,
// `ngit version=` — any longer word ending in "version"). RE2 has no
// lookbehind, so the exclusion is done in code: the match is taken, then
// rejected if the character before the label is a letter. That is the same
// rule a lookbehind would express, and it is cheaper than a second pass.
var namedVersionRe = regexp.MustCompile(`(?i)(?:^|[, ])([A-Za-z]*)version\s*[=:]\s*['"]?(\d+(?:\.\d+)*(?:[a-z0-9.+-]*[a-z0-9])?)`)

// ansiRe matches the escape sequences a tool may embed in its version output.
//
// This is not cosmetic. `btop --version` prints:
//
//	btop version: \x1b[1m1.4.7\x1b[0m
//
// and the first digit run in that line is the "1" of "[1m", with "m" trailing
// it as a pre-release suffix. The parser therefore reported "1m", which
// compares as 1 — so a perfectly healthy btop 1.4.7 was reported stale
// against a minimum of 1.2, and aes setup would reinstall it on every run.
//
// Stripping escapes first is strictly safer than tightening the regex, because
// every other real format already works and the escape is the one thing
// standing between the line and its digits.
var ansiRe = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)

// dottedRe requires at least two components. It is only used past line 1,
// where a bare number is far more likely to be a year than a version.
var dottedRe = regexp.MustCompile(`\d+\.\d+(?:\.\d+)*(?:[a-z]+)?`)

// ExtractVersion pulls a version out of a tool's version output.
//
// Line 1 is the source, because later lines are usually copyright years or
// build metadata. A leading "v" or "go" is not part of the match, so
// "go version go1.24.0 darwin/arm64" yields "1.24.0" without special-casing.
//
// When line 1 contains no digits at all, later lines are consulted under a
// stricter rule. That rescues banner-style tools — `eza --version` prints its
// description first and "v0.23.5 [+git]" second — and it can only ever add a
// version where there was none. It cannot turn a correct extraction into a
// wrong one, because a line 1 with any version in it still wins outright.
//
// The fallback requires at least two numeric components, so a bare copyright
// year on line 2 is rejected while a real version is not.
//
// # A commit hash is not a version
//
// `lazygit --version` prints one line:
//
//	commit=17cb09fa7b08bc96d9f0e81b91f4720fc1a36700, build date=..., version=0.65.1, ...
//
// Line 1 has digits, so the old rule took the first one: `17cb`, a git short
// hash. It compared as a version and passed — by luck. A hash beginning with
// a zero (`0abc...`) compares *below* any floor, so the same tool on the same
// machine would be reported stale and reinstalled on every run. That is the
// failure mode this repo has been bitten by before: a check that passes for
// the wrong reason.
//
// So a token that is a hex hash is rejected before the first match is taken.
// The rule is deliberately narrow — it must look like a git hash, not merely
// contain digits — because a real version can be short and a real tool can
// print one. `versionRe` is then applied to the remainder, which is where
// `version=0.65.1` lives.
// oneLine collapses a multi-line error to its first line, for a field that
// ends up in a table cell or a failure report. An exec error may carry a
// shell traceback; the first line is the cause.
func oneLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func ExtractVersion(output string) string {
	lines := strings.Split(ansiRe.ReplaceAllString(output, ""), "\n")
	// Line 1 is the source, and the lenient rule applies to it: a bare "3" is a
	// legitimate version and we do not want to lose it.
	//
	// A `commit=<hash>` token is removed first. Without this, lazygit's single
	// line yields "17cb" — a git short hash — and the tool is reported as
	// version 17cb. It passes a floor of 0.40 by luck; a hash starting with a
	// zero fails the same floor and the tool is reinstalled on every run.
	first := strings.TrimSpace(lines[0])
	// A labelled `version=` wins over any other number on the line, and a
	// `commit=` hash is discarded rather than parsed. Both rules are needed:
	// dropping the hash alone still leaves `build date=2026-...` to be read as
	// the version.
	if m := namedVersionRe.FindStringSubmatch(first); m != nil {
		// m[1] is the word immediately before "version", if any. A bare
		// `version=` has an empty prefix; `git version=` has "git". The
		// latter is a different tool's version and must not win.
		if m[1] == "" {
			return m[2]
		}
	}
	if hash := gitHashRe.FindString(first); hash != "" {
		if v := versionRe.FindString(strings.Replace(first, hash, " ", 1)); v != "" {
			return v
		}
		// The hash was the only digit-bearing token on line 1, so line 1 has
		// nothing left to offer and the fallback below applies.
	} else if v := versionRe.FindString(first); v != "" {
		return v
	}
	// Only when line 1 has no digits at all do we look further. This is what
	// rescues banner-style tools — `eza --version` prints its description
	// first and the version second — and it is deliberately strict, because
	// the reason line 1 is preferred is that later lines carry copyright
	// years. Requiring at least one dot rejects a bare "2001" while accepting
	// "0.23.5".
	for _, line := range lines[1:] {
		if m := dottedRe.FindString(strings.TrimSpace(line)); m != "" {
			return m
		}
	}
	return ""
}

// CompareVersions orders two dotted-integer versions, returning -1, 0 or 1.
//
// Missing trailing components are zero, so "14.1" equals "14.1.0". That is
// deliberately not semver: semver would call 14.1 less than 14.1.0, and the
// question being asked here is only "is this at least the minimum".
func CompareVersions(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	for i := range max(len(as), len(bs)) {
		av, bv := componentAt(as, i), componentAt(bs, i)
		if av != bv {
			if av < bv {
				return -1
			}
			return 1
		}
	}
	return 0
}

// componentAt reads the i-th dotted component, treating a missing one as zero
// and a malformed one as zero rather than failing the whole comparison.
func componentAt(parts []string, i int) int {
	if i >= len(parts) {
		return 0
	}
	return leadingInt(parts[i])
}

// leadingInt reads the digits at the start of s and ignores any trailing
// letters, so "6b" in "3.6b" compares as 6. Reading it as 0 instead would make
// every pre-release look older than the release it precedes.
func leadingInt(s string) int {
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	n, err := strconv.Atoi(s[:end])
	if err != nil {
		return 0
	}
	return n
}

// LookPathFor finds a binary on PATH or in the AES bin directory.
//
// AES owns ~/.aes/bin — that is where every strategy that writes its own
// binary puts it, and it is what `aes env --write` adds to PATH (internal/envgen
// writes the same path into the generated env.sh). A tool that aes installed
// minutes ago is therefore on the machine and NOT on PATH, because a shell has
// to source env.sh first, and no shell has in a fresh process.
//
// Searching PATH alone made the difference between "aes installed this and it
// works" and "aes did not install this" indistinguishable from the verifier's
// side, which reported a working install as missing. That is not a test
// convenience: it is the difference between a user who activated the
// environment and one who did not, and a tool's status should not depend on
// which of those is true.
func LookPathFor(bin string) (string, error) {
	return LookPathIn(Target{}, bin)
}

// LookPathIn is LookPathFor against a named machine: the AES bin directory
// first, then PATH.
func LookPathIn(tgt Target, bin string) (string, error) {
	if cands := candidates(tgt, bin); len(cands) > 0 {
		return cands[0], nil
	}
	return "", fmt.Errorf("verifier: %q is on neither PATH nor %s", bin, tgt.binDir())
}

// candidates is every executable named bin the machine offers, in resolution
// order: the AES bin directory first, then each PATH directory in order.
//
// The AES bin directory first is load-bearing. A developer with ripgrep 15
// installed by aes at ~/.aes/bin/ripgrep and ripgrep 13 at /usr/bin/ripgrep
// got whichever came first on PATH — the old one. A tool below its floor
// then reads as stale, `aes setup` reinstalls it, and the next run reads the
// same old binary again. The install never converges.
//
// AES-first also matches what the user sees after `source ~/.aes/env.sh`,
// which prepends exactly this directory. In a shell that has sourced it the
// two orders agree; in one that has not, AES-first is the answer that
// describes the copy aes is responsible for.
//
// The full list, not just the first hit, because resolution order is where
// PATH shadowing lives: an unrelated binary earlier on PATH wins the name
// while the tool itself sits later. Verify needs the later entries to tell
// "the tool is broken" from "the name is taken" — see ShadowedBy.
//
// Duplicates are dropped by resolved path: the AES bin directory is usually
// also a PATH entry (env.sh put it there), and probing the same file twice
// would report one binary as shadowing itself.
func candidates(tgt Target, bin string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" || !executableFile(p) {
			return
		}
		key := p
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			key = resolved
		}
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, p)
	}
	if aesBin := tgt.binDir(); aesBin != "" {
		add(filepath.Join(aesBin, bin))
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			// An empty PATH element means the current directory to a shell,
			// and exec.LookPath reads it the same way.
			dir = "."
		}
		p := filepath.Join(dir, bin)
		if !filepath.IsAbs(p) {
			if abs, err := filepath.Abs(p); err == nil {
				p = abs
			}
		}
		add(p)
	}
	return out
}

// executableFile reports whether p is a file a shell could run: present, not
// a directory, with an execute bit. It is the same test exec.LookPath makes
// on Unix, spelled out because candidates enumerates directories LookPath
// would stop at the first of.
func executableFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && st.Mode()&0o111 != 0
}

// pathUnderAESBin reports whether p is a binary AES installed into its own
// bin directory. The distinction decides the shadowing walk: a probe failure
// from an AES-installed binary is AES's own claim failing and must stand,
// while a probe failure from a host binary may only mean the name is taken.
func pathUnderAESBin(tgt Target, p string) bool {
	binDir := tgt.binDir()
	if binDir == "" || p == "" {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(binDir); err == nil {
		binDir = resolved
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	rel, err := filepath.Rel(binDir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// shadowWalkWarranted reports whether a failed primary probe may be a PATH
// shadow rather than a broken tool, and therefore whether Verify should
// probe the remaining same-named binaries.
//
// Only a probe that RAN and exited non-zero qualifies (ProbeFailed). The
// other failure shapes must not start the walk:
//
//   - A timeout never sets ProbeFailed: a slow binary is not an impostor,
//     and walking past it would verify against a stranger's copy while the
//     real tool was merely slow (the pi lesson).
//   - A runtime refusal never sets ProbeFailed: the binary is the tool and
//     the interpreter is too old; another copy probes the same interpreter.
//   - A probe that exits 0 without printing a version (the slb shape) means
//     the probe or the manifest is wrong; walking past it would mask the
//     defect that shape exists to expose.
//   - An AES-bin binary is AES's own install; its failure is the verdict,
//     and rescuing it with a host copy would record a success AES never
//     produced.
func shadowWalkWarranted(tgt Target, res Result) bool {
	return res.ProbeFailed && res.Path != "" && !pathUnderAESBin(tgt, res.Path)
}

// AESBinDir is the directory AES installs its own binaries into, or "" when it
// cannot be determined (no home, or HOME is somewhere unreadable).
//
// It is the Target{} form — the user's own home. Callers holding an App should
// use Target{App.Home}.binDir() instead; see Target for why.
func AESBinDir() string {
	return Target{}.binDir()
}

// lookPath is the internal spelling used by Verify, kept separate so the
// exported helper is the one callers outside this package reach for.
func lookPath(tgt Target, bin string) (string, error) { return LookPathIn(tgt, bin) }

// probeEnv is the environment a version probe runs in: the current one, with
// the AES bin directory prepended to PATH.
//
// Prepending rather than replacing: the probe may need the rest of the machine
// (a dynamic linker, a config directory, a runtime), and a stripped environment
// would turn a working tool into a failing one for reasons that have nothing
// to do with the tool.
// probeEnv is the environment a version probe runs in: the current one, with
// the AES bin directory prepended to PATH and HOME carried across.
//
// Prepending rather than replacing: the probe may need the rest of the machine
// (a dynamic linker, a config directory, a runtime), and a stripped environment
// would turn a working tool into a failing one for reasons that have nothing
// to do with the tool.
//
// HOME is carried because a probe is an ordinary command run on the user's
// machine, and the tools that insist on one — `ru` aborts under `set -u`
// without it — are entitled to the user's real HOME rather than a substitute.
// That entitlement is also a security property, and the substitute was a
// disaster: the obvious manifest workaround was
// `HOME="${HOME:-/tmp/aes-ru-home}" ru --version`, and ru's line 249 runs
// `source "${TOON_SH_PATH:-$HOME/.local/lib/toon.sh}"` at load, before
// argument dispatch. Because the probe ran with no HOME at all, the fallback
// fired, /tmp is 1777, and any local user could pre-create
// /tmp/aes-ru-home/.local/lib/toon.sh and have it execute on every
// `aes verify`, `aes list` and `aes setup` — while the real version line still
// printed, so nothing looked wrong. Reproduced 2026-09-30.
//
// The fallback when HOME is genuinely unset is the AES_HOME, which aes owns and
// creates at 0700 under the user's home — never a predictable path in a
// world-writable directory.
func probeEnv(tgt Target) []string {
	env := os.Environ()

	// A dry-run verify probes under a private scratch HOME (see
	// verifyInner): HOME and every XDG base directory point into the
	// scratch, so a probe's cache/state writes land there and are
	// removed with it. HOME is still always set and still names a
	// directory no other local user can write to, which is the property
	// the real-HOME rule below protects; what changes is only whose
	// directory receives the probe's side effects.
	if tgt.probeScratch != "" {
		env = setEnv(env, "HOME", tgt.probeScratch)
		env = setEnv(env, "XDG_CACHE_HOME", filepath.Join(tgt.probeScratch, "cache"))
		env = setEnv(env, "XDG_STATE_HOME", filepath.Join(tgt.probeScratch, "state"))
		env = setEnv(env, "XDG_CONFIG_HOME", filepath.Join(tgt.probeScratch, "config"))
		env = setEnv(env, "XDG_DATA_HOME", filepath.Join(tgt.probeScratch, "data"))
	} else if os.Getenv("HOME") == "" {
		// HOME first, and by REPLACEMENT rather than by append. A process launched
		// as `env -i` or by a CI runner can have HOME present and empty, and
		// appending a second HOME to os.Environ() leaves the child to pick one of
		// two — which is how a probe ends up with an empty home despite the line
		// that was supposed to give it one. Measured 2026-09-30: with HOME="",
		// probeEnv returned both "HOME=" and "HOME=<the AES home>".
		if home := tgt.home(); home != "" {
			env = setEnv(env, "HOME", home)
		}
	}

	dir := tgt.binDir()
	if dir == "" {
		return env
	}
	// Prepend rather than replace: the probe may need the rest of the machine
	// (a dynamic linker, a config directory, a runtime).
	if old, ok := lookupEnv(env, "PATH"); ok {
		env = setEnv(env, "PATH", dir+string(os.PathListSeparator)+old)
	} else {
		env = append(env, "PATH="+dir)
	}
	return env
}

// probeCandidate runs a version probe so that the shell resolves the tool's
// name to cand, by putting cand's directory first on the probe PATH.
//
// The probe is a shell command that names the tool (`vercel --version`), and
// every version command in the catalog has that shape, so PATH order is what
// selects the binary under test. Prepending the candidate's directory ahead
// of the AES bin directory and the rest of PATH makes the probe answer about
// that candidate and no other; the remainder of the environment is probeEnv,
// unchanged, so the candidate gets the same HOME and PATH tail the primary
// probe gets.
func probeCandidate(ctx context.Context, tgt Target, command, cand string) (aesexec.Result, error) {
	return probeCandidateTimeout(ctx, tgt, command, cand, aesexec.VerifyTimeout)
}

func probeCandidateTimeout(ctx context.Context, tgt Target, command, cand string, timeout time.Duration) (aesexec.Result, error) {
	env := probeEnv(tgt)
	dir := filepath.Dir(cand)
	if old, ok := lookupEnv(env, "PATH"); ok {
		env = setEnv(env, "PATH", dir+string(os.PathListSeparator)+old)
	} else {
		env = append(env, "PATH="+dir)
	}
	return aesexec.Run(ctx, command, aesexec.Options{
		Timeout: timeout,
		Env:     env,
	})
}

// walkBudget is the one deadline every shadowing walk in a single Verify
// shares (issue #44).
//
// Each candidate used to get the full verify timeout, so a PATH carrying
// N slow or hanging same-named binaries could add N timeouts to one
// tool's verify — and doctor verifies the whole catalog. The bound is
// structural now: all walks in one Verify draw from a single budget of
// one VerifyTimeout, started lazily at the first walk. A candidate
// receives whatever time remains; when nothing remains, the walk stops
// and the candidates it never probed are reported as unread rather than
// silently dropped. A verify therefore costs at most its primary probes
// plus one timeout of walking, however many impostors PATH carries.
type walkBudget struct {
	deadline time.Time
}

// remaining starts the budget on first use and reports what is left of
// it. Starting lazily matters: the budget bounds walking, not the
// primary probes that precede it.
func (b *walkBudget) remaining() time.Duration {
	if b.deadline.IsZero() {
		b.deadline = time.Now().Add(aesexec.VerifyTimeout)
	}
	return time.Until(b.deadline)
}

// walkShadow probes the candidates after the PATH-resolved one and returns
// the first that answers the probe with a version.
//
// A candidate rescues only by answering: exit 0 with a parseable version. A
// candidate whose probe fails, times out, or prints no version is stepped
// over without a verdict — it proves nothing about the tool, and stopping at
// it would let a second impostor veto the real binary behind it. When no
// candidate answers, the walk reports nothing and the primary verdict stands:
// shadowing is a claim about a second binary, and it is only made when that
// binary was actually read.
//
// Probing draws from budget, shared across every walk in the Verify. When
// the budget runs out mid-walk, the candidates never probed come back as
// unread: "none answered" must not be claimed for binaries nobody read.
func walkShadow(ctx context.Context, tgt Target, command string, cands []string, budget *walkBudget) (path, version string, ok bool, unread []string) {
	for i, cand := range cands[1:] {
		rem := budget.remaining()
		if rem <= 0 {
			return "", "", false, cands[1+i:]
		}
		run, err := probeCandidateTimeout(ctx, tgt, command, cand, rem)
		if err != nil {
			if ctx.Err() != nil {
				return "", "", false, cands[1+i:]
			}
			continue
		}
		if v := extractFromRun(run); v != "" {
			return cand, v, true, nil
		}
	}
	return "", "", false, nil
}

// extractFromRun reads a version out of a completed probe run: stdout
// first, then stderr.
//
// Stderr is not a fallback of desperation — some tools print their version
// there by design (the java shape: `java -version` writes to stderr and
// exits 0). Reading stdout alone reported such a tool unknown forever:
// installed, working, and reinstalled on every run because its version
// could never be read (M9). Stdout still wins when both carry digits,
// because a tool that prints its version on stdout and a warning on stderr
// must not be reported at the warning's number. The order is the same one
// the shadow walk uses, so the primary probe and a rescuing candidate are
// judged by one rule, not two that can drift.
func extractFromRun(run aesexec.Result) string {
	if v := ExtractVersion(run.Stdout); v != "" {
		return v
	}
	return ExtractVersion(run.Stderr)
}

// setEnv replaces key in env, or appends it when absent. The returned slice is
// mutated in place where it can be, so a caller holding the result does not end
// up with two entries for one key.
func setEnv(env []string, key, value string) []string {
	for i, kv := range env {
		if strings.HasPrefix(kv, key+"=") {
			env[i] = key + "=" + value
			return env
		}
	}
	return append(env, key+"="+value)
}

// lookupEnv reads key out of an env slice, the same way the shell would: the
// first entry wins, which is the entry a shell applies last.
func lookupEnv(env []string, key string) (string, bool) {
	for _, kv := range env {
		if strings.HasPrefix(kv, key+"=") {
			return strings.TrimPrefix(kv, key+"="), true
		}
	}
	return "", false
}

// Target is the machine a verification is about.
//
// It exists because the verifier needs two facts that are not in the manifest:
// which platform's floor applies, and which directory holds the binaries AES
// installed. A field added to `platform.Host` for the second would be wrong —
// Host describes the operating system, and where AES puts its own files is a
// property of the run.
//
// The second field is not a convenience. `os.UserHomeDir()` and `App.Home` are
// the same value in production and DIFFERENT in a test, because App.Home is
// injected and the user's home is not. Re-deriving AES_HOME inside the verifier
// therefore made the verifier's answer depend on the developer's real machine:
// `aes uninstall yq` in a test with a temp AES_HOME found the *developer's*
// real ~/.aes/bin/yq, decided the removal had failed, and exited 6. The
// verifier reports the truth about a machine, and which machine is the
// caller's decision to make — never something the callee re-derives.
type Target struct {
	// Host selects the per-platform version floor. Nil means "no host", and a
	// tool with a per-platform floor then falls back to its default.
	Host *platform.Host
	// AESHome is the directory whose bin/ holds the binaries AES installed.
	// Empty means "use the user's home", which is the right default for a
	// library caller and the wrong one for anything holding an App.
	AESHome string
	// DryRun marks a preview run: probes must not change anything in the
	// user's HOME (invariant I6). A version probe is an ordinary command,
	// and ordinary commands write cache and state directories on mere
	// invocation — `vault version` creates ~/.cache/snowflake, `gh`
	// writes ~/.local/state/gh/device-id — so a dry run that probed with
	// the real HOME changed the filesystem it promised not to touch
	// (measured 2026-12-11, retest round 3 D-1). In DryRun mode probes
	// run with HOME pointed at a private scratch directory instead; see
	// probeEnv.
	DryRun bool

	// probeScratch is the private HOME a DryRun verify probes under. It
	// is created by verifyInner and removed when the verify returns;
	// empty means probes see the user's real HOME.
	probeScratch string
}

// Home returns AES_HOME, falling back to the user's home when the caller did
// not say. Callers that hold an App always should.
func (t Target) home() string {
	if t.AESHome != "" {
		return t.AESHome
	}
	return DefaultAESHome()
}

// binDir is where this target's AES-installed binaries live, or "" when it
// cannot be determined.
func (t Target) binDir() string {
	home := t.home()
	if home == "" {
		return ""
	}
	return filepath.Join(home, "bin")
}

// DefaultAESHome is the AES_HOME a caller that has none implies: ~/.aes.
func DefaultAESHome() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".aes")
}

// Verify reports what is true of t on this machine right now, using the
// caller's own home for AES's bin directory.
//
// The floor applied is the scalar or the "" entry. Per-platform floors are
// honoured only by VerifyIn, which knows which platform to ask for — this form
// keeps the old behaviour for callers with no host.
func Verify(t *manifest.Tool) Result {
	return VerifyIn(Target{}, t)
}

// VerifyIn is Verify against a named machine. Anything holding an App — every
// command in this binary — should use it, because App.Home is the AES_HOME that
// run actually installed into.
func VerifyIn(tgt Target, t *manifest.Tool) Result {
	return VerifyContextIn(context.Background(), tgt, t)
}

// VerifyFor is Verify against a named host, for callers that have a platform
// but no AES_HOME.
func VerifyFor(h *platform.Host, t *manifest.Tool) Result {
	return VerifyIn(Target{Host: h}, t)
}

// VerifyContextIn is VerifyIn with cancellation, so a run over a whole set
// stops when the user interrupts it. This is the form callers should reach for.
func VerifyContextIn(ctx context.Context, tgt Target, t *manifest.Tool) Result {
	res, _ := verifyInner(ctx, tgt, t)
	return res
}

// VerifyContextFor is VerifyContextIn with a host and no explicit AES_HOME.
func VerifyContextFor(ctx context.Context, h *platform.Host, t *manifest.Tool) Result {
	return VerifyContextIn(ctx, Target{Host: h}, t)
}

// VerifyContext is Verify with cancellation, using the caller's own home.
func VerifyContext(ctx context.Context, t *manifest.Tool) Result {
	return VerifyContextIn(ctx, Target{}, t)
}

// binarySpec is one binary a tool declares, with the probe that judges
// it. The primary spec carries verify.version; a companion spec carries
// its provides entry's version, or nil for a presence-only companion.
type binarySpec struct {
	name    string
	version *manifest.VersionCheck
	primary bool
}

// binarySpecs is everything that must resolve for the tool to count as
// present: the primary binary first, then each companion, deduplicated
// by name.
//
// The primary is verify.command when declared. Without one, the first
// provides entry is primary and its own declared probe (if any) judges
// it — a verify:null tool's first binary is the one its Path and
// Version describe. A provides entry naming the primary is the primary,
// not a companion; manifest validation already forbids it carrying a
// second probe declaration.
func binarySpecs(t *manifest.Tool) []binarySpec {
	var specs []binarySpec
	seen := map[string]bool{}
	add := func(s binarySpec) {
		if s.name == "" || seen[s.name] {
			return
		}
		seen[s.name] = true
		specs = append(specs, s)
	}
	if t.Verify != nil && t.Verify.Command != "" {
		add(binarySpec{name: t.Verify.Command, version: t.Verify.Version, primary: true})
	}
	for _, p := range t.Provides {
		add(binarySpec{name: p.Name, version: p.Version, primary: len(specs) == 0})
	}
	return specs
}

// binaryVerdict is probeBinary's outcome for one binary, in the shape
// both Result (primary) and CompanionResult (companions) are built from.
type binaryVerdict struct {
	status             Status
	version            string
	path               string
	probeFailed        bool
	probeError         string
	shadowedBy         string
	shadowedProbeError string
	unread             []string
}

// probeBinary judges one binary: presence from cands, then its declared
// probe under the same rules whatever the binary's role — the primary
// and a companion fail in the same ways and are read by the same code,
// so the two cannot drift into different notions of "works".
//
// cands must be non-empty; absence is the caller's verdict to record.
func probeBinary(ctx context.Context, tgt Target, spec binarySpec, cands []string, budget *walkBudget) binaryVerdict {
	v := binaryVerdict{status: StatusOK, path: cands[0]}
	if spec.version == nil || spec.version.Command == "" {
		// No probe declared: presence was the only claim, and it held.
		return v
	}
	// The version command can fail, hang, or print something unparseable. A
	// declared minimum that could not be checked is reported as unknown, never
	// resolved into a verdict the machine does not support.
	//
	// The probe runs against the resolved candidate, with the AES bin
	// directory on PATH. A tool resolved out of ~/.aes/bin — which is where
	// every strategy that writes its own binary puts it — was found by
	// absolute path above, but the probe below is a shell command that names
	// the tool, and `sh` resolves names against PATH. Without this the tool
	// was present and found, and then its own version command could not be
	// run, so it reported as unknown. That is the same missing-PATH
	// assumption as lookPath, one layer later.
	run, err := probeCandidate(ctx, tgt, spec.version.Command, v.path)
	// The floor is the one for THIS platform. A tool declaring
	// min: {darwin: 26, linux: 18} is satisfied by node 18 on linux; reading
	// the scalar would report it stale, which is the node-18 failure that
	// started bead 8tv.
	min := spec.version.Min.FloorFor(goosOf(tgt.Host))
	if err != nil {
		// ErrFailed is the binary running and failing; ErrTimeout is the probe
		// running out of budget. Only the first says anything about the tool.
		//
		// The error's one line is not enough on its own: "command failed
		// with exit code 1" names the failure but not its content, and the
		// content is where an interpreter announces itself. The probe's
		// stderr tail is carried alongside, because the runtime check below
		// reads it — and without it every refusal looked like a seccomp
		// block. One line here only in the sense that the tail is bounded:
		// the refusal's wording is the whole point of keeping it.
		// Eight lines, kept and then filtered: an interpreter's cause hides
		// above its own stack noise. Measured against node 18.19.1 running
		// pi 1.2.0: the last three lines are frames (`at
		// Function.executeUserEntryPoint`, `Node.js v18.19.1`) and the
		// SyntaxError naming `enableCompileCache` is four lines up. A tail of
		// three classified every such refusal as a seccomp block, and eight
		// unfiltered lines buried the cause under a stack. Filtering the
		// frames leaves the cause and drops the noise.
		probeErr := oneLine(err.Error()) + "\n" + refusalCause(run.Stderr)
		// A runtime that cannot parse the bundle is a refusal of the
		// environment, not a defect of the install, and the difference
		// decides whether the binary should be rolled back.
		//
		// Measured on ubuntu:24.04 with node 18.19.1: pi 1.2.0 installs
		// cleanly and then the probe exits 1 with
		// "node:module does not provide an export named 'enableCompileCache'".
		// Treating that as a broken binary discarded a correct install and
		// restored whatever was there before, so a run reported "the
		// installed binary does not run; the previous one has been restored"
		// when the truth was "this host's node is 18 and this needs 22".
		// Rolling back cannot fix an interpreter, so the rollback is skipped
		// and the caller's runtime-version message gets to say why.
		v.probeFailed = errors.Is(err, aesexec.ErrFailed) && !LooksLikeRuntimeRefusal(probeErr)
		// The exec error is kept: it is the difference between "this tool is
		// broken" and "your environment will not run this binary", and only
		// the refusal names the second.
		v.probeError = probeErr
		// PATH shadowing: the binary that failed may not be the tool at all,
		// only an unrelated program that owns the name earlier on PATH. When
		// the failure shape allows it (see shadowWalkWarranted), the verdict
		// is taken from the first later binary that answers the probe, and
		// the impostor is named in ShadowedBy. Without this, setup's
		// post-install verify read the impostor, rolled back a correct
		// install, and repeated that on every run.
		if shadowWalkWarranted(tgt, Result{ProbeFailed: v.probeFailed, Path: v.path}) {
			path, version, ok, unread := walkShadow(ctx, tgt, spec.version.Command, cands, budget)
			v.unread = unread
			if ok {
				v.shadowedBy = v.path
				v.shadowedProbeError = v.probeError
				v.path = path
				v.version = version
				// The binary the verdict came from ran and answered, so
				// nothing about it is broken: ProbeFailed must not survive
				// the rescue, or setup would roll back the working install
				// the walk just found.
				v.probeFailed = false
				v.probeError = ""
				v.unread = nil
				v.status = StatusOK
				if min != "" && CompareVersions(version, min) < 0 {
					v.status = StatusStale
				}
				return v
			}
		}
		// The probe was declared and it did not produce a version, so the
		// verdict is unknown whether or not a floor was declared. The
		// earlier shape returned OK when min was empty, which recorded a
		// tool "installed" with version "" on the strength of a probe
		// that had just failed (R7) — a success no evidence supported,
		// and one a later run could not tell from a verified install.
		v.status = StatusUnknown
		return v
	}
	v.version = extractFromRun(run)
	switch {
	case v.version == "":
		// The probe exited 0 and printed no version on either stream:
		// the slb shape (a wrong flag spelling that errors yet exits 0),
		// or a tool whose version format the parser cannot read. Either
		// way the declared probe proved nothing, so OK would be a claim
		// nobody checked — unknown regardless of any floor.
		v.status = StatusUnknown
	case min != "" && CompareVersions(v.version, min) < 0:
		v.status = StatusStale
	}
	return v
}

func verifyInner(ctx context.Context, tgt Target, t *manifest.Tool) (Result, error) {
	res := Result{Tool: t.Name, Status: StatusMissing}

	if t.Verify != nil && t.Verify.Plugin != nil {
		return verifyPlugin(tgt, t, res), nil
	}

	// A dry run promises to change nothing, and a probe is an ordinary
	// command that may write cache/state directories into HOME on mere
	// invocation (`vault version` creates ~/.cache/snowflake). Point
	// dry-run probes at a private scratch HOME so the promise holds for
	// the probe's side effects too, not just aes's own writes. The
	// scratch is an MkdirTemp directory — 0700, unpredictable name,
	// created with O_EXCL — so it does not reopen the predictable-/tmp
	// hazard probeEnv's real-HOME rule exists to close: HOME is always
	// set, and no other local user can pre-create files inside it.
	if tgt.DryRun && tgt.probeScratch == "" {
		scratch, err := os.MkdirTemp("", "aes-probe-")
		if err != nil {
			res.Status = StatusUnknown
			res.ProbeError = fmt.Sprintf("dry-run probe scratch: %v", err)
			return res, nil
		}
		defer os.RemoveAll(scratch)
		tgt.probeScratch = scratch
	}

	// verify.command is the primary binary; provides lists the rest. Every one
	// of them must resolve, not just the first — a tool can ship a binary that
	// resolved while a companion it needs did not.
	specs := binarySpecs(t)
	if len(specs) == 0 {
		// Manifest validation rejects a tool that checks nothing, so this is
		// unreachable from a validated manifest. Fail closed rather than
		// reporting a tool as OK when nothing was actually checked.
		return res, nil
	}

	// Presence is the first candidate resolving, exactly as before; the full
	// candidate list per binary is kept because the shadowing walk needs
	// the entries resolution order would have stepped over.
	candLists := make(map[string][]string, len(specs))
	missing := false
	for _, s := range specs {
		cands := candidates(tgt, s.name)
		candLists[s.name] = cands
		if len(cands) == 0 {
			missing = true
		}
	}

	// Every present binary is probed, companions included, even when
	// another binary is missing: "the primary is gone but the companion
	// runs" is a different machine from "nothing is here", and doctor
	// can only say which if the companion was read. All walks draw from
	// one budget, so a PATH full of impostors cannot multiply the cost.
	budget := &walkBudget{}
	verdicts := make(map[string]binaryVerdict, len(specs))
	for _, s := range specs {
		cands := candLists[s.name]
		if len(cands) == 0 {
			verdicts[s.name] = binaryVerdict{status: StatusMissing}
			continue
		}
		verdicts[s.name] = probeBinary(ctx, tgt, s, cands, budget)
	}

	primary := verdicts[specs[0].name]
	res.Path = primary.path
	res.Version = primary.version
	res.ProbeError = primary.probeError
	res.ShadowedBy = primary.shadowedBy
	res.ShadowedProbeError = primary.shadowedProbeError
	res.UnreadCandidates = primary.unread
	res.ProbeFailed = primary.probeFailed

	// The tool's verdict aggregates its binaries'. A companion that
	// does not run is not a working tool: the primary shells out to it
	// at runtime, so reporting OK on the primary's word alone is the
	// claim issue #43 exists to retire. Unknown outranks stale — a
	// binary whose version could not be read is not known to be old —
	// and missing outranks both.
	anyUnknown := primary.status == StatusUnknown
	anyStale := primary.status == StatusStale
	for _, s := range specs[1:] {
		v := verdicts[s.name]
		cr := CompanionResult{
			Name:               s.name,
			Status:             v.status,
			Version:            v.version,
			Path:               v.path,
			PresenceOnly:       s.version == nil || s.version.Command == "",
			ProbeFailed:        v.probeFailed,
			ProbeError:         v.probeError,
			ShadowedBy:         v.shadowedBy,
			ShadowedProbeError: v.shadowedProbeError,
			UnreadCandidates:   v.unread,
		}
		res.Companions = append(res.Companions, cr)
		if v.probeFailed {
			// A broken companion is a broken install: setup's rollback
			// and no-retry decisions read ProbeFailed, and they must
			// see the companion's failure, not just the primary's.
			res.ProbeFailed = true
		}
		anyUnknown = anyUnknown || v.status == StatusUnknown
		anyStale = anyStale || v.status == StatusStale
	}
	switch {
	case missing:
		res.Status = StatusMissing
	case anyUnknown:
		res.Status = StatusUnknown
	case anyStale:
		res.Status = StatusStale
	default:
		res.Status = StatusOK
	}
	return res, nil
}

// goosOf is the platform a verification is running on, or "" when the caller
// did not say. A tool with a scalar floor behaves identically either way; a
// per-platform floor falls back to its default, which is the safe direction —
// it under-claims rather than over-claims.
func goosOf(h *platform.Host) string {
	if h == nil {
		return ""
	}
	return string(h.OS)
}

// binaries is everything that must resolve for the tool to count as present:
// the primary verify.command first, then each provides entry, deduplicated.
// It is the names view of binarySpecs — one computation of the binary
// list, so presence checks and probing can never disagree about it.
func binaries(t *manifest.Tool) []string {
	specs := binarySpecs(t)
	out := make([]string, 0, len(specs))
	for _, s := range specs {
		out = append(out, s.name)
	}
	return out
}

// looksLikeRuntimeRefusal reports whether a probe failure names a missing
// export, an unparsable token, or otherwise an interpreter too old to parse
// the bundle it was handed.
//
// This is the same decision the CLI makes when it words a failure, and it is
// deliberately one function in one place: two copies of "is this an
// interpreter problem" will eventually disagree, and the symptom is a message
// that contradicts the action taken beside it. The verifier owns it because
// its answer decides a rollback; the CLI reads the same predicate rather than
// re-deriving it.
func LooksLikeRuntimeRefusal(probeErr string) bool {
	low := strings.ToLower(probeErr)
	for _, sub := range []string{
		"does not provide an export",
		"unexpected token",
		"invalid or unexpected token",
		"cannot use import statement",
		"unexpected identifier",
		"is not defined:",
		"not syntactically valid",
		"unsupported target",
		"requires a newer",
		"node:module",
	} {
		if strings.Contains(low, sub) {
			return true
		}
	}
	return false
}

// refusalCause extracts the one line that explains a failed probe: the
// interpreter's error, minus its stack.
//
// node announces a refusal with an error class line (SyntaxError,
// ReferenceError, TypeError) that carries the cause, and then frames (`at
// ...`, `Node.js vNN`) that carry nothing for this purpose. Keeping the
// error-class line and dropping the frames leaves a refusal that reads as
// "enableCompileCache is missing" rather than seven lines of module paths.
// Lines are scanned newest-first so a late error wins; anything else is the
// failure with no explanation attached, which is returned whole rather than
// guessed at.
func refusalCause(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		for _, cls := range []string{
			"SyntaxError", "ReferenceError", "TypeError",
			"Error:", "error:", "Error ",
		} {
			if strings.Contains(line, cls) {
				return line
			}
		}
	}
	return lastLines(s, 2)
}

// lastLines returns the last n non-empty lines of s, for the fallback in
// refusalCause and anywhere a probe's recent output is the diagnosis.
func lastLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	kept := make([]string, 0, n)
	for i := len(lines) - 1; i >= 0 && len(kept) < n; i-- {
		if strings.TrimSpace(lines[i]) == "" {
			continue
		}
		kept = append([]string{lines[i]}, kept...)
	}
	return strings.Join(kept, "\n")
}

// verifyPlugin judges a shell plugin by presence + pinned entry digest.
// It never sources the entry: executing the thing being verified would
// make verify a code-execution path. A digest mismatch is StatusStale
// (present, but not the pinned bytes), so setup reinstalls it.
func verifyPlugin(tgt Target, t *manifest.Tool, res Result) Result {
	pv := t.Verify.Plugin
	home := tgt.home()
	if home == "" {
		res.Status = StatusUnknown
		res.ProbeError = "cannot determine AES_HOME"
		return res
	}
	path := filepath.Join(home, "plugins", t.Name, pv.Entry)
	res.Path = path
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			res.Status = StatusMissing
			return res
		}
		res.Status = StatusUnknown
		res.ProbeError = err.Error()
		return res
	}
	if !info.Mode().IsRegular() {
		res.Status = StatusUnknown
		res.ProbeError = "plugin entry is not a regular file"
		return res
	}
	f, err := os.Open(path)
	if err != nil {
		res.Status = StatusUnknown
		res.ProbeError = err.Error()
		return res
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		res.Status = StatusUnknown
		res.ProbeError = err.Error()
		return res
	}
	// Version is the pinned release tag, read from the install target
	// for this host when known, else any target (they pin the same tag).
	for _, tgt2 := range t.Install {
		res.Version = tgt2.ReleaseTag
		break
	}
	if hex.EncodeToString(h.Sum(nil)) != pv.EntrySHA256 {
		res.Status = StatusStale
		res.ProbeError = "plugin entry sha256 does not match the pinned digest"
		return res
	}
	res.Status = StatusOK
	return res
}
