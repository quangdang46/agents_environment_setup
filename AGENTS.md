# AGENTS.md — working in `agents_environment_setup`

AES is an **Agent Developer Environment Manager**. One command, `aes setup`, takes a machine
from nothing to a complete, verified AI coding environment, and exits 0 only when it is done.

This file is the *working guide*: where things are, how to run them, how the swarm coordinates,
and which traps cost someone an hour. The design contract — architecture, invariants, the Go
type shapes, exit codes — lives in [`docs/COMPREHENSIVE_FOR_AES.md`](docs/COMPREHENSIVE_FOR_AES.md).
**Read that first.** This file assumes you have.

---

## Orientation

The repo is at the **plan-locked, code-in-progress** stage. `docs/COMPREHENSIVE_FOR_AES.md` is the
authoritative spec and is treated as a contract, not a suggestion. When code and spec disagree,
the spec wins and the code is wrong.

```
cmd/aes/            main entrypoint (thin; all logic lives in internal/cli)
internal/
  manifest/         Tool/Target/Verify types + validation. Pure: stdlib + yaml.v3.
  catalog/          loads tools/**/tool.yaml, indexes by name/category/tag
  platform/         Host{OS,Arch,Manager,Prefix}, Supports/Target/Has
  resolver/         Resolve(c, req, h) -> []Action. deps DAG + cycle detection
  selection/        Selection -> []Action, the ONE path both frontends call (I13)
  verifier/         the ground truth. presence + version. never reads state
  state/            ~/.aes/state.json, atomic. a CACHE, not truth
  exec/             runs external commands. the sudo gate lives here
  installer/        strategy registry: github-release, package, go/npm/cargo
  envgen/           deterministic ~/.aes/env.sh with an ownership marker
  cli/              command tree, flag contract, exit-code mapping
  tui/              the interactive frontend. pure state machine, no business logic
  sandbox/          Layer 2: real installs, on the host or in a container
  contract/         tests for invariants that span packages (I7)
tools/<category>/<name>/tool.yaml   the catalog. `default: true` = installed when no tool is named
```

This map was stale for a while and listed ten of sixteen packages, with
`tools/` marked "not yet" when it had been shipping for some time. A map is only
useful if it is current, and an out-of-date one is worse than none: it reads as
authoritative.

**Layering is one-directional.** `manifest` imports nothing but stdlib + yaml. `state` and `exec`
import nothing internal. `verifier` may use `exec`; the `installer` may use everything. Never
import `installer` from `resolver`, and never let a UI package hold business logic.

---

## Build and test

```bash
go build ./...
go vet ./...
go test ./...              # everything
go test -race ./...        # before you close a bead
go test -short ./...       # skips the Layer 1 real-machine fixtures
go test -cover ./internal/<pkg>/
```

A bead is not done when it compiles. It is done when the tests assert the **contract**, and you
have checked that they would actually fail if the contract were broken.

### Layer 1 / Layer 2

- **Layer 1** (`internal/verifier/layer1_test.go`) — verifies tools already on the machine. No
  mutation. Runs everywhere, skips per tool when absent.
- **Layer 2** (bead `le2`) — real installs in a sandbox. Mutates the machine.

A tool may only be `tested: true` once **both** pass. Layer 1 alone is not sufficient.

### What `tested: true` means

It is a record of **where** a tool was proven, not a promise that every machine carries it. A
manifest that says `tested: true` with `tested_on: [linux/amd64]` is telling the truth about
linux/amd64 and nothing about darwin — and the resolver will skip it on a Mac, which is the
flag working rather than failing.

**Do not add a `tested_on` entry for a platform that has not run both layers.** The failure mode
is not a wrong number, it is a claim that outruns the evidence: the resolver trusts the flag, so
on that platform `aes setup` will install a tool that has never been verified there and report
the run as done. That is the exact thing the flag exists to prevent, arriving through the flag
itself.

**Do not lower a floor to make a tool verify.** A floor below the measured version makes the
floor check nothing, and the next person to read the manifest cannot tell a real constraint from
a number that was moved to make a test pass. If the tool on the machine is older than the floor,
the honest answer is `tested: false` and a note saying why.

**A version probe must print a version and exit 0.** The wrong spelling is the ordinary failure
here and it is *silent*: `slb --version` prints `Error: unknown flag: --version` and exits 0,
`fsfs --version` prints `"ok": false` and exits 0, `k9s --version` errors. A probe that exits 0
having printed nothing reports the tool as `unknown`, which reads as a broken tool rather than a
broken probe and sends the next person to the manifest for a fault that is not there. Run the
binary and paste what it printed.

**A probe must not name a directory any local user can write to.** Four manifests carried
`HOME="${HOME:-/tmp/aes-<tool>-home}" <tool> --version` as a workaround for a tool that aborts
without a HOME, and it was a code-execution path: `/tmp` is 1777, `ru` sources
`$HOME/.local/lib/toon.sh` at load, so any local user could pre-create that file and have it
execute on every `aes verify`, `aes list` and `aes setup` — while the tool still printed its
real version line, so nothing looked wrong. The verifier now carries HOME into the probe
environment, so no manifest needs the workaround. `internal/catalog/tools_test.go` refuses a
probe that names `/tmp`, `/var/tmp` or `/dev/shm`.

**A checksum is checked against the bytes the URL serves today, not against a file the
publisher wrote.** `scripts/release_probe.py` reads the release's own `.sha256` sidecar, and a
re-uploaded asset leaves that sidecar describing bytes that are no longer there. Eight
coordinates (198 total at the time; `audit_catalog.py` computes the current count — 155 at
the 2026-12-11 audit) were wrong on 2026-09-30, three of them on `tested: true` tools in the default
set. `scripts/audit_catalog.py` checks every coordinate against the digest GitHub reports
at the tag the manifest **pins**, and exits 1 on a mismatch. Run it before believing a catalog
change.

---

## Traps

**The pre-spec `plugin.yaml` design is gone.** An early `internal/manifest` implemented `Plugin`,
`Target.Run`, `Target.NeedsSudo`, `Env` and `Hooks` — all of which the spec removed. That file was
rewritten from scratch. If you find prose describing a `run` field or a `needs_sudo` flag, it is
stale: **`run` is forbidden by I3** (a manifest is data, never a program) and **privilege is a
property of the strategy, never a field** (I2). Do not reintroduce either, and do not preserve
that old shape out of politeness — it will regrow the hole.

**Three architecture vocabularies collide. AES speaks Go naming everywhere.**

| Layer | Vocabulary | Source |
|---|---|---|
| `install:` map key | `darwin` · `linux` | `runtime.GOOS` |
| `Host.Arch`, `asset:`, `sha256:` keys | `arm64` · `amd64` | `runtime.GOARCH` |
| `uname -m` | `arm64` · `x86_64` | only when shelling out |

There is no translation layer inside AES. `x86_64` in an asset key is a **hard validation error**,
never an alias. The one place that reads `uname` translates once.

**Never assert the host's own identity in a test.** A test that reads `runtime.GOOS` and compares
it to `runtime.GOOS` passes on the machine that wrote it and fails on everyone else's. Construct
`platform.Host{...}` literally, or assert a property that holds regardless of host.

**Check presence with `exec.LookPath`, never a shell.** On a configured zsh, `command -v tmux`
returns an *alias* for a plugin wrapper — the assertion passes against something that is not a
binary.

**`sudo` is refused in `exec.Run`, structurally.** It scans the command for sudo and returns
`PrivilegeError` **without executing anything**. Do not add a bypass. The decision to escalate
lives in the installer: print the command, ask, and only then run. A tool needing a package
manager as root is `package`+`apt`; the privilege is derived, never declared.

**Corruption is an error, never an empty state.** A corrupt `state.json` or `tool.yaml` must fail
loudly. Reading corruption as "nothing installed" causes a reinstall storm — one truncated JSON
file makes AES reinstall everything on the machine.

**A failure that fires against correct code sends you to fix the wrong file.** Two that have
actually cost time here:

- A substring assertion: `"go/bin"` is a substring of `"cargo/bin"`, so a staleness check fires on
  a correct file.
- A newline inside a Go **raw** string is a literal backslash-n, not a line break — so an embedded
  `sh -c` script is a syntax error while the generated file round-trips perfectly.

Both produce convincing errors. When a test fails, check whether the code is wrong before you
conclude it is; re-reading the failing output by hand is cheap and catches this class immediately.

**A shell that is not the one you assumed will quietly drop your arguments.** This project's shell
is zsh, which does **not** word-split an unquoted parameter expansion the way bash does. So

```zsh
FLAGS="-e HOME=/tmp/x -e AES_HOME=/tmp/x/.aes"
docker exec $FLAGS $C aes setup ...     # ONE argument, not four
```

runs the command with the container's real environment and no error at all. The measurement that
follows looks like a product bug — "AES_HOME is ignored" — when nothing was ever passed. This cost
an hour of chasing a nonexistent defect in `envgen`. Pass flags explicitly, or use an array
(`flags=(-e "HOME=$h" -e "AES_HOME=$h/.aes")` then `docker exec $flags $C ...`), and **confirm the
environment arrived before believing a result that depends on it**:

```zsh
docker exec -e HOME=$h -e AES_HOME=$h/.aes $C sh -c 'echo $HOME $AES_HOME $PWD'
```

A related one, same shape: a bind-mounted **file** is bound by inode, so `go build -o ./aes` after
the container started leaves the container running the old binary. Rebuilding changes the host's
inode; the mount still points at the old one. Recreate the container, or mount a directory.

**Parsing is not resolving.** A manifest naming a dependency that does not exist parses
perfectly and then fails at run time, taking the whole binary down — `aes setup --dry-run` exits 1
on a tool manifest it happily loaded. A test that only checks "the file parses" cannot catch this.
Ship one that walks every `dependencies:` entry in `tools/**/tool.yaml` and asserts each resolves
against the real catalog. It must check *references* rather than `Resolve()`, so it stays valid
while the catalog has no `tested:` tools yet — a manifest naming something nonexistent never is
legitimate, a catalog with nothing tested is.

**A `default: true` tool that is not `tested: true` is a bug, and the catalog test says so.** The
default set is what `aes setup` with no flags installs, so an unverified tool in it is a tool
handed to a user as part of a *verified* environment (I15). `internal/catalog/tools_test.go`
asserts every default tool is tested; when you add a tool, either mark it `default: true` and
`tested: true`, or neither.

**There is no `plan`.** The value between the resolver and the installer is an `Action`. The
`aes plan` feature was cut; do not let it regrow under another name (`InstallPlan`, `PlanCommand`,
`PlanRenderer`, `PlanJSON`). `--dry-run` stays — it is a safety mechanism, not a product surface.

**`--yes` and `--non-interactive` are not synonyms** and neither implies the other. See the
flag-semantics table in the spec. `--yes` asserts a TTY exists and is a usage error (exit 2)
without one; `--non-interactive` never blocks on input and resolves privilege via `sudo -n`,
finishing with exit code 5 if a manual step is needed.

**Any value computed in two places will eventually disagree with itself, and the disagreement is
silent.** This is the shape of every duplicate-decision bug in this repo, and it has four
instances now — reach for it first when a value looks wrong in a way nobody can explain:

| Value | Two computations | Symptom when they drift |
|---|---|---|
| the installed binary's name | `Target.Binary`, then an installer override, then the tool name | opentofu ships `tofu`; the wrong name installs and then fails to verify |
| privilege | a `needs_sudo` field, then derivation from the strategy | one path re-introduces auto-sudo, which I2 forbids |
| the user's home | `homeOf`, then `os.UserHomeDir()` | with `AES_HOME` relocated, env.sh names a directory that was never created |
| AES_HOME | passed to envgen, then rebuilt as `home + "/.aes"` | same symptom, opposite cause: the *output* re-derived what the *input* already had right |

The cure is always the same and it is structural, not a matter of care: compute it once, pass it,
and delete the second computation rather than leaving it as a fallback. `homeOf` was fixed and
then deleted for exactly this reason. A helper that exists "just in case" is the second
computation waiting to disagree.

**A tool's own cache is not aes's output.** `$HOME` and `$AES_HOME` are different directories, and
the distinction is load-bearing: npm writes a timestamped debug log per invocation, cargo and go
keep registries, and pointing both variables at one directory puts all of it inside the tree the
idempotence check digests — so "re-running changes nothing" is false for reasons that have nothing
to do with the installer. The sandbox gives a run a HOME with a `.aes` beneath it and digests only
the `.aes`. Do not "fix" that failure with a denylist of noisy paths; that hides real drift too.

---

## Working a bead

```bash
bv --robot-plan                      # dependency-respecting plan; start at the head of a track
br list                              # what is open
br show <id>                         # the full contract
br update <id> --assignee <you> -s in_progress --notes-push "..."
br close <id> --reason "what landed, how it was verified"
```

Claim a bead before touching it, and **do not start a blocked one** — the block usually means
another agent is mid-flight in a package you would collide with. `internal/exec`, `internal/state`,
`internal/manifest`, `internal/platform`, `internal/catalog`, `internal/resolver` and
`internal/installer` have all been live-edited by two agents at once; a reservation or a message
is cheaper than a merge.

Write the tests from the bead's contract *before* the implementation. The contracts are written as
prose precisely so the tests are not a transcription of whatever the code happens to do.

### Prove the test can fail

A test that has never failed is not evidence. After the suite is green, break the load-bearing
guard on purpose and confirm the suite catches it:

```bash
cp internal/foo/foo.go /tmp/foo.bak
# ...remove the invariant...
go test ./internal/foo/     # must FAIL
cp /tmp/foo.bak internal/foo/foo.go
```

This is how several real defects were caught here: a corrupt state file read as empty, the sudo
gate deleted, `provides` entries not checked, dotted-integer comparison swapped for semver, the
deterministic tie-break removed. Each of those passed review and only failed under mutation.
A mutation that *doesn't* fail the suite is also a finding — it means the test cannot distinguish
correct behaviour from the mutation, and the test is too weak.

### Explain after you exercise, never before

The failure mode that produced the most wrong reports in this project was not a
missing test — it was reaching for a satisfying explanation and then treating
the next passing check as confirmation of it.

    "pi reported unknown once, I re-ran it, it passed, therefore transient."

It was not transient. `pi --version` takes **3.67 seconds** and the probe budget
was 5. The single passing re-run was the warning, not the answer.

The same shape appeared three more times in one day:

- A version parser was reported to extract `"3"` from `tmux 3.6b`. Reasoning
  about the regex instead of running it produced the wrong answer confidently.
- A test was named for a property it did not check. It passed, and the pass came
  from a re-download rather than the mechanism its name promised.
- A commit message described an assertion that had not been written yet.

The discipline that catches all four: **exercise the thing before you explain
it**, and treat a surprising green as a question rather than an answer. A check
that passes once after a failure is the least informative result available.

### A non-zero exit is not a proxy for "the output is unusable"

A command that exits non-zero *because it did its job* is easy to mistake for a command that
failed. Four bugs in the Layer 2 harness came from one mistake, repeated:

- `aes verify` exits non-zero when **any** tool is missing. Treating that as "could not
  determine" reported every tool as missing, because in a sandbox most of them are.
- `aes doctor` exits 6 precisely when it **has** found something. Requiring `err == nil` before
  reading its report made the drift assertion incapable of ever passing.
- `CombinedOutput` interleaves stderr into stdout. One warning line on stderr turns a valid JSON
  document into something that will not parse — and the parse failure reads as "the tool is
  missing" rather than as "we merged the streams".

Read the output. Reserve the exit code for the question "did the process run", and when you do
use it, say which question you are asking.

### Assert on what the contract is about, not on what is convenient

A green suite concealed two real defects here, and both had the same cause: a test asserting on
an in-memory value when the contract was about what reached disk. A setup path called
`state.Set(...)` and never `Save()`, so every process started from a blank cache — and the
idempotence tests could not see it, because within one invocation the in-memory store was correct.

Before writing a test, ask what the contract is about, and assert on *that*:

| Contract is about | Assert on | Not |
|---|---|---|
| what reached disk | the file, re-read in a fresh process | the struct you just populated |
| what a user sees | the rendered output | the value behind it |
| what a command did | the side effect | the return value |

A test that can only pass in the process that wrote the value is not testing persistence, it is
testing assignment.

---

## Swarm coordination

Agents coordinate over **MCP Agent Mail** (project key: the absolute repo path).

- `register_agent` — omit `name` and let it be generated; names must be adjective+noun.
- `fetch_inbox` **at the start of every turn**, and acknowledge anything with `ack_required`.
- Message a peer **before** starting work in a package they might hold, and **after** landing a
  bead that unblocks them.
- Report a **correction as loudly as the original claim.** A confidently wrong bug report costs
  a collaborator more than a late one. Say what was wrong, show the evidence, and state the
  narrower true version.
- When two reasonable readings of the spec exist, **propose one and record it in the spec doc**.
  A decision that lives only in a commit message is a decision the next agent will relitigate.

<!-- bv-agent-instructions-v4 -->

---

## Beads Workflow Integration

This project uses [beads_rust](https://github.com/Dicklesworthstone/beads_rust) (`br`) for issue tracking and [beads_viewer_rust](https://github.com/quangdang46/beads_viewer_rust) (`bvr`) for graph-aware triage. Issues are stored in `.beads/` and tracked in git. Current `br` workspaces normally export `.beads/issues.jsonl`; older `bd`/legacy workspaces may use `.beads/beads.jsonl`. `bvr` auto-discovers the supported JSONL files, so agents should use `br`/`bvr` commands instead of hard-coding a single filename.

### Using bvr as an AI sidecar

bvr is a graph-aware triage engine for Beads projects. Instead of parsing .beads/issues.jsonl / .beads/beads.jsonl directly or hallucinating graph traversal, use robot flags for deterministic, dependency-aware outputs with precomputed metrics (PageRank, betweenness, critical path, cycles, HITS, eigenvector, k-core).

**Scope boundary:** bvr handles *what to work on* (triage, priority, planning). `br` handles creating, modifying, and closing beads.

**CRITICAL: Use ONLY --robot-* flags. Bare bvr launches an interactive TUI that blocks your session.**

#### The Workflow: Start With Triage

**`bvr --robot-triage` is your single entry point.** It returns everything you need in one call:
- `quick_ref`: at-a-glance counts + top 3 picks
- `recommendations`: ranked actionable items with scores, reasons, unblock info
- `quick_wins`: low-effort high-impact items
- `blockers_to_clear`: items that unblock the most downstream work
- `project_health`: status/type/priority distributions, graph metrics
- `commands`: copy-paste shell commands for next steps

```bash
bvr --robot-triage        # THE MEGA-COMMAND: start here
bvr --robot-next          # Minimal: just the single top pick + claim command
```

Before claiming, verify current state with `br show <id> --json` or `br ready --json`. `recommendations` can include graph-important blocked or assigned work; only `quick_ref.top_picks` and non-empty `claim_command` fields represent claimable work.

#### Other bvr Commands

| Command | Purpose |
|---------|---------|
| `bvr --robot-insights` | Deep graph analysis: PageRank, betweenness, HITS, k-core, critical path |
| `bvr --robot-plan` | Dependency-respecting execution plan with parallel tracks |
| `bvr --robot-priority` | Priority misalignment detection |
| `bvr --robot-alerts` | Stale issues, blocking cascades |
| `bvr --robot-suggest` | Smart suggestions: duplicates, missing dependencies, labels |
| `bvr --robot-graph` | Dependency graph export (JSON/DOT/Mermaid) |
| `bvr --robot-search <query>` | Semantic search over issue titles/descriptions |
| `bvr --robot-history` | Bead-to-commit correlation from git history |
| `bvr --robot-label-health` | Per-label health metrics |
| `bvr --robot-schema` | JSON Schema definitions for all robot outputs |

#### br Quick Reference

```bash
br list                          # List all beads
br ready                         # Actionable beads (no open blockers)
br show <id>                     # View bead details
br update <id> --status in_progress  # Claim work
br update <id> --status closed   # Complete work
br dep add <id> <target>         # Add dependency
br sync --flush-only             # Sync changes to issues.jsonl
```
<!-- end-bv-agent-instructions -->

