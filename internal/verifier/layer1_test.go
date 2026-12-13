package verifier

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quangdang46/agents_environment_setup/internal/catalog"
	"github.com/quangdang46/agents_environment_setup/internal/manifest"
)

// Layer 1 proves detection against the tools actually on this machine. Install
// is skipped; verify is the assertion.
//
// The expectations here are floors, not pins. Each `min` sits below what a
// reasonably current machine has, so the assertion — "StatusOK, with a version
// read and above this floor" — holds on any host where the tool is installed
// and on whatever version it has next. Pinning an exact version would turn this
// into a test that fails the day a tool ships a release, which is a test about
// the internet, not about the verifier.
//
// Nothing here reads runtime.GOOS and compares it to runtime.GOOS. A test that
// does that passes on the machine that wrote it and fails on everyone else's,
// or worse passes everywhere while checking nothing.
type layer1Fixture struct {
	name string
	bin  string
	// versionCmd prints the tool's version, and min is the floor asserted
	// against it.
	versionCmd string
	min        string
}

var layer1Fixtures = []layer1Fixture{
	{"ripgrep", "rg", "rg --version", "14.0"},
	{"git", "git", "git --version", "2.30"},
	{"fzf", "fzf", "fzf --version", "0.50"},
	{"jq", "jq", "jq --version", "1.6"},
	{"tmux", "tmux", "tmux -V", "3.4"},
	{"zoxide", "zoxide", "zoxide --version", "0.9.0"},
	{"gh", "gh", "gh --version", "2.0"},
	{"claude", "claude", "claude --version", "1.0"},
	// Added with the linux/amd64 Layer 2 evidence (2026-09-27, bead gj9). Each
	// was measured, not assumed: the version command below is the one that
	// actually printed a version on this host, and the binary name is the one
	// the archive really ships — `bottom` installs as `btm`, which is the kind
	// of thing that looks like a working install until you go looking for it.
	{"bat", "bat", "bat --version", "0.26"},
	{"btop", "btop", "btop --version", "1.4"},
	{"dust", "dust", "dust --version", "1.2"},
	{"eza", "eza", "eza --version", "0.23"},
	{"codex", "codex", "codex --version", "0.130"},
	{"opencode", "opencode", "opencode --version", "1.10"},
	// Installs as `btm`; the archive ships that name and the manifest's
	// verify.command follows it. Looking for a file called `bottom` finds
	// nothing, which is the shape of a catalog entry that installs and then
	// fails to verify for a reason that has nothing to do with the installer.
	{"bottom", "btm", "btm --version", "0.14"},
	{"zellij", "zellij", "zellij --version", "0.45"},
	// node is the runtime every npm-strategy tool depends on, so its presence
	// is a precondition for three of the tools above. The floor is the lowest
	// number either supported platform can supply: darwin has 26, ubuntu
	// noble has 18.19.1 and nothing else, and a floor above what a platform
	// can offer is the node-18 failure that started bead 8tv.
	{"node", "node", "node --version", "18.0"},
	// npm is its own tool rather than something node provides — on Ubuntu
	// 24.04 `apt install nodejs` does not bring it — so it is verified on the
	// same terms. The floor is the lower of the two platforms' offerings.
	{"npm", "npm", "npm --version", "9.0"},
	// Cloud CLIs. These have no binary on most developer machines, so the
	// fixture skips here and runs for real wherever npm put them — which is
	// exactly what Layer 1 is for: it asserts a tool that IS on the machine
	// verifies, and says nothing about one that is not. Their Layer 2 evidence
	// is a fresh container, recorded in each manifest.
	{"vercel", "vercel", "vercel --version", "30.0"},
	{"supabase", "supabase", "supabase --version", "1.0"},
	{"wrangler", "wrangler", "wrangler --version", "3.0"},

	// The rest of the catalog, added 2026-09-30 to take `tested: true` across
	// every tool. Every version command below was RUN against the binary on
	// this host and the output pasted into the comment, because the wrong
	// spelling is the ordinary failure here and it is silent: `slb --version`
	// prints "Error: unknown flag" and exits 0, `fsfs --version` prints
	// `"ok": false` and exits 0, and `k9s --version` errors. A probe that
	// exits 0 while printing nothing reports the tool as UNKNOWN — which looks
	// like a broken tool rather than a broken probe, and sends the next
	// person to the manifest for a fault that is not there.
	//
	// The binary column is the name in the archive, not the tool name, because
	// the two differ for a few: cm ships `cass-memory`, opentofu ships
	// `tofu`, ultimate-bug-scanner ships `ubs`, and srps ships `sysmoni`.
	{"casr", "casr", "casr --version", "0.3.0"},
	{"cm", "cass-memory", "cass-memory --version", "0.2.0"},
	{"delta", "delta", "delta --version", "0.15"},
	{"go", "go", "go version", "1.22"},
	{"k9s", "k9s", "k9s version", "0.32"},
	{"omp", "omp", "omp --version", "18.0"},
	{"opentofu", "tofu", "tofu version", "1.6"},
	{"postgres18", "psql", "psql --version", "18"},
	{"rano", "rano", "rano --version", "0.2.0"},
	{"rch", "rch", "rch --version", "1.0"},
	{"ru", "ru", "ru --version", "1.4.0"},
	{"sbh", "sbh", "sbh --version", "0.6.16"},
	// `slb version`, not `slb --version`: the dashed spelling prints
	// "Error: unknown flag: --version" and exits 0. Measured on 0.5.2.
	{"slb", "slb", "slb version", "0.5.0"},
	{"starship", "starship", "starship --version", "1.0"},
	{"tailscale", "tailscale", "tailscale version", "1.0"},
	{"ultimate-bug-scanner", "ubs", "ubs --version", "5.4.9"},
	{"vault", "vault", "vault --version", "2.1.1"},
	{"yq", "yq", "yq --version", "4.0"},
	{"aadc", "aadc", "aadc --version", "0.1"},
	{"age", "age", "age --version", "1.1"},
	{"bun", "bun", "bun --version", "1.3.0"},
	{"giil", "giil", "giil --version", "3.2.1"},
	// gnupg is here because vault, postgres18 and tailscale cannot install
	// without it — their apt_source keys are armored and the conversion
	// shells out to gpg.
	{"gnupg", "gpg", "gpg --version", "2.2"},

	// quangdang46's own tools. The binary column is the name the tool is
	// INSTALLED as, which is the manifest's verify.command — the two differ
	// from the archive member's name in one case, and the difference is the
	// point of the fixture rather than an error in it:
	//
	//   discord-cli the release ships `discord`, and the tool is `discord-cli`
	//
	// Measured on this host, 2026-10-22:
	//
	//   br 0.2.2                          -> ok, above the 0.2.0 floor
	//   hashline 0.9.20                   -> ok, above the 0.9.19 floor
	//   bvr 0.25.2                        -> ok, at the floor
	//   discord 0.1.0                     -> STALE, below the 0.1.2 floor
	//
	// The two stale ones are the developer's own older builds, not a broken
	// fixture, and the rule above applies to them as it does to the psql on
	// the ubuntu runners: a host build below the floor is the host's version.
	{"br", "br", "br --version", "0.2.0"},
	{"bvr", "bvr", "bvr --version", "0.25.2"},
	{"discord-cli", "discord", "discord --version", "0.1.2"},
	{"hashline", "hashline", "hashline --version", "0.9.19"},
	// hex is a macOS app bundle with no bin entry of its own; the manifest's
	// `links:` puts /Applications/Hex.app/Contents/MacOS/hex in $AES_HOME/bin,
	// and that is what this resolves. Measured 2026-11-04: the linked binary
	// prints "hex 3.3.0" and exits 0, while `-v` is rejected. The fixture
	// skips on a machine without the tool, which is every non-macOS host.
	{"hex", "hex", "hex --version", "3.0"},
	// pi is not installed on this machine, so the fixture skips here and runs
	// wherever the npm strategy put it. Its probe is measured to take 3.67s
	// on an unloaded machine, which is why the version budget is 15s.
	{"pi", "pi", "pi --version", "1.2.0"},
}

// presentOnThisMachine reports whether every binary a tool declares resolves
// here. LookPath, not a shell: `command -v tmux` in zsh reports an alias for
// a plugin wrapper, and the assertion would pass against something that is not
// the binary.
func presentOnThisMachine(tool *manifest.Tool) bool {
	// A shell plugin has no binary; presence is its entry file under
	// $AES_HOME/plugins/<tool>/. Without this, binaries() is empty and
	// the check is vacuously true, so an absent plugin "fails" Layer 1
	// on every machine that never installed it.
	if tool.Verify != nil && tool.Verify.Plugin != nil {
		home := DefaultAESHome()
		if home == "" {
			return false
		}
		_, err := os.Stat(filepath.Join(home, "plugins", tool.Name, tool.Verify.Plugin.Entry))
		return err == nil
	}
	for _, bin := range binaries(tool) {
		if _, err := LookPathFor(bin); err != nil {
			return false
		}
	}
	return true
}

// resolvesUnderAESBin reports whether a resolved binary path sits in the
// bin directory AES installs into ($AES_HOME/bin, conventionally ~/.aes/bin).
//
// It is how the tested:true check tells an install AES owns from one the
// host happens to carry. A distro's own postgres client (/usr/bin/psql,
// version 16 on the ubuntu runners) is not AES's claim to verify, while
// ~/.aes/bin/psql is — so a stale reading from the first is the host's
// version, and from the second it is a broken floor.
func resolvesUnderAESBin(resolved string) bool {
	if resolved == "" {
		return false
	}
	clean := filepath.ToSlash(resolved)
	return strings.Contains(clean, "/.aes/bin/")
}

// hostProbeFailure reports whether got is a host binary that cannot falsify
// AES's claim: the name resolved outside the AES bin directory, and the
// version probe ran and exited non-zero (ProbeFailed), so no version could
// be read.
//
// Name resolution is not tool identity. Measured 2026-12-11 on the sandbox
// VM: `vercel` and `tailscale` resolve to /opt/hatch/bin — Hatch's own
// connector CLIs, unrelated programs that share the names. Their probes
// exit 2 with a usage error ("error: unexpected argument '--version'
// found"), while the real tools answer the same probes with exit 0 and a
// parseable version (vercel 68.9.0 prints "68.9.0"; tailscale prints
// "1.70.0" on line 1). Verify reports the impostors honestly —
// StatusUnknown with ProbeFailed set — and a test that reads that as
// "tested:true is lying" sends the next person to the manifest for a fault
// that is not there. This is the same host-vs-AES distinction the stale
// rule above already makes for psql: tested:true records what AES
// installs, not what the host ships under the same name.
//
// The boundary is ProbeFailed, and both sides of it matter:
//
//   - Probe exited 0 but printed no version (ProbeFailed false): the
//     binary ran and the probe is wrong or the tool is mute — the slb
//     shape. That is a broken probe and must keep failing here, wherever
//     the binary lives.
//   - Probe timed out (ProbeFailed false): a slow binary is not an
//     impostor, and dismissing it would repeat the pi mistake of reading
//     one slow probe as no evidence.
//   - Binary under the AES bin directory: AES installed it, so its probe
//     failing is AES's claim failing. Never skipped.
func hostProbeFailure(got Result) bool {
	return got.Status == StatusUnknown && got.ProbeFailed && !resolvesUnderAESBin(got.Path)
}

// probeErrorText renders a Result's probe error for a test message: one
// line, or "none" when the probe ran cleanly. The failure messages below
// used to say "stderr from the probe may explain it" while discarding the
// very text that explains it.
func probeErrorText(got Result) string {
	if strings.TrimSpace(got.ProbeError) == "" {
		return "none"
	}
	return strings.ReplaceAll(strings.TrimSpace(got.ProbeError), "\n", "; ")
}

// toolFor builds the manifest a real tool.yaml would carry for this fixture.
func (f layer1Fixture) tool() *manifest.Tool {
	return &manifest.Tool{
		Name: f.name,
		Verify: &manifest.Verify{
			Command: f.bin,
			Version: &manifest.VersionCheck{Command: f.versionCmd, Min: manifest.Floor{Default: f.min}},
		},
	}
}

func TestLayer1VerifyFixtures(t *testing.T) {
	if testing.Short() {
		t.Skip("layer 1 fixtures exercise the real machine; skipped under -short")
	}
	for _, f := range layer1Fixtures {
		t.Run(f.name, func(t *testing.T) {
			// LookPathFor, not a shell: `command -v` in zsh reports function
			// and alias definitions, and this machine aliases tmux to a
			// plugin wrapper. A shell check would pass a tool that has no
			// binary. LookPathFor rather than exec.LookPath because it is
			// the resolution Verify itself uses (AES bin first, then PATH):
			// presence-checking one binary and probing another is how a
			// fixture ends up asserting against a copy nobody installed.
			if _, err := LookPathFor(f.bin); err != nil {
				t.Skipf("%s is not installed on this machine", f.bin)
			}

			got := Verify(f.tool())
			if hostProbeFailure(got) {
				t.Skipf("%s resolves to %s, whose version probe failed (%s) — "+
					"not the %s AES installs; the fixture records what AES installs, not what the host ships under the same name",
					f.name, got.Path, probeErrorText(got), f.name)
			}
			if got.Status == StatusStale && !resolvesUnderAESBin(got.Path) {
				// Same rule as the tested:true check below: a host build
				// below the fixture floor is the host's version, not a
				// broken fixture. The ubuntu runners carry psql 16 from
				// their own service while postgres18's floor is 18.
				// got.Path, not a fresh LookPath: it is the binary Verify
				// actually probed.
				t.Skipf("%s resolves to a host build at %s reporting %q, below the floor %q",
					f.name, got.Path, got.Version, f.min)
			}

			if got.Status != StatusOK {
				t.Errorf("Status = %q, want %q (version %q, probe error: %s)",
					got.Status, StatusOK, got.Version, probeErrorText(got))
			}
			if got.Version == "" {
				t.Error("Version is empty; a version command was declared, so one was expected")
			}
			if got.Path == "" {
				t.Error("Path was not resolved for a tool found on PATH")
			}
			if got.Tool != f.name {
				t.Errorf("Tool = %q, want %q", got.Tool, f.name)
			}
		})
	}
}

// Every fixture's version string must actually parse. This is the check that
// caught tmux 3.6b being read as "3", which made a tmux with a 3.x minimum
// report stale on every single run.
// versionArgs splits "<binary> <args...>" into just the arguments, so the
// command can be run against an absolute path. Every fixture's versionCmd is a
// bare command with flags and none is a shell pipeline, so splitting on
// whitespace is the whole job — which is worth saying, because the day one
// needs a pipeline this stops being true and the split quietly mangles it.
func versionArgs(cmd string) []string {
	fields := strings.Fields(cmd)
	if len(fields) < 2 {
		return nil
	}
	return fields[1:]
}

func TestLayer1FixturesParseRealVersionOutput(t *testing.T) {
	if testing.Short() {
		t.Skip("layer 1 fixtures exercise the real machine; skipped under -short")
	}
	for _, f := range layer1Fixtures {
		t.Run(f.name, func(t *testing.T) {
			path, err := LookPathFor(f.bin)
			if err != nil {
				t.Skipf("%s is not installed on this machine", f.bin)
			}
			// Run the resolved PATH, not the bare name through a shell.
			//
			// Resolving by name is how this test found three stale binaries
			// on 2026-09-30: aes had installed asb 0.3.2, apr 1.3.1 and
			// brenner 0.4.1 into ~/.aes/bin, and older copies in
			// ~/.local/bin came first on PATH. The fixture then asserted its
			// floor against the OLD binary and failed on a machine where the
			// tool was correctly installed and verifying. The test was
			// measuring the developer's PATH, not the tool.
			run, err := exec.Command(path, versionArgs(f.versionCmd)...).Output()
			if err != nil {
				t.Skipf("%s %q failed: %v", f.bin, f.versionCmd, err)
			}
			got := ExtractVersion(string(run))
			if got == "" {
				t.Errorf("%q printed %q, from which no version could be extracted",
					f.versionCmd, strings.TrimSpace(string(run)))
			}
			if c := CompareVersions(got, f.min); c < 0 {
				// A host build below the fixture floor is the host's version,
				// not a broken fixture — see the same rule two tests down.
				if resolvesUnderAESBin(path) {
					t.Errorf("%s reports %q, below the asserted floor %q", f.name, got, f.min)
				} else {
					t.Skipf("%s resolves to a host build at %s reporting %q, below the floor %q",
						f.name, path, got, f.min)
				}
			}
		})
	}
}

// The catalog's `tested` flag and this fixture are one coupled claim: a tool
// marked tested:true that fails here is lying. This check is what enforces it
// once the catalog exists (bead 0ls); until then it has nothing to inspect.
func TestTestedToolsPassLayer1(t *testing.T) {
	if testing.Short() {
		t.Skip("layer 1 fixtures exercise the real machine; skipped under -short")
	}
	root := filepath.Join("..", "..", "tools")
	if _, err := os.Stat(root); os.IsNotExist(err) {
		t.Skip("no tools/ directory yet; the catalog is bead 0ls")
	}
	c, err := catalog.Load(root)
	if err != nil {
		t.Fatalf("catalog.Load: %v", err)
	}
	for _, tool := range c.Tested() {
		t.Run(tool.Name, func(t *testing.T) {
			// A tool the machine does not have says nothing about whether the
			// tool works, and `tested: true` records where it WAS proven, not
			// that every machine carries it. A tool AES installs on demand —
			// supabase, wrangler — is absent on a machine that never asked for
			// it, and failing here would mean the flag could never be set for
			// anything the developer had not already installed by hand.
			//
			// So the same rule as TestLayer1VerifyFixtures applies: absent is
			// skipped, and a tool that IS here must genuinely verify.
			if !presentOnThisMachine(tool) {
				t.Skipf("%s is not installed on this machine", tool.Name)
			}
			got := Verify(tool)
			if hostProbeFailure(got) {
				// The name resolves to a host binary whose version probe
				// ran and failed — measured 2026-12-11 with Hatch's own
				// `vercel`/`tailscale` connector CLIs shadowing the real
				// tools in /opt/hatch/bin. That binary is not the tool
				// tested:true was proven against, so it cannot falsify
				// the flag; an AES-installed copy failing the same probe
				// still fails below. See hostProbeFailure.
				t.Skipf("%s resolves to %s, whose version probe failed (%s) — "+
					"not the %s AES installs; the flag records what AES installs, not what the host ships under the same name",
					tool.Name, got.Path, probeErrorText(got), tool.Name)
			}
			if got.Status == StatusStale && !resolvesUnderAESBin(got.Path) {
				// A binary AES did not install is the host's, not AES's claim.
				//
				// Measured on the ubuntu runners, which ship psql 16 from
				// their own PostgreSQL service while postgres18's floor is
				// 18: the tool is proven, and the host happens to carry a
				// different, older build. `tested: true` records what AES
				// installed and verified, so a binary it did not put there
				// cannot falsify it — and a test that reads one as a failure
				// makes the flag depend on what the runner ships.
				t.Skipf("%s resolves to a host build at %s reporting %q, below the floor; "+
					"the flag records what AES installs, not what the host ships",
					tool.Name, got.Path, got.Version)
			}
			// Unknown is the honest failure here: a tested:true tool whose
			// version cannot be read has not had its minimum verified, which is
			// the whole claim the flag makes.
			if got.Status != StatusOK {
				t.Errorf("%s is marked tested:true but verifies as %q (version %q, probe error: %s) — flip it to tested:false",
					tool.Name, got.Status, got.Version, probeErrorText(got))
			}
		})
	}
}

// The host-probe-failure skip is a classification, and classifications rot
// silently: widen it and a broken probe stops failing anywhere; narrow it
// and every machine with a name-colliding binary reports tested:true as a
// lie. These cases pin both edges with synthetic Results, so the rule is
// checked on machines that have no impostor binary to discover it with.
func TestHostProbeFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  Result
		want bool
	}{
		{
			// The measured case: Hatch's connector CLI at
			// /opt/hatch/bin/vercel exits 2 on --version.
			"host impostor, probe exited non-zero",
			Result{Status: StatusUnknown, ProbeFailed: true, Path: "/opt/hatch/bin/vercel"},
			true,
		},
		{
			// AES installed this copy; its probe failing is AES's claim
			// failing and must never be excused as a host artifact.
			"AES-installed binary, probe exited non-zero",
			Result{Status: StatusUnknown, ProbeFailed: true, Path: "/home/u/.aes/bin/vercel"},
			false,
		},
		{
			// The slb shape: the binary ran, exited 0, printed no
			// version. That is a broken probe, and it must keep failing
			// even on a host binary.
			"host binary ran cleanly but printed no version",
			Result{Status: StatusUnknown, ProbeFailed: false, Path: "/usr/bin/slb"},
			false,
		},
		{
			// A timeout never sets ProbeFailed: slow is not impostor.
			"host binary, probe timed out",
			Result{Status: StatusUnknown, ProbeFailed: false, Path: "/usr/bin/pi",
				ProbeError: "command timed out"},
			false,
		},
		{
			"healthy tool",
			Result{Status: StatusOK, Version: "68.9.0", Path: "/usr/local/bin/vercel"},
			false,
		},
		{
			"stale host build is the stale rule's case, not this one",
			Result{Status: StatusStale, Version: "16.0", Path: "/usr/bin/psql"},
			false,
		},
		{
			"missing tool",
			Result{Status: StatusMissing},
			false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hostProbeFailure(tc.got); got != tc.want {
				t.Errorf("hostProbeFailure(%+v) = %v, want %v", tc.got, got, tc.want)
			}
		})
	}
}
