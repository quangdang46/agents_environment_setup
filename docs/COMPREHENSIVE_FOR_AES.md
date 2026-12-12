# AES — agents_environment_setup

> **Status:** Architecture settled, engineering spec locked. Ready to code.
> **Date:** 2026-09-26 · **Research baseline:** ACFS `7dd2bb3`

---

## North Star

> **`aes setup` — one command, taking a machine from "nothing" → "complete, verified AI coding environment". Exit 0 only when done.**

```
ONE COMMAND → ZERO MANUAL INSTALL → ALL TOOLS → ALL DEPS
           → CONFIGURE ENV → VERIFY EVERYTHING → READY
```

**Core identity:** AES knows *"what a complete AI coding machine needs, how to install it on
this OS, how to verify it, and what to do on a re-run."* The user types `aes setup`.

### Two frontends, one core

| | Agent / CI | Human |
|---|---|---|
| Runs | `aes setup --yes --non-interactive --json` | `aes` (TUI) |
| Same core | ✓ | ✓ |

The TUI holds no business logic — the same principle ACFS settled in
`MANIFEST_SCHEMA_VNEXT.md:112`: *"No UI surface should maintain a separate dependency graph."*

### Tier-0 bootstrap

```
curl → GitHub Release → AES binary → ~/.aes/bin/ → aes setup
```

Go and brew are **not** prerequisites for having AES. When provisioning tools, `github-release`
is the primary strategy: independent of any package manager, explicit checksum, no sudo.
`brew`/`apt` are fallbacks.

---

## Settled decisions

| # | Decision | Outcome |
|---|---|---|
| 1 | Positioning | **Agent Developer Environment Manager** |
| 2 | Catalog | 40–50 definitions, **10–15 integration-tested** |
| 3 | `env` | Minimal in MVP |
| 4 | `needs_sudo` | **Removed from `tool.yaml`** → property of the strategy |
| 5 | Shell | **Changed 2026-09-28**: `aes setup` links the rc. Always backed up, always a delimited block, never inlined content. The old opt-in only meant the run ended one step short of a working environment |
| 6 | Directory | **`~/.aes/`** — never touches `~/.agents/` |
| 7 | Platforms | macOS (arm64/x64) + Ubuntu (amd64/arm64) |
| 8 | Testing | unit · dry-run · **real sandbox** |
| 9 | Arbitrary shell | **No** — install goes only through a closed strategy set |
| 10 | `phase` | **Dropped** — use `tags` + `dependencies` |
| 11 | `aes plan` | **Out of scope** — resolution still runs internally |
| 12 | ACFS in CLI | **None** — AES does not know ACFS exists |
| 13 | Binary name | `aes` |

---

## Architecture

```
              aes setup  /  aes (TUI)
                       │
              ┌────────▼─────────┐
              │  Catalog + flags │
              └────────┬─────────┘
              ┌────────▼─────────┐
              │  Catalog         │  tool.yaml
              └────────┬─────────┘
              ┌────────▼─────────┐
              │  Resolver        │  deps DAG · platform · cycle detect
              └────────┬─────────┘
              ┌────────▼─────────┐
              │  Actions         │  resolved execution actions
              └────────┬─────────┘
    ┌──────────┬───────┼───────┬──────────┐
    ▼          ▼       ▼       ▼          ▼
  Github    Brew     Apt     Go      Npm/Cargo
  Release
    └──────────┴───────┼───────┴──────────┘
              ┌────────▼─────────┐
              │  Verify          │  ← ground truth
              └────────┬─────────┘
              ┌────────▼─────────┐
              │  State (cache)   │  ← NOT the ground truth
              └────────┬─────────┘
              ┌────────▼─────────┐
              │  ~/.aes/         │
              └──────────────────┘
```

Single execution path — nothing bypasses `tool.yaml`.

### Terminology

There is no `plan` anywhere in the codebase. The object between resolver and installer is named
**`Actions`**. Forbidden names: `InstallPlan` · `PlanCommand` · `PlanRenderer` · `PlanJSON` —
the feature was cut; do not let it regrow under another name.

`--dry-run` **stays**: it is a safety mechanism when running the pipeline, not a product surface.

---

## Invariants

| # | Invariant | Proved by |
|---|---|---|
| I1 | Every tool goes catalog→resolver→actions→installer | No `switch tool.Name`; all via strategy registry |
| I2 | Privilege is a property of the strategy | `tool.yaml` has no such field |
| I3 | No arbitrary shell | Validation rejects fields outside the schema |
| I4 | State written **after** verify passes | Install failure leaves state untouched |
| I5 | State is a cache, not truth | `doctor` detects drift |
| I6 | `--dry-run` does not mutate | No file changes after a dry run |
| I7 | Never touches `~/.agents/` | `~/.agents` unchanged after any command |
| I8 | Same input → same Actions | Run twice, compare bytes |
| I9 | Corrupt manifest ≠ "not installed" | Bad YAML errors out |
| I10 | Never auto-sudo | No `sudo` process spawned without prior output |
| I11 | Cycle → error, never hang | A→B→A reports a cycle |
| I12 | Unsupported platform → skip | A `darwin`-only tool on Linux is skipped |
| I13 | TUI ≡ CLI | Same input → same Actions |
| I14 | `sudo` never runs silently | Only after printing the command and confirming |
| I15 | The default set contains **only `tested: true`** | A tool marked `default: true` without `tested: true` fails the catalog test |

---

## Privilege model

The North Star says *zero manual install*; the security model says *never auto-sudo*. These
genuinely collide on Ubuntu.

**Decision: prompt explicitly — never run silently.**

The risk in `sudo` is not `sudo` itself; it is *who chose the command*. Silent `sudo` plus a
malicious `tool.yaml` means a bad actor gets your password. `sudo` that **prints the command
and asks** means you see exactly what is about to run before typing a password.

So the rule is: **never run silently — but never refuse outright.**

```
github-release         → no sudo → runs freely
brew / go / npm        → no sudo → runs freely
package + apt          → sudo
      ├─ interactive:    print command, confirm, then run
      └─ non-interactive: try `sudo -n` (CI NOPASSWD or cached credential)
                          → success: run
                          → failure: print command, stop, exit code 5
```

Three enforceable terms, each testable:

1. **`sudo` never runs unasked.** `exec.Command("sudo", …)` executes only after the command is
   printed and, when interactive, confirmed.
2. **`--non-interactive` uses `sudo -n`.** Never blocks on a password prompt. CI with `NOPASSWD`
   runs to completion; without it, AES reports rather than hangs.
3. **A required manual step gets exit code 5 and does not mark state done.** Agent-parseable,
   and it never pretends to have succeeded.

This preserves both halves: `aes setup` remains **one command that runs to completion** on a
machine with normal `sudo`, and it never escalates privilege on its own.

**Reducing how often sudo is needed:** the catalog prefers `github-release` for every tool with
an official release. `apt` is a fallback for system libraries and tools without releases.

---

## Repository layout

```
aes/
├── cmd/aes/main.go
├── internal/
│   ├── manifest/     # schema + validation
│   ├── catalog/      # load tool.yaml, index by name/category/tag
│   ├── resolver/     # deps DAG, platform filter, actions
│   ├── platform/     # OS / arch / package-manager detection
│   ├── installer/    # registry + strategies
│   ├── verifier/
│   ├── state/
│   ├── envgen/
│   └── cli/
├── tools/
├── install.sh        # tier-0 bootstrap
├── docs/
└── Makefile
```

---

## Stages

> Ordering note: **bootstrap runs first.** Without a working `bare machine → AES` path, every
> later stage is code on paper.

### Stage 0 — Bootstrap

**Files:**
- `install.sh` — tier 0: detect OS/arch → download binary from GitHub Release → verify sha256 →
  place at `~/.aes/bin/aes`
- `scripts/build.sh` — cross-compile `darwin/{arm64,amd64}` + `linux/{amd64,arm64}`
- `.github/workflows/release.yml` — build matrix, attach checksums

**Contract:**
- Does exactly five things: detect, download, verify, place, report. **Installs no tools** —
  that is `aes setup`'s job.
- The binary is fully self-contained: no Go, brew, or apt needed on the target machine
- Checksum is mandatory, from `checksums.txt` in the release

**Tests:**
- Asset exists + checksum matches → binary runs
- Checksum **mismatch** → abort, binary NOT placed
- No asset for this OS/arch → clear error, no junk download

**Done:** clean Ubuntu → `curl … | sh` → `aes --version` runs.

### Stage 1 — Manifest + Platform

**Files:**
- `internal/manifest/manifest.go` — `Tool`, `Install`, `Strategy`, `Verify`, `Validate()`
- `internal/manifest/manifest_test.go`
- `internal/platform/platform.go` — `Host{OS, Arch, Manager}`, `Current()`, `Supports(tool)`
- `internal/platform/detect_test.go`

**Contract:**
- `Validate()` rejects: missing name/description/install, unknown fields, the removed `run`
  field, `github-release` without sha256, self-referential deps
- `Platform.Supports(tool)` — a `darwin`-only tool returns false on Linux

**Tests:**
- Missing required field → error naming that exact field
- Unknown field (typo) → error, never silently ignored
- `github-release` without `sha256` → error
- `darwin`-only tool, `Supports` on Linux → false (table test)
- Tool with no `install` for the current platform → `Supports` false
- `runtime.GOOS`/`GOARCH` mapping correct — table test, never asserting the current host

**Done:** `go test ./internal/manifest/ ./internal/platform/` green.

### Stage 2 — Catalog + Resolver

**Files:**
- `internal/catalog/catalog.go` — load every `tool.yaml`, index by name/category/tag
- `internal/catalog/catalog_test.go`
- `internal/resolver/resolver.go` — `Resolve(c, req, host) ([]Action, error)`
- `internal/resolver/dag.go` — cycle detection + topological sort
- `internal/resolver/dag_test.go`

**Contract:**
- The resolver always runs: only/exclude → dependency closure → platform filter → actions
- **Dependencies beat selection**: `--only claude` still pulls its deps. Excluding a required
  dep errors, naming who needs it
- Actions are **deterministic**: sorted by name; identical input yields byte-identical output

**Tests:**
- A→B→A (cycle) → cycle error, **never hangs**
- Diamond A→B, A→C, B→D, C→D → D appears once
- `--only claude` where claude needs git → actions include git
- `--exclude node` while claude needs node → error "node required by claude"
- Same input twice → identical actions (byte compare)
- An empty selection → every `default: true` tool

**Done:** resolver returns correct order, cycles error instead of hanging, output deterministic.

### Stage 3 — Verifier

**Files:**
- `internal/verifier/verifier.go` — `Verify(t) Result`
- `internal/verifier/verifier_test.go`

**Contract:**
- `command` must resolve on PATH → OK
- `version.min` → parse semver; below minimum yields `StatusStale`, not an error
- Verify is the **ground truth** and never reads state

**Tests:**
- Command present / absent on PATH → OK / Missing
- Version below / at minimum → Stale / OK
- A `provides` binary missing even though `command` resolves → detected

**Done:** verify distinguishes OK / Missing / Stale.

### Stage 4 — Installer (github-release + package)

**Files:**
- `internal/installer/installer.go` — `Installer` interface + registry
- `internal/installer/github_release.go` — fetch asset by OS/arch, verify sha256, extract to `~/.aes/bin`
- `internal/installer/package.go` — brew / apt, apt under the privilege model
- `internal/installer/installer_test.go`

**Contract:**
- Registry maps `strategy → Installer`. No `switch tool.Name`.
- `github-release`: download → verify sha256 → **on failure stop, never extract a corrupt file**
  → `chmod +x`
- `package`+apt: privilege model — print, confirm (interactive) or `sudo -n`
  (non-interactive). **`sudo` never runs without printing first.**
- `package`+brew: runs directly, no privilege needed
- Every command has a timeout. Output captured, capped at 1 MB.

**Tests:**
- Wrong sha256 → abort, **no file created** in `~/.aes/bin`
- `package`+apt **interactive** without confirmation input → `sudo` does not run (I14)
- `package`+apt **non-interactive**, `sudo -n` fails → prints command, exit code 5, no hang
- `package`+brew → runs, no prompt
- Timeout → error mentioning "timed out", never hangs
- Unknown strategy → clear error

**Done:** a wrong sha256 never produces a binary; `sudo` never runs unprinted.

### Stage 5 — State + Environment

**Files:**
- `internal/state/state.go` — `~/.aes/state.json`, atomic write
- `internal/state/state_test.go`
- `internal/envgen/envgen.go` — `~/.aes/env.sh`, atomic
- `internal/envgen/envgen_test.go`

**Contract:**
- State written **after verify passes**. Failure leaves it untouched.
- Atomic: temp file + rename. A crash mid-write never leaves corrupt JSON.
- `env.sh` is deterministic (no timestamp in the body). Refuses to overwrite a file it did not generate.

**Tests:**
- Corrupt state → error, **not** treated as "nothing installed" (I9)
- Atomic save: no `.tmp` left behind after success
- Newer version on disk → error naming the version, does not discard data
- `env.sh` generated twice from the same input → byte-identical
- `env.sh` exists without an AES header → refuse to write

**Done:** state and env are atomic, deterministic, and corruption is never read as emptiness.

### Stage 6 — CLI + Setup

**Files:**
- `internal/cli/root.go` — command tree
- `internal/cli/setup.go` — `aes setup` orchestration
- `internal/cli/list.go` · `verify.go` · `doctor.go` · `env.go`
- `cmd/aes/main.go`

**Contract:**
- `setup` runs: detect → resolve the selection → verify current state → install what is
  missing → verify again → state → env → summary
- `--dry-run`: prints actions, **mutates nothing**
- `--yes` / `--non-interactive`: no prompts, fully deterministic
- `--json`: machine-parseable output
- `doctor`: detects drift (state says installed, binary is gone)
- `verify`/`doctor` scope: bare = the platform's default setup selection (what `aes setup`
  installs here); positional names / `--only` / `--exclude` / `--default` name a selection
  explicitly; `--all` audits the whole applicable catalog. Bare `doctor` additionally judges
  tools state tracks (drift needs a record to disagree with). A tool setup correctly does
  not install on this platform is out of scope, never "missing" — the bare gate must be
  passable by a perfect setup run

**Tests — the 10 MVP assertions:**
1. `list` shows status derived from verify
2. `setup --dry-run` prints actions, changes no file
3. Install runs the resolved strategy
4. Verify passes → state is written
5. Re-run is idempotent
6. Corrupt state → error
7. Corrupt manifest → error, nothing executes
8. Unsupported platform → skipped
9. Strategy needing privilege → prints first, `sudo` only after confirmation
10. 10–15 tools: real install + real verify

**Done:** all 10 assertions green on a real machine.

### Stage 7 — Real catalog

**Files:** `tools/<category>/<name>/tool.yaml` × 40–50

- 10–15 tools **verified**: real install, real verify, version compared → `tested: true`
- 25–35 tools: valid definitions, `tested: false` — **expansion pool, excluded from the
  default set**
- Every tool carries `tested: true|false`; `doctor` warns about untested ones

**Categories:** shell · search · terminal · git · runtime · ai · agent · infra · utility

**The default set contains only `tested: true`** (I15). Otherwise the North Star —
"complete, **verified** environment" — is a lie, and 25 tools that were never actually run are
exactly where it breaks on a user's first machine.

**Done:** `aes list` shows the catalog correctly; ≥10 tools verified; `aes setup` installs the
whole default set on a clean machine without error.

### Stage 8 — Sandbox testing (later)

- `aes test` — Ubuntu 24.04 container: real apt, real binaries, real verification
- macOS: host-safe mode plus an optional VM
- `--keep-sandbox` for debugging

### Stage 9 — TUI (later)

`aes` opens the TUI. Menu: `Setup` · `Tools` · `Doctor` · `Environment`

**Tools:** search and filter, tick to select several, Enter → the same resolver, the same
installer, the same verify. Selecting `rust` pulls in `cargo` automatically. This is
`aes setup --only rust` with a different selection UI.

**Three hard constraints on the TUI:**

| Forbidden | Why |
|---|---|
| Accepting free-form commands like `brew install xxx` | Breaks I1/I3; the YAML is data, do not reopen a shell |
| Any fast path that bypasses the resolver | TUI and CLI must produce **the same** Actions, or I13 breaks |
| Holding install business logic | Every decision belongs to the core |

The TUI only does this: **collect selection → call the core → display results.** Exactly like
`ssh` does not configure its own port forwarding underneath you.

> Agent: `aes setup` · Human: open `aes`, pick what you actually need. **Two frontends, one engine.**

### Stage 10 — Convenience distribution (later)

Bootstrap already shipped in Stage 0. What remains is an alternative, not the main path:
- Homebrew tap (`brew install aes`)
- `go install github.com/…/cmd/aes@latest`

Both are *convenience methods*. The canonical path remains `curl … | sh` → `aes setup`.

---

## CLI surface

**Core (2):**
```bash
aes setup      # --yes --non-interactive --dry-run --json --only --exclude --force --verbose
aes            # TUI
```

### Flag semantics

`--yes` and `--non-interactive` are **not** synonyms, and neither implies the other:

| | `--yes` | `--non-interactive` |
|---|---|---|
| Suppresses the privilege confirmation | **yes** | yes (via `sudo -n` instead) |
| Suppresses TTY detection / prompts | no | **yes** |
| Asserts a TTY exists | **yes** (errors if stdin is not a TTY) | no |
| Blocks waiting for input | never | never |
| Implies the other | no | no |

- `--yes` means "I am at a terminal, don't ask me." It **requires** a TTY. Piping
  `aes setup --yes` without one is a usage error (exit 2), not a silent downgrade — that
  combination is exactly how a CI job ends up waiting on a prompt that never gets answered.
- `--non-interactive` means "there is nobody to ask." Every confirmation is resolved
  automatically: `sudo -n` first; if that fails, the action is skipped, the command is printed,
  and the run finishes with exit code 5.
- Passing both is legal and means the second's semantics, since `--non-interactive` is the
  stronger statement. But it is pointless — `--non-interactive` alone is correct.
- `--dry-run` is orthogonal: it resolves and prints, then exits 0 without touching anything,
  regardless of the other flags.

**`--force` behavior.** `--force` is *not* "delete everything and reinstall". It permits
corrective action on a tool whose recorded state disagrees with reality:

| Situation | Without `--force` | With `--force` |
|---|---|---|
| `StatusMissing` (state absent, binary absent) | install | install |
| `StatusStale` (version below `min`) | install | install |
| **Drifted** (state says installed, verify says missing) | report, exit 6 | reinstall |
| **Checksum mismatch** on a prior install | report, exit 6 | reinstall after the fix |

`--force` never widens the resolved set. It changes what happens to an already-resolved action
whose reality conflicts with its state. A tool excluded by `--exclude` stays excluded.

### Tool-level commands

**Maintenance:** `install` · `uninstall` · `update` · `list` · `verify` · `doctor` · `env` ·
`test` · `search`

`uninstall` semantics are split, and the naming is deliberate — a command called `remove` that
only drops a state entry is a lie about what it did:

- `aes uninstall <tool>` — invokes the strategy's removal (`brew uninstall`, delete the binary
  from `~/.aes/bin`, `go install`-installed tools are reported not-removed with a reason)
- `aes forget <tool>` — drops the state entry only; the binary stays

MVP ships neither; `uninstall` arrives with Stage 10.

---

## Out of scope

Graphical TUIs outside the terminal · dotfile management · Docker/container management ·
secrets and tokens · IDEs and GUI apps · orchestration (beads, swarm, am) — those are
separate projects. **Do not let AES become ACFS 2.0.**

---

## Risks

| Risk | Mitigation |
|---|---|
| 40–50 unverified YAML files are unverified promises | `tested: true/false`; `doctor` warns |
| Catalog bloats, resolver gets tangled | Category is a field, not a directory |
| Ubuntu breaks and nobody notices for months | Stage 8 sandbox container; CI matrix |
| GitHub Release URL breaks when an upstream renames an asset | Per-OS/arch assets + pinned version |
| Resolved actions look right but the real environment differs | `--dry-run` + `doctor` drift detection + sandbox |
| AES accidentally becomes ACFS 2.0 | Invariant I1: nothing bypasses the manifest |

---

# Engineering Specification

No new features here — this is the contract layer underneath the architecture above, locking
the decisions a coding agent would otherwise have to invent.

## Go core types

```go
// internal/platform/platform.go
type Host struct {
    OS      string // "darwin" | "linux"
    Arch    string // "arm64" | "amd64"
    Manager string // "brew" | "apt" | ""
    Prefix  string // homebrew prefix, "" if absent
}
func Current() (*Host, error)
func (h *Host) Key() string            // maps to the install: key — "darwin" | "linux"
func (h *Host) Supports(t *manifest.Tool) bool
func (h *Host) Has(bin string) bool
```

### Arch vocabulary

Three different vocabularies collide here. They must never be confused:

| Layer | Vocabulary | Source |
|---|---|---|
| `install:` map key | `darwin` · `linux` | `runtime.GOOS` |
| `Host.Arch` | `arm64` · `amd64` | `runtime.GOARCH` (Go naming) |
| `uname -m` | `arm64` · `x86_64` | system `uname` |

**AES uses Go naming (`amd64`) everywhere.** The `uname -m` form appears only when shelling
out. `Host.Arch` is `runtime.GOARCH` verbatim, so no translation layer exists inside AES:

```go
// x86_64 → amd64, aarch64 → arm64
func unameArchToGo(m string) string
```

Consequences that MUST hold:

- `tool.yaml` `asset:` and `sha256:` keys are **Go arch** (`arm64`/`amd64`), never `x86_64`
- Release assets are named with Go arch: `aes-1.0.0-linux-amd64.tar.gz`
- `install.sh` translates `uname -m` → Go arch **once**, before downloading
- A `tool.yaml` written with `x86_64` as an asset key fails validation with an error naming
  the offending key and the valid set — silent fallback is forbidden

```go
// internal/manifest/manifest.go
type Tool struct {
    Name         string            `yaml:"name"`
    Description  string            `yaml:"description"`
    Category     string            `yaml:"category"`
    Default      bool              `yaml:"default"`
    Tested       bool              `yaml:"tested"`
    Tags         []string          `yaml:"tags"`
    Provides     []Provide         `yaml:"provides"`
    Dependencies []string          `yaml:"dependencies"`
    Verify       *Verify           `yaml:"verify"`
    Install      map[string]Target `yaml:"install"` // keyed by GOOS
}

// A provides entry is a bare binary name (presence-only) or a mapping
// carrying the companion's own version probe.
type Provide struct {
    Name    string        `yaml:"name"`
    Version *VersionCheck `yaml:"version"` // nil = presence-only companion
}

type Target struct {
    Strategy   string            `yaml:"strategy"`   // github-release|package|go|npm|cargo
    Manager    string            `yaml:"manager"`    // brew|apt — only for strategy=package
    Package    string            `yaml:"package"`
    Repository string            `yaml:"repository"` // only for github-release
    Asset      map[string]string `yaml:"asset"`      // Go arch → asset filename
    SHA256     map[string]string `yaml:"sha256"`     // Go arch → checksum, REQUIRED for github-release
    GoPackage  string            `yaml:"go_package"`
    NPMPackage string            `yaml:"npm_package"`
    CargoName  string            `yaml:"cargo_name"`
    Links      map[string]string `yaml:"links"`      // binary name → absolute path; symlinked into $AES_HOME/bin
}

type Verify struct {
    Command string        `yaml:"command"`
    Version *VersionCheck `yaml:"version"`
}
type VersionCheck struct {
    Command string `yaml:"command"`
    Min     string `yaml:"min"`
}
```

**`verify: null` is valid** — it means "presence is checked, version is not". A tool with
`verify: null` and a non-empty `provides` verifies as: the command resolves on PATH → OK;
otherwise Missing. `verify: null` with an empty `provides` is a validation error (nothing would
be checked). `verify.version` without `verify.command` is a validation error.

**Companion probes.** Every `provides` entry other than `verify.command` is a companion — a
binary the primary may shell out to at runtime. An entry may declare its own `version` probe
(`- name: cargo` + `version: {command: cargo --version, min: "1.20"}`); a companion with a
declared probe is verified by running it under the same rules as the primary probe (floor,
unknown on an unreadable version, the PATH-shadowing walk and its hard boundaries), and the
tool's verdict aggregates it: a companion that does not run is not a working tool. An entry
with no probe stays presence-only, and the result says so (`presence_only`) rather than
implying a check that never ran. Validation: entry names are bare command names declared
once; a probe's command must start with the companion's name (the verifier selects the binary
under test by PATH order, so a probe naming another binary would report on a stranger); floors
follow the `verify.version` rules; an entry naming `verify.command` may not redeclare its
probe. A probe is only declared when the binary has a version command that prints a version
and exits 0 — measured against the real binary, never assumed.

Validation uses `yaml.Decoder.KnownFields(true)` so a typo fails loudly instead of being
silently dropped.

### Per-strategy validation rules

Each strategy has a required-field set. Violations fail validation with the field named, and
fields belonging to *other* strategies are rejected as unknown:

| Strategy | Required | Rejected if present |
|---|---|---|
| `github-release` | `repository`, `asset`, `sha256` | `manager`, `package`, `go_package`, `npm_package`, `cargo_name` |
| `package` + `brew` | `manager: brew`, `package` | `repository`, `asset`, `sha256`, `*_package` |
| `package` + `apt` | `manager: apt`, `package` | same as brew |

`links:` is not a strategy and is orthogonal to the matrix: it may be set on any
target, because the problem it solves — the install succeeded but left nothing
the verifier can resolve — is independent of how the bytes arrived. Keys are
command names (they become filenames in `$AES_HOME/bin`); values are absolute
paths, which is the opposite of `config:`/`settings:` on purpose: those write
files AES owns, while a link's target is a file some other installer placed
(the macOS `hex` cask's `/Applications/Hex.app/Contents/MacOS/hex`, where a copy
is impossible because the binary is killed outside its bundle). The links are
created after the strategy runs and **before** the post-install verify, or a
working install would be reported missing; they are removed on uninstall, and
only if they still point where the manifest said.
| `package` | `manager`, `package` | `manager` other than brew/apt |
| `go` | `go_package` | `manager`, `package`, `repository`, `asset`, `sha256` |
| `npm` | `npm_package` | same as `go` |
| `cargo` | `cargo_name` | same as `go` |

Two cross-cutting rules:

- `asset` keys and `sha256` keys must cover exactly the same arch set, and every key must be a
  valid Go arch. A missing `sha256[amd64]` on a tool that has `asset[amd64]` is an error.
- Unknown `strategy` value → validation error listing the valid set. Never default to
  `github-release`; a typo must not silently change where code is downloaded from.

```go
// internal/resolver/resolver.go
type Operation string
const (
    OpInstall Operation = "install"
    OpUpgrade Operation = "upgrade"
)

type Action struct {
    Tool              string
    Strategy          string
    Operation         Operation
    Host              *platform.Host
    RequiresPrivilege bool
    Reason            string // "default" | "dependency:git" | "only:claude"
}

type Request struct {
    Only    []string
    Exclude []string
}

func Resolve(c *catalog.Catalog, req Request, h *platform.Host) ([]Action, error)
```

**`Action` is a resolved snapshot, not an execution context.** It is a pure value describing
what *should* happen on one specific host. Two consequences, both deliberate:

- `Host` is a **pointer**, shared across all actions in one resolution. Embedding a value would
  copy the struct per action and make the serialized form noisy for no gain.
- The installer **does not** re-resolve the host. It consumes the `Host` already on the action.
  If execution-time state differs from resolution-time state, that is drift — and drift is
  `doctor`'s job, not the installer's. This keeps `Resolve` pure and therefore testable without
  touching the filesystem.

`Action` carries no `[]string` slices, so it serializes to JSON deterministically. `Reason` is
a plain string, not an enum, because it is diagnostic text for `doctor` — never parsed.

**Action rules:**

- **Identity** is `Tool` + `Strategy` + `Operation`. A diamond dependency yields one action.
- **Ordering** is topological (deps first), ties broken by tool name — so identical input
  yields byte-identical output.
- **Deduplication** happens before ordering, keyed on identity.
- **Reason** records why a tool is present, so `doctor` can explain it.
- `RequiresPrivilege` is derived from `(Strategy, Manager)` — never read from YAML.

| Strategy | Manager | RequiresPrivilege |
|---|---|---|
| `github-release` | — | false |
| `package` | `brew` | false |
| `package` | `apt` | **true** |
| `go` / `npm` / `cargo` | — | false |

```go
// internal/verifier/verifier.go
type Status string
const (
    StatusOK      Status = "ok"
    StatusMissing Status = "missing"
    StatusStale   Status = "stale"
    StatusUnknown Status = "unknown"   // added — see "Undeterminable versions" below
)

type Result struct {
    Tool    string
    Status  Status
    Version string // raw, when detected
    Path    string // resolved binary path — the one the verdict came from
    ProbeFailed bool   // a version command (primary or companion) ran and exited non-zero
    ProbeError  string // why the primary probe produced no version, verbatim
    ShadowedBy  string // same-named binary earlier on PATH that does not answer the probe
    ShadowedProbeError string // why the shadowing binary's probe failed
    UnreadCandidates []string // candidates the walk budget never reached — shadow undetermined
    Companions []CompanionResult // per-binary verdicts for provides entries other than the primary
}

type CompanionResult struct {
    Name    string
    Status  Status
    Version string
    Path    string
    PresenceOnly bool // no probe declared; Status rests on existence alone
    ProbeFailed bool
    ProbeError  string
    ShadowedBy  string
    ShadowedProbeError string
    UnreadCandidates []string
}

func Verify(t *manifest.Tool) Result
```

`Verify` returns no error for a normal outcome — a missing tool is `StatusMissing`. An error
means "could not determine", which is a different thing.

### Version extraction

Every tool prints its version differently. One parser handles all of them, and it is
deliberately lenient about format while being strict about *not inventing* a version:

| Real output | Extracted |
|---|---|
| `ripgrep 14.1.1` | `14.1.1` |
| `fzf 0.54.0 (brew)` | `0.54.0` |
| `git version 2.44.0` | `2.44.0` |
| `go version go1.24.0 darwin/arm64` | `1.24.0` |
| `jq-1.7.1` | `1.7.1` |
| `claude 1.0.283 (Claude Code)` | `1.0.283` |
| `tmux 3.4` | `3.4` |
| `zoxide 0.9.4` | `0.9.4` |

Algorithm:

1. Take the first line of output, trimmed
2. Match the first `\d+(\.\d+)*` run in the line, with an optional leading `v` stripped
3. Compare as dotted integers, not semver: missing components are zero
   (`14.1` == `14.1.0`), so `min: "14.0"` matches `14.1.1`

**No digits → no version.** Return `Version: ""`. Never guess, never fall back to a
fabricated number. The status depends on whether a minimum was actually claimed:

| Declared `min`? | Version readable? | Status |
|---|---|---|
| no | — | `StatusOK` — presence was the only claim, and it held |
| yes | no | **`StatusUnknown`** — the minimum was never checked |
| yes | yes, `>= min` | `StatusOK` |
| yes | yes, `< min` | `StatusStale` |

### Undeterminable versions

The `min` column is load-bearing. `StatusOK` asserts a tool is "present, and at or above any
declared minimum" — so a declared minimum that was never read cannot be reported as `OK`,
because that status would claim a check that never happened. Nor can it be `Stale`: that
asserts the tool is too old, which is exactly the thing nobody knows, and it would make
`aes setup` reinstall a working tool on every run, forever.

Neither alternative is a nuance, so the anomaly gets its own status. This is the one place
`Verify` needs a fourth value, and it is worth stating why it is in the type rather than
left for `doctor` to infer from an empty `Version`: that inference only works while nothing
ever populates the field, so it is a signal with a silent expiry date.

Policy splits at the caller, which is the point — the decision lives in one place instead of
being smeared across the verify path:

- `aes setup` treats `StatusUnknown` as a **warning, not a failure**, so the North Star
  ("one command runs to completion") survives a tool with a flaky version command.
- `aes doctor` reports it as an **anomaly**: *declared min 2.0.0, version could not be read.*

**Unparseable `min`** is a validation error, not a runtime surprise: `min` must be `\d+(\.\d+)*`
with an optional `v` prefix. A malformed `min` fails catalog load.

Comparison direction: `StatusStale` when extracted `< min`, `StatusOK` when `>= min`. A tool
**newer** than the minimum is fine — AES never downgrades.

### Name collisions on PATH

Resolution order is where a machine can lie to the verifier. An unrelated binary that shares
a tool's name and sits earlier on `PATH` wins the name, and its version probe fails — measured
2026-12-11 with platform CLIs at `/opt/hatch/bin/vercel` and `/opt/hatch/bin/tailscale`, both
exiting 2 on the probe. A verifier that stops at the first resolution reports the impostor's
failure as the tool's verdict (`unknown`, probe failed), so setup's post-install verify rolls
back a correct install on every run and the tool can never converge. This bites hardest for
strategies whose binaries land outside `$AES_HOME/bin` — apt puts tailscale in `/usr/bin`,
which PATH order can place after the impostor, and no destination directory exists to prepend.

`Verify` therefore enumerates every same-named candidate in resolution order (`$AES_HOME/bin`
first, then PATH). When the resolved binary is a **host** binary whose probe ran and exited
non-zero, the verdict is taken from the first later candidate that answers the probe with a
version; the impostor is named in `ShadowedBy` with its probe error, and `Path`/`Version`
describe the binary that answered. Setup converges on that verdict; `doctor` reports the
shadow as a warning naming both binaries and the remedy (remove the shadowing binary, or move
its directory after the real one on PATH), because a shell that has not sourced `env.sh` still
runs the impostor.

The walk is deliberately narrow. It starts only on a probe that ran and exited non-zero from a
binary outside `$AES_HOME/bin`:

- an AES-installed binary whose probe fails is AES's own claim failing — never rescued by a
  host copy, or state would record a success AES never produced;
- a timeout is a slow binary, not an impostor;
- a runtime refusal means the binary is the tool and the interpreter is too old;
- a probe that exits 0 without printing a version means the probe or manifest is wrong, and
  walking past it would mask the defect that shape exists to expose.

A candidate rescues only by answering (exit 0 with a parseable version). When no candidate
answers, the original verdict stands and `ShadowedBy` stays empty: shadowing is a claim about a
second binary, and it is made only when that binary was actually read.

The walk applies per binary, companions included: a companion with a declared probe gets the
same walk under the same boundaries, and its impostor is named on the companion's result
(`companions[].shadowed_by` in JSON), because a primary that shells out to a shadowed helper
fails at runtime while a presence check reports health. The tool's `Status` aggregates its
binaries — missing outranks unknown outranks stale — and a companion's probe failure sets
`ProbeFailed`, so setup's rollback and no-retry decisions see it.

All walks in one `Verify` share one time budget of a single probe timeout. A candidate
receives whatever time remains; when the budget runs out, the walk stops and the candidates it
never probed are reported (`unread_candidates`) rather than silently dropped — "none
answered" must not be claimed for binaries nobody read, and a PATH carrying N hanging
same-named binaries must not add N timeouts to one verify. `doctor` reports an exhausted
budget as an undetermined-shadow warning naming the unread candidates.

```go
// internal/state/state.go
const Version = 1

type File struct {
    Version   int                  `json:"version"`
    Installed map[string]Installed `json:"installed"`
}
type Installed struct {
    Strategy    string `json:"strategy"`
    Privileged  bool   `json:"requires_privilege"`
    Version     string `json:"version,omitempty"`
    InstalledAt string `json:"installed_at"`
}
```

## Errors and exit codes

```go
var (
    ErrCycle          = errors.New("dependency cycle")
    ErrNeedsPrivilege = errors.New("requires elevated privileges")
    ErrChecksum       = errors.New("sha256 mismatch")
    ErrUnsupportedOS  = errors.New("unsupported platform")
    ErrNotGenerated   = errors.New("file not generated by aes")
)

type PrivilegeError struct {
    Command        string
    NonInteractive bool
}
func (e *PrivilegeError) Error() string { return e.Command }
func (e *PrivilegeError) Unwrap() error { return ErrNeedsPrivilege }
```

| Exit code | Meaning | Agent should |
|---|---|---|
| 0 | All resolved actions verified | continue |
| 1 | Generic failure | inspect stderr |
| 2 | Invalid usage / bad flags | fix invocation |
| 3 | Catalog or manifest invalid | fix the definition |
| 4 | Unsupported platform | do not retry |
| 5 | **Needs a manual privileged step** | run the printed command, then re-run |
| 6 | Verification failed after install | inspect the tool |

Code 5 exists so an agent can distinguish "you must do something" from "it broke".

## State transitions

```
                 ┌──────────┐
   absent  ──────│          │
                 │ Resolve  │
                 └────┬─────┘
                      │  unsupported platform
                      ▼
                 ┌──────────┐
                 │ Skipped  │  no state written
                 └──────────┘
                      │ install
                      ▼
                 ┌──────────┐
                 │Verifying │
                 └────┬─────┘
          fail      │      │  pass
        ┌───────────┘      └───────────┐
        ▼                              ▼
   ┌─────────┐                   ┌──────────┐
   │ Failed  │                   │ Installed│  ← state written HERE
   │(no write)│                   └──────────┘
   └─────────┘                          │ binary removed
                                        ▼
                                  ┌──────────┐
                                  │ Drifted  │  state stale, verify says missing
                                  └──────────┘
```

Three rules:

1. **State is written only on verify pass.** Failure never writes.
2. **State is a cache.** `Verify` is ground truth; `doctor` compares the two and reports drift.
3. **A corrupt state file is an error, never an empty state.** Treating corruption as "nothing
   installed" causes a reinstall storm.

## What is installed by default

```yaml
# tools/<category>/<name>/tool.yaml
name: ripgrep
description: Fast recursive grep
category: search
default: true       # installed when no tool is named
tested: true        # verified end to end (I15 — a default tool must be tested)
tested_on:
  - linux/arm64
  - linux/amd64
```

A run with no `--only` resolves to every tool marked `default: true`. The
catalog test asserts that every one of them is also `tested: true`, so the
default set can never contain a tool nobody has proven (I15).

## `env.sh` contract

```bash
# Generated by aes — DO NOT EDIT BY HAND
# Regenerate with: aes env --write

export AES_HOME="$HOME/.aes"
case ":$PATH:" in
  *":$AES_HOME/bin:"*) ;;
  *) export PATH="$AES_HOME/bin:$PATH" ;;
esac
```

- Idempotent — sourcing twice is harmless
- No timestamp in the body, so identical input yields byte-identical output
- The header is the ownership marker: `envgen` refuses to write a file lacking it
- Shell integration: for each of zoxide, starship, fzf, direnv, atuin that is in the
  installed set, `env.sh` evaluates the tool's init script for the sourcing shell
  (bash and zsh spellings, picked at runtime via `ZSH_VERSION`/`BASH_VERSION`).
  A binary on PATH alone gives no `z` command, no prompt, no Ctrl-R history — wiring
  is part of "installed" for these tools. The block is interactive-only
  (`case $-`), each line guarded by `command -v` so a removed binary cannot break
  shell startup, and wired once per shell (`__AES_SHELL_INTEGRATION`) so re-sourcing
  never stacks duplicate prompt hooks. Order is fixed with atuin last: atuin and fzf
  both bind Ctrl-R and the last binding wins; atuin is the history tool, fzf keeps
  Ctrl-T/Alt-C. Tools not in the installed set are not wired. Fish is not linked
  (unsupported shell), so there is no fish spelling.
- **Never** writes `~/.zshrc` directly. `--link-shell` (and setup's link step) appends
  a delimited block after taking a backup, to **both** supported shells' startup
  files — login shell first, then the other shell's interactive + login rc. The
  catalog installs zsh and bash, so whichever shell the user opens after setup must
  find the environment; linking only the account shell left the other shell empty
  after a successful setup (measured, retest round 4). An unsupported non-empty
  `SHELL` (fish) still refuses rather than guessing:

```bash
# >>> aes env >>>
[ -f "$HOME/.aes/env.sh" ] && source "$HOME/.aes/env.sh"
# <<< aes env <<<
```

## GitHub Release contract

Asset naming is fixed so `install.sh` resolves without a manifest lookup:

```
aes-<version>-<goos>-<goarch>.tar.gz
checksums.txt                       # sha256sum format, covers every asset
```

`install.sh`: detect OS/arch → fetch asset → fetch `checksums.txt` → verify → extract to
`~/.aes/bin/aes` → run `aes --version`. Any mismatch aborts before extraction.

## Catalog source contract

The catalog has three possible origins, resolved once per invocation:

| Source | Selected by | Content |
|---|---|---|
| `remote@<tag>` | default (`--remote`) | `catalog.tar.gz` from the latest release, sha256-verified against that release's `checksums.txt`, cached per tag under `~/.aes/catalog/` |
| `checkout` | running inside the source tree | `tools/` of the working checkout — the `go.mod` module path must be aes's own (`github.com/quangdang46/agents_environment_setup`) and `tools/` must be populated; any other Go project that happens to carry a `tools/` directory is not a checkout and must not hijack the catalog |
| `embedded@<version>` | `--fixed`, `AES_CATALOG_SOURCE=embedded`, or every fallback | the catalog compiled into the binary, materialised under `~/.aes/share/<version>/tools` |

Fallback order on any remote failure (network, missing asset, checksum
mismatch): newest cached tag → embedded. A fetched catalog (remote or
cache) that fails to *load* — a release newer than this binary's schema,
a cache corrupted on disk — falls back to embedded the same way; one bad
release must not take down every command. A checkout or override catalog
that fails to load stays a hard error (exit 3): those are the developer's
own manifests, and substituting the embedded catalog would hide the error
being edited against. A fallback is never silent: the note goes to
stderr and the source is carried into `--json` output as `catalog` /
`catalog_source`, with the reason as `catalog_note`.

`--dry-run` resolves the catalog but never persists a fetched one (I6); the
bytes still go through checksum verification. The sandbox and the bootstrap
test pin `AES_CATALOG_SOURCE=embedded` so they exercise the catalog compiled
into the binary under test, not whatever the latest release carries.

I6 covers the probes' side effects, not just aes's own writes: a version
probe is an ordinary command, and ordinary commands create cache and state
directories under HOME on mere invocation (`vault version` creates
`~/.cache/snowflake`; measured 2026-12-11, retest round 3 D-1). A dry run
therefore probes with HOME — and every XDG base directory — pointed at a
private scratch directory (`MkdirTemp`, 0700, unpredictable name) that is
removed when the verify returns. The scratch keeps the probe-environment
security property intact: HOME is always set and names a directory no
other local user can write to, so no manifest needs a world-writable
fallback. Non-dry-run probes keep the user's real HOME.

`catalog.tar.gz` deliberately does not match the `aes-*.tar.gz` asset
pattern: `install.sh` discovers the binary version by matching asset names,
and a catalog asset in that namespace would parse as a platform build.

## TUI interaction contract

| Key | Action |
|---|---|
| `↑` / `↓` | navigate |
| `space` | toggle selection |
| `/` | search/filter |
| `enter` | install selection |
| `esc` | back / clear search |
| `q` | quit |

The Tools screen passes a `Request` to `Resolve` — byte-identical to
`aes setup --only <selection>`. No TUI-side resolver, no free-form command entry.

## Integration test fixtures

Two distinct layers. Layer 1 runs on every `go test`; Layer 2 only in the sandbox, because it
mutates the machine.

### Layer 1 — Verify fixtures (no mutation, runs everywhere)

Tools already present on the dev machine. Install is skipped; **verify is the assertion**:

| Tool | Binary | Asserted |
|---|---|---|
| ripgrep | `rg` | `StatusOK` + version `14.x` extracted |
| git | `git` | `StatusOK` + version `2.x` extracted |
| fzf | `fzf` | `StatusOK` + version parse |
| jq | `jq` | `StatusOK` + version parse |
| tmux | `tmux` | `StatusOK` + version parse |
| zoxide | `zoxide` | `StatusOK` + version parse |
| gh | `gh` | `StatusOK` + version parse |
| claude | `claude` | `StatusOK` + version parse |

A tool marked `tested: true` that fails this fixture must be flipped to `tested: false`.
The test runs against a `GOOS`-derived expectation, never the host's actual identity, so it
does not become a false test on a different developer machine.

### Layer 2 — Install fixtures (mutates, sandbox only)

Layer 1 proves *detection*. It does **not** prove the install path — a manifest can verify a
tool perfectly and still install the wrong thing, or nothing. Only a real install proves that.

Run in the Stage 8 sandbox, per tool:

1. Start from a machine where the tool is **absent**
2. `aes setup --only <tool> --yes` → must exit 0
3. The binary must exist and `Verify` must now return `StatusOK`
4. `state.json` must contain an entry
5. Re-run `aes setup --only <tool> --yes` → idempotent, no reinstall
6. Delete the binary, run `aes doctor` → drift detected
7. Re-run `aes setup --only <tool> --force` → reinstalls

Steps 5–7 are the ones that catch real bugs: a non-idempotent installer, a state writer that
records something the installer never did, and a `doctor` that cannot see drift.

A tool may only be marked `tested: true` once **both** layers pass. Layer 1 alone is not
sufficient, and the catalog's `tested` flag means both.

---

# Implementation decisions

Decisions the architecture above did not settle, taken while building. Each is recorded here so
the next agent inherits the reasoning rather than re-deriving it or relitigating it.

## Ecosystem coordinates must be pinned

`go_package`, `npm_package`, `cargo_name` and `uv_package` must pin an explicit version —
`example.com/tool@v1.2.3`, never a bare `example.com/tool`.

An unpinned ecosystem coordinate is not a smaller manifest; it is a manifest whose *meaning
changes under the user with no record*. `go install example.com/tool@latest` resolves to a
different commit tomorrow, and `state.json` records a version string that no longer describes
what is installed. The whole point of `github-release` is an explicit checksum; an unpinned
ecosystem coordinate is the same class of problem wearing a friendlier syntax, so it is
rejected at validation with the offending coordinate named.

## `uv` is a sixth install strategy

`github-release · package · go · npm · cargo · uv`. Python tooling increasingly ships as
standalone binaries but a large tail still distributes through PyPI, and `uv tool install`
gives that tail a no-sudo, checksummed path where `pip` would not. It behaves like the other
ecosystem strategies: it needs a coordinate, it needs no privilege, and it writes to its own
prefix (`~/.local/bin`).

## `installer.Action` is a distinct type, not an alias for `resolver.Action`

The installer defines its own `Action`. Aliasing `type Action = resolver.Action` would couple
the execution layer to the resolution layer for no benefit and make the "resolved snapshot vs
execution input" boundary invisible in the type system — the exact confusion the `Action`
doc comment exists to prevent. Both types are small and each says something true about its own
layer; the conversion happens once, where the CLI calls `Resolve` and then executes.

## `PackageInstaller` holds two runners, and only one of them can sudo

`unprivileged()` and `runPrivileged()` are separate function fields, and the privileged one is
only ever assigned after `Authorize` has agreed. The split makes the escalation boundary a
struct field rather than a runtime `if`, so a reader can see that the privileged path is
optional and injectable — and a test can substitute either without spawning a process.

### One privileged-run path

`internal/exec.Run` refuses any command containing `sudo` and does not execute it (I10). Because
of that, the authorized privileged path cannot route through it, and the mechanism — timeout,
1 MiB output cap, shell invocation, `Result` assembly — would otherwise be written twice.

**Decision: the mechanism lives in `internal/exec`, behind one explicitly named entry point.**
`Run` keeps its refusal and remains the default for everything else. A separate
`RunAuthorized` carries an explicit authorization value, so the capability is greppable, sits
in the same file as the refusal it bypasses, and there is exactly one place in the codebase that
constructs a privileged command.

The escalation *decision* stays in the installer: printing the command, confirming, or trying
`sudo -n` non-interactively. Consolidating the mechanism does not move the decision — the
package that says "I never escalate silently" and the function that escalates deliberately live
together, which is what makes the invariant auditable by reading one file.

---

## The catalog range was a floor, not a quota

The Stage 7 brief asks for 40–50 tool definitions. The catalog ships 75.

The range reads as a floor for coverage — "have you actually looked at the
ecosystem" — rather than a ceiling, and every entry added beyond it is a real
tool whose install coordinate resolves against the registry that proves
ownership. Padding to hit a number would be worse than exceeding it: the six
tools that could not be verified early on were left out rather than guessed at.

Stating it here so the next reader does not read 75 as drift and "correct" it
downward. If the catalog ever needs trimming, that is a deliberate decision
with a reason, not an accident of arithmetic.

## "The binary does not run" is a fourth condition, and it is not a status

`StatusUnknown` means "the declared minimum was never checked", and the table
above gives it two causes: a version command that ran and printed something
unparseable, and a version command that ran and exited non-zero. `aes setup`
treats both as a warning, which is right — the North Star survives a tool with
a flaky version command.

Rollback needs them to be different, and the difference is not a new status.
`verifier.Result.ProbeFailed` is set when the version command ran and exited
non-zero, and a timeout never sets it. A slow binary is not a broken one, and
reverting a working install over a slow probe is how a repair becomes damage —
the spec's own rule for `StatusUnknown`, "do not resolve an anomaly into a
verdict the machine does not support", applies to rollback with more force than
it does to setup, where the worst case is a warning.

So the decision is: **a tool is rolled back only when the probe demonstrably
failed, and `StatusStale` never rolls back.** A stale install is wrong, but the
binary runs, and restoring an older build over a user's upgrade is the
direction that quietly reverts work.

Decided here because it is a second reader of the same four statuses, and a
decision that lives only in a commit message is one the next agent relitigates.

## A forced apt repair puts the file back before dpkg is allowed to touch it

`--force` promises to repair a drifted tool: state says installed, the verifier says the binary
is missing, so the repair reinstalls it. For apt that promise has a hole in it, and the hole is
in dpkg's ordering rather than in the command.

Measured 2026-10-22 in a fresh `ubuntu:24.04`:

```
rm -f /usr/bin/git-lfs
apt-get install -y --reinstall git-lfs
dpkg: warning: old git-lfs package pre-removal script subprocess returned error exit status 1
dpkg: trying script from the new package instead ...
dpkg: error processing archive .../git-lfs_3.4.1-1ubuntu0.4_amd64.deb (--unpack):
 new git-lfs package pre-removal script subprocess returned error exit status 1
E: Sub-process /usr/bin/dpkg returned an error code (1)
```

dpkg runs a package's maintainer scripts **before** it unpacks the new files. `git-lfs`'s
pre-removal script is `git lfs uninstall --skip-repo --system`, which needs the very binary the
reinstall is restoring. So the binary has to be on disk *before dpkg starts*, and `--reinstall`
cannot arrange that on its own: the unpack aborts and the file is never put back.

**The decision: a forced apt repair restores the missing file from the package's own archive
first, and then lets dpkg do the reinstall as usual.**

```
apt-get download git-lfs
dpkg-deb --fsys-tarfile git-lfs_*.deb | tar -C / --skip-old-files -xf -
apt-get install -y --reinstall git-lfs
-> Unpacking git-lfs (3.4.1-1ubuntu0.4) over (3.4.1-1ubuntu0.4)
-> Setting up git-lfs (3.4.1-1ubuntu0.4)
```

Three properties of that restore are deliberate.

**It restores the files that are MISSING and nothing else.** `--skip-old-files` is what does it.
dpkg's own reinstall re-extracts a package's files but leaves a conffile the administrator edited
alone, and a repair that reverted `/etc/bash.bashrc` would be damage, not repair. Measured conffiles
among this catalog's apt packages: `git` owns `/etc/bash_completion.d/git-prompt`, and `bash` owns
`/etc/bash.bashrc` plus three files under `/etc/skel`.

**It restores the package that owns the binary, not the package the manifest names.** The file that
went missing is the tool's binary, and dpkg says which package owns it — the same answer that makes
`--reinstall` necessary in the first place. The manifest's package did not lose anything, and
restoring files that were never lost is how a repair touches a machine it had no business touching.
For `postgres18` that is the difference between writing back the client's files and writing over
`/etc/postgresql/18/main`.

**The archive has to be fetched rather than found**: apt removes it when the transaction ends, and
the failed transaction ends with `/var/cache/apt/archives` empty. The fetch is unprivileged and
happens before the privilege decision; the restore is part of the privileged command, so the user
approves **one** repair in **one** command rather than being asked to approve the same repair twice.

When the archive cannot be fetched, the plain reinstall runs — that is what every other package
tool needs, and the failure that matters is then reported by the reinstall with dpkg's own
explanation.

**The alternative was rejected: changing the Layer 2 harness's drift step.** The obvious cheaper
fix is to make the harness drift a package tool with `apt-get remove --purge <pkg>` instead of
deleting the binary, since the product already repairs that. That is wrong on two counts. The spec
prescribes the harness's current sequence — "6. Delete the binary, run `aes doctor` → drift
detected; 7. Re-run `aes setup --only <tool> --force` → reinstalls" — and a test changed until it
passes is not a proof. And `--reinstall` only matters when dpkg still believes the package is
installed, so the harness's delete-the-binary step is the only thing that exercises it at all,
along with the owner-package rule that makes a forced repair restore the file the manifest's
package does not own.

## The "proven on another platform" skip is not a dead end, and the proof run has to opt past it

`tested: true` carries a `tested_on` list of the GOOS/GOARCH pairs the tool
was proven on, and the resolver **skips** a tool that is proven somewhere but
not here. On a macOS that skip is total: every tool in the catalog is proven
on linux, so `aes setup` resolves to nothing and exits 1.

The question that produced this rule was "is a `tested: true` flag allowed to
be set from evidence the host asking cannot obtain?", and the answer is that
the question is better posed the other way round: **the host CAN obtain the
evidence, and the rule must not stop the run whose job is to gather it.**

The mechanism is `AllowUnproven`, and it already existed for the container
sweep: a proof run has to be willing to install a tool that is unproven here,
because a tool that can only be installed where it is already proven can never
be proven anywhere new. The host Layer 2 run did not have it, and the
consequence was a test that could not pass on the platform it existed to
prove:

    zellij: FAILED
      [FAIL] install  exit=1 | aes: nothing to install: no tool in this
      selection can be installed on darwin/arm64; proven only on
      linux/amd64, not on this host: zellij

The product's own refusal was the test's failure message. With `AllowUnproven`
the same run installs the tool, verifies it, and proves the darwin coordinate
— measured 2026-10-22 for `br`, `bvr`, `discord-cli` and `hashline`, and
`aes setup --dry-run` on that macOS went from resolving to no tools at all to
resolving to four.

So the decision is: **the skip stands for a user's run, and the proof run
opts past it.** A tool is installed on a platform where it has been proven;
a tool that has never been proven on a platform is skipped there, with
`--allow-unproven` as the explicit way past it. What the darwin gap needs is
not a change to the rule but the missing measurements — and those need a
machine where the tools are not already installed, which is a clean macOS
runner rather than a developer's desk.

## Definition of Done

- [ ] 15 invariants covered by tests
- [ ] 10 MVP assertions green
- [ ] 40–50 tool definitions, ≥10 verified for real
- [ ] `aes setup` bootstraps end to end in one command, exits 0 only after verification
- [ ] `~/.aes/` is the only boundary; `~/.agents/` is never touched
- [ ] TUI ≡ CLI (identical Actions)
- [ ] Sandbox proves it works on real Ubuntu
