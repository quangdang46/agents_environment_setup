package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/quangdang46/agents_environment_setup/internal/catalog"
	"github.com/quangdang46/agents_environment_setup/internal/envgen"
	"github.com/quangdang46/agents_environment_setup/internal/exec"
	"github.com/quangdang46/agents_environment_setup/internal/manifest"
	"github.com/quangdang46/agents_environment_setup/internal/platform"
	"github.com/quangdang46/agents_environment_setup/internal/state"
	"github.com/quangdang46/agents_environment_setup/internal/verifier"
)

// toolReport is one row of `aes list` and `aes verify`.
//
// Status comes from Verify, never from state. That distinction is the whole
// point of the command: a tool whose state says "installed" while its binary
// is gone must show as missing, because state is a cache and the binary is
// the truth (I5). Installed is carried alongside Status precisely so a reader
// can see the disagreement rather than having to go and look.
// listOutput is the single document `aes list` and `aes verify` emit under
// --json. Wrapping the rows rather than emitting a bare array means a failing
// run can carry its error without putting a second document on stdout.
type listOutput struct {
	Tools []toolReport `json:"tools"`
	// Catalog names the source the rows were resolved against, so a
	// machine-parseable consumer can tell a fetched catalog from the
	// compiled-in one without parsing prose.
	Catalog string `json:"catalog,omitempty"`
	// CatalogNote explains a catalog fallback, when one happened. The
	// note also goes to stderr; carrying it here means a machine
	// consumer never has to parse prose to learn the catalog it got
	// was not the catalog it asked for.
	CatalogNote string `json:"catalog_note,omitempty"`
	// Scoped reports that the run judged a selection rather than the
	// whole catalog: the default setup selection (bare verify),
	// --only/--exclude, --default, or positional names. Scope names
	// the tools actually verified, so a scoped exit 0 cannot be
	// mistaken for a whole-catalog one; under --all Scoped is false
	// and Scope still names every tool judged.
	Scoped bool          `json:"scoped,omitempty"`
	Scope  []string      `json:"scope,omitempty"`
	Error  *errorPayload `json:"error,omitempty"`
}

type toolReport struct {
	Name      string `json:"name"`
	Category  string `json:"category,omitempty"`
	Status    string `json:"status"`
	Version   string `json:"version,omitempty"`
	Path      string `json:"path,omitempty"`
	Installed bool   `json:"installed"`
	Tested    bool   `json:"tested"`
	// ShadowedBy names a same-named binary earlier on PATH that does not
	// answer the version probe, while Path does. It rides along in JSON so a
	// CI consumer can tell "verified, but a plain shell runs something else"
	// from a clean verify — the two want different responses.
	ShadowedBy         string `json:"shadowed_by,omitempty"`
	ShadowedProbeError string `json:"shadowed_probe_error,omitempty"`
	// ProbeError is why the version could not be read, when it could not.
	// Doctor's unknown anomaly is unactionable without it: "could not be
	// read" does not distinguish a usage error from a permission refusal.
	ProbeError string `json:"probe_error,omitempty"`
	// UnreadCandidates are same-named binaries the shadowing walk never
	// probed because its shared time budget ran out. Present means the
	// shadow question is undetermined, not answered.
	UnreadCandidates []string `json:"unread_candidates,omitempty"`
	// Companions carries the per-binary verdicts for provides entries
	// other than the primary binary. The tool's Status aggregates
	// them; this is where a consumer learns WHICH binary decided it.
	Companions []companionReport `json:"companions,omitempty"`
}

// companionReport is one companion binary's verdict in JSON, mirroring
// verifier.CompanionResult. PresenceOnly marks a companion verified by
// existence alone, so a consumer never mistakes it for a probed one.
type companionReport struct {
	Name               string   `json:"name"`
	Status             string   `json:"status"`
	Version            string   `json:"version,omitempty"`
	Path               string   `json:"path,omitempty"`
	PresenceOnly       bool     `json:"presence_only,omitempty"`
	ProbeError         string   `json:"probe_error,omitempty"`
	ShadowedBy         string   `json:"shadowed_by,omitempty"`
	ShadowedProbeError string   `json:"shadowed_probe_error,omitempty"`
	UnreadCandidates   []string `json:"unread_candidates,omitempty"`
}

// report describes one tool as it is on the machine this App is running on.
//
// The AES_HOME is passed to the verifier rather than re-derived there. App.Home
// is injected and os.UserHomeDir() is not, so a verifier that re-derived it
// would answer about the developer's real machine while the command was
// answering about a temp one — which is how `aes uninstall yq` in a test found
// a real ~/.aes/bin/yq, called the removal a failure, and exited 6.
func report(t *manifest.Tool, st *state.Store, tgt verifier.Target) toolReport {
	res := verifier.VerifyIn(tgt, t)
	row := toolReport{
		Name:               t.Name,
		Category:           t.Category,
		Status:             string(res.Status),
		Version:            res.Version,
		Path:               res.Path,
		Tested:             t.Tested,
		ShadowedBy:         res.ShadowedBy,
		ShadowedProbeError: res.ShadowedProbeError,
		ProbeError:         res.ProbeError,
		UnreadCandidates:   res.UnreadCandidates,
	}
	for _, c := range res.Companions {
		row.Companions = append(row.Companions, companionReport{
			Name:               c.Name,
			Status:             string(c.Status),
			Version:            c.Version,
			Path:               c.Path,
			PresenceOnly:       c.PresenceOnly,
			ProbeError:         c.ProbeError,
			ShadowedBy:         c.ShadowedBy,
			ShadowedProbeError: c.ShadowedProbeError,
			UnreadCandidates:   c.UnreadCandidates,
		})
	}
	if st != nil {
		_, row.Installed = st.Get(t.Name)
	}
	return row
}

// shadowWarning is the one wording for a PATH shadow, shared by verify,
// doctor, and setup's summary so the three cannot drift into naming
// different binaries or different remedies.
//
// The remedy names both directories because the fix is a PATH decision the
// user owns: aes verified the later binary, but a shell that has not sourced
// ~/.aes/env.sh still resolves the name to the shadowing one. Removing the
// shadowing binary and reordering PATH are the two moves that change that;
// reinstalling the tool is not, and the message must not send the reader
// there — reinstalling is what the old unknown verdict already made setup do
// on every run.
func shadowWarning(name, shadowedBy, shadowedProbeError, path, version string) string {
	return fmt.Sprintf("%s is shadowed by %s, which does not answer its version probe (%s); verified %s %s instead — remove the shadowing binary or move %s after %s on PATH",
		name, shadowedBy, probeErrorSummary(shadowedProbeError), path, version,
		filepath.Dir(shadowedBy), filepath.Dir(path))
}

// resultWarnings is every PATH-shadow warning a verdict carries: the
// primary's, each companion's, and the undetermined-shadow note for
// candidates the walk budget never reached. One helper for verify and
// setup, so the two cannot drift into naming different binaries for
// the same machine.
func resultWarnings(toolName string, res verifier.Result) []string {
	var out []string
	if res.ShadowedBy != "" {
		out = append(out, shadowWarning(toolName, res.ShadowedBy, res.ShadowedProbeError, res.Path, res.Version))
	}
	if len(res.UnreadCandidates) > 0 {
		out = append(out, unreadWarning(toolName, res.UnreadCandidates))
	}
	for _, c := range res.Companions {
		if c.ShadowedBy != "" {
			out = append(out, shadowWarning(toolName+" companion "+c.Name, c.ShadowedBy, c.ShadowedProbeError, c.Path, c.Version))
		}
		if len(c.UnreadCandidates) > 0 {
			out = append(out, unreadWarning(toolName+" companion "+c.Name, c.UnreadCandidates))
		}
	}
	return out
}

// unreadWarning words the undetermined-shadow case: the walk budget
// ran out before these candidates were probed, so neither "shadowed"
// nor "clean" is known. The remedy is the same PATH decision as a
// proven shadow, minus the certainty — the message says which.
func unreadWarning(name string, unread []string) string {
	return fmt.Sprintf("%s: probe budget exhausted before reading candidate(s) %s; whether a working binary sits behind them is undetermined — remove same-named binaries that hang or answer slowly, or move their directories after the real one on PATH",
		name, strings.Join(unread, ", "))
}

// probeErrorSummary flattens a probe error to one line for a warning. The
// verifier's ProbeError is "command failed with exit code 2" plus the cause
// on a second line; the cause is the actionable half, so both are kept and
// joined rather than truncating to the first line.
func probeErrorSummary(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "\n", ": "))
}

// selectTools returns the named tools, or the whole catalog when args is
// empty.
//
// An unknown name is a usage error rather than a skipped row: `aes verify
// ripgreep` should say the name is wrong, not quietly verify nothing and
// exit 0.
func selectTools(c *catalog.Catalog, args []string) ([]*manifest.Tool, error) {
	if len(args) == 0 {
		return c.All(), nil
	}
	out := make([]*manifest.Tool, 0, len(args))
	for _, name := range args {
		t, ok := c.ByName(name)
		if !ok {
			return nil, usagef("no tool named %q", name)
		}
		out = append(out, t)
	}
	return out, nil
}

// openState opens state.json.
//
// A missing file is not an error — a first run on a clean machine has nothing
// installed. A *corrupt* file is, and Open returns one: reading it as an
// empty state is what makes aes reinstall everything on the machine (I9).
func openState(app *App) (*state.Store, error) {
	return state.Open(filepath.Join(app.Home, "state.json"))
}

// toolScope is the resolved tool set verify and doctor judge, with
// how the scope was named. The naming matters beyond the set itself:
// doctor's bare scope additionally judges tracked tools (drift is
// only meaningful for tools aes recorded), while an explicit scope
// asserts exactly what was named — bootstrap phase 6 depends on the
// explicit form never widening.
type toolScope struct {
	Tools []*manifest.Tool
	// Scoped is false only under --all: every other spelling judges
	// a selection, including the bare default.
	Scoped bool
	// Explicit records that the caller named the scope (positional
	// names, --only/--exclude, or --default), as opposed to the bare
	// default. Doctor widens only the bare form.
	Explicit bool
	// All records the whole-catalog audit spelling.
	All bool
}

// scopedTools resolves the tool set verify and doctor operate on.
//
// The spellings, one meaning each:
//
//   - positional names: exactly those tools (the historical verify
//     behaviour), minus any --exclude names;
//   - --only/--exclude: the same selection setup resolves — named tools
//     plus their dependencies, or the default set minus exclusions.
//     Bootstrap phase 6 asserts exactly what the setup run installed,
//     and the two must agree on what "the selection" is;
//   - --default: the platform's default setup selection, named
//     explicitly (phase 6's spelling when setup ran bare);
//   - --all: the whole applicable catalog, the audit spelling;
//   - neither: the platform's default setup selection — what
//     `aes setup` with no flags installs on this host. Verify is the
//     gate on the environment setup promises, so its bare scope is
//     that promise, not every manifest in the catalog: tools setup
//     correctly does not install here (unproven on this platform,
//     default:false, tested:false) are not missing, they are out of
//     scope. Judging the whole catalog by default made the
//     one-command exit 6 on a machine where setup had installed
//     its entire selection perfectly (retest C-2).
//
// Combining spellings is a usage error: two ways to name the scope in
// one invocation is how a CI gate ends up asserting less than its
// author thinks. Excluding a positionally named tool is the same
// contradiction setup rejects.
func scopedTools(rc *runContext, extra any, args []string) (toolScope, error) {
	var only, exclude []string
	if rc.Flags != nil {
		only, exclude = rc.Flags.Only, rc.Flags.Exclude
	}
	sf, _ := extra.(*scopeFlags)
	if sf == nil {
		sf = &scopeFlags{}
	}
	if sf.All && sf.Default {
		return toolScope{}, usagef("--all and --default both given; pick one way to name the scope")
	}
	if sf.All && (len(args) > 0 || len(only) > 0 || len(exclude) > 0) {
		return toolScope{}, usagef("--all audits the whole catalog and cannot be combined with tool names, --only, or --exclude")
	}
	if sf.Default && (len(args) > 0 || len(only) > 0 || len(exclude) > 0) {
		return toolScope{}, usagef("--default names the default selection and cannot be combined with tool names, --only, or --exclude")
	}
	if len(args) > 0 && len(only) > 0 {
		return toolScope{}, usagef("tool names and --only both given; pick one way to name the scope")
	}
	if sf.All {
		tools, err := applicable(rc.Catalog, rc.Host, nil)
		return toolScope{Tools: tools, All: true}, err
	}
	if len(args) > 0 {
		tools, err := applicable(rc.Catalog, rc.Host, args)
		if err != nil {
			return toolScope{}, err
		}
		excluded := make(map[string]bool, len(exclude))
		for _, name := range exclude {
			if _, ok := rc.Catalog.ByName(name); !ok {
				return toolScope{}, usagef("no tool named %q", name)
			}
			excluded[name] = true
		}
		out := make([]*manifest.Tool, 0, len(tools))
		for _, t := range tools {
			if excluded[t.Name] {
				return toolScope{}, usagef("tool %q is both named and excluded", t.Name)
			}
			out = append(out, t)
		}
		return toolScope{Tools: out, Scoped: true, Explicit: true}, nil
	}
	// --only/--exclude, --default, and the bare form all resolve
	// through the same selection setup uses: rc.actions() with no
	// Only is the default selection, proven-filtered for this host.
	actions, err := rc.actions()
	if err != nil {
		return toolScope{}, err
	}
	out := make([]*manifest.Tool, 0, len(actions))
	for _, a := range actions {
		if t, ok := rc.Catalog.ByName(a.Tool); ok && rc.Host.Supports(t) {
			out = append(out, t)
		}
	}
	return toolScope{Tools: out, Scoped: true, Explicit: sf.Default || len(only) > 0 || len(exclude) > 0}, nil
}

// toolNames names a resolved tool set for JSON scope reporting.
func toolNames(tools []*manifest.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Name)
	}
	return names
}

// applicable returns the tools that declare an install recipe for this host.
//
// Unsupported platform is a skip, not a failure (I12): the catalog is shared
// across platforms, so "not here" is the normal case for any given tool.
func applicable(c *catalog.Catalog, h *platform.Host, args []string) ([]*manifest.Tool, error) {
	tools, err := selectTools(c, args)
	if err != nil {
		return nil, err
	}
	out := make([]*manifest.Tool, 0, len(tools))
	for _, t := range tools {
		if h.Supports(t) {
			out = append(out, t)
		}
	}
	return out, nil
}

func runList(ctx context.Context, app *App, f *Flags, extra any, args []string) error {
	rc, err := app.resolve(f)
	if err != nil {
		return err
	}
	st, err := openState(app)
	if err != nil {
		return err
	}
	tools, err := applicable(rc.Catalog, rc.Host, args)
	if err != nil {
		return err
	}

	// The same strategy directories verify puts on PATH: list derives its
	// statuses from the same verifier, and a list that cannot find what
	// verify finds reports a working environment as missing.
	restores := binOnPathForStrategies(app, strategiesOf(rc, tools))
	defer func() {
		for i := len(restores) - 1; i >= 0; i-- {
			restores[i]()
		}
	}()

	rows := make([]toolReport, 0, len(tools))
	for _, t := range tools {
		rows = append(rows, report(t, st, rc.target()))
	}

	if f.JSON {
		return writeJSON(app.Out, listOutput{Tools: rows, Catalog: rc.CatalogSource, CatalogNote: rc.CatalogNote})
	}
	if len(rows) == 0 {
		fmt.Fprintln(app.Out, "no tools apply to this platform")
		return nil
	}

	cells := make([][]string, 0, len(rows))
	for _, r := range rows {
		cells = append(cells, []string{r.Name, r.Category, r.Status, orDash(r.Version), r.Path})
	}
	return table(app.Out, []string{"NAME", "CATEGORY", "STATUS", "VERSION", "PATH"}, cells)
}

// verifyFailure classifies the tools that are not in a good state, so a CI
// consumer can tell the classes apart: a stale tool needs a version bump, a
// missing one needs an install.
type verifyFailure struct {
	Stale   []string
	Missing []string
	// Unknown is present with an undeterminable version. It is reported and
	// is deliberately NOT a failure: a flaky version command must not fail
	// CI, or setup's "one command runs to completion" promise breaks.
	Unknown []string
}

func (e *verifyFailure) Error() string {
	parts := make([]string, 0, 3)
	if len(e.Missing) > 0 {
		parts = append(parts, "missing: "+strings.Join(e.Missing, ", "))
	}
	if len(e.Stale) > 0 {
		parts = append(parts, "stale: "+strings.Join(e.Stale, ", "))
	}
	if len(e.Unknown) > 0 {
		parts = append(parts, "version undeterminable: "+strings.Join(e.Unknown, ", "))
	}
	return strings.Join(parts, "; ")
}

func runVerify(ctx context.Context, app *App, f *Flags, extra any, args []string) error {
	rc, err := app.resolve(f)
	if err != nil {
		return err
	}
	st, err := openState(app)
	if err != nil {
		return err
	}
	scope, err := scopedTools(rc, extra, args)
	if err != nil {
		return err
	}
	tools, scoped := scope.Tools, scope.Scoped

	// Every directory the tools under test may have been installed into goes
	// on PATH, not only $AES_HOME/bin.
	//
	// Verify is a separate process from the setup that installed the tool, so
	// it cannot rely on that run's PATH. It has to reconstruct the question
	// "where could this strategy have put the binary" from the strategies the
	// tools declare — which is the same registry call envgen and setup make.
	//
	// Measured 2026-10-23 on the darwin proof: after setup learned to put a
	// go-install tool's directory on PATH, install passed and verification of
	// the same tool still reported "missing", because this line looked only
	// in $AES_HOME/bin. Fixing half the pair moves a failure, it does not
	// remove it.
	restores := binOnPathForStrategies(app, strategiesOf(rc, tools))
	defer func() {
		for i := len(restores) - 1; i >= 0; i-- {
			restores[i]()
		}
	}()

	rows := make([]toolReport, 0, len(tools))
	failure := &verifyFailure{}
	for _, t := range tools {
		r := report(t, st, rc.target())
		rows = append(rows, r)
		switch verifier.Status(r.Status) {
		case verifier.StatusMissing:
			failure.Missing = append(failure.Missing, r.Name)
		case verifier.StatusStale:
			failure.Stale = append(failure.Stale, r.Name)
		case verifier.StatusUnknown:
			failure.Unknown = append(failure.Unknown, r.Name)
		}
	}

	if f.JSON {
		out := listOutput{Tools: rows, Catalog: rc.CatalogSource, CatalogNote: rc.CatalogNote, Scoped: scoped, Scope: toolNames(tools)}
		if len(failure.Missing) > 0 || len(failure.Stale) > 0 {
			// The error travels inside the document, not after it: stdout
			// must stay a single parseable value, and a CI consumer needs
			// to know which tool failed as much as it needs the rows.
			gate := &verifyGateError{failure: failure}
			out.Error = newErrorPayload(gate.Error(), ExitVerifyFailed)
		}
		if err := writeJSON(app.Out, out); err != nil {
			return err
		}
	} else if len(rows) > 0 {
		cells := make([][]string, 0, len(rows))
		for _, r := range rows {
			cells = append(cells, []string{r.Name, r.Status, orDash(r.Version), r.Path})
		}
		if err := table(app.Out, []string{"NAME", "STATUS", "VERSION", "PATH"}, cells); err != nil {
			return err
		}
	}

	for _, name := range failure.Unknown {
		fmt.Fprintf(app.Err, "aes: warning: %s declares a minimum but its version could not be read\n", name)
	}
	// A shadowed tool verifies, so it is not a failure — but the name still
	// resolves to the impostor in a shell that has not sourced env.sh, and
	// a silent ok would leave the user running a different program than the
	// one this command just verified.
	for _, r := range rows {
		if r.ShadowedBy != "" {
			fmt.Fprintf(app.Err, "aes: warning: %s\n", shadowWarning(r.Name, r.ShadowedBy, r.ShadowedProbeError, r.Path, r.Version))
		}
		if len(r.UnreadCandidates) > 0 {
			fmt.Fprintf(app.Err, "aes: warning: %s\n", unreadWarning(r.Name, r.UnreadCandidates))
		}
		for _, c := range r.Companions {
			if c.ShadowedBy != "" {
				fmt.Fprintf(app.Err, "aes: warning: %s\n", shadowWarning(r.Name+" companion "+c.Name, c.ShadowedBy, c.ShadowedProbeError, c.Path, c.Version))
			}
			if len(c.UnreadCandidates) > 0 {
				fmt.Fprintf(app.Err, "aes: warning: %s\n", unreadWarning(r.Name+" companion "+c.Name, c.UnreadCandidates))
			}
		}
	}
	if len(failure.Missing) > 0 || len(failure.Stale) > 0 {
		return &verifyGateError{failure: failure}
	}
	return nil
}

// verifyGateError makes a non-ok verification exit 6, distinct from the code
// for a broken tool or a bad invocation, so `aes verify` works as a CI gate.
type verifyGateError struct{ failure *verifyFailure }

func (e *verifyGateError) Error() string {
	return fmt.Sprintf("verification failed (%s)", e.failure.Error())
}

func (e *verifyGateError) ExitCode() int { return ExitVerifyFailed }

// driftKind classifies a state-versus-reality disagreement.
type driftKind string

const (
	driftNone      driftKind = ""
	driftDrifted   driftKind = "drifted"   // state says installed, binary is gone
	driftOutdated  driftKind = "outdated"  // state says installed, below declared min
	driftUnmanaged driftKind = "unmanaged" // present, but aes does not track it
	// driftShadowed is a tool aes verified whose name is aliased to something
	// else in the user's shell rc. The binary is real and the check passed;
	// what the user's shell runs is not it.
	driftShadowed driftKind = "shadowed"
	// driftPathShadowed is a tool whose name resolves on PATH to a binary
	// that does not answer the version probe, while a later same-named
	// binary does. Distinct from driftShadowed because the remedy is a PATH
	// decision, not an rc edit.
	driftPathShadowed driftKind = "path-shadowed"
	// driftUnknown is a present tool with a declared minimum whose version
	// could not be read. The spec makes this a doctor anomaly: setup treats
	// it as a warning so one flaky probe cannot block the run, and doctor is
	// where it stays visible.
	driftUnknown driftKind = "unknown"
	// driftEnvNotLinked is env.sh written by aes but sourced by no shell
	// startup file: every tool can verify while a new terminal finds
	// none of them. An error, because "setup finished" is false in the
	// only sense the user experiences.
	driftEnvNotLinked driftKind = "env-not-linked"
	// driftPartialInstall is the trace of a setup run that never
	// finished: binaries aes installed into its own bin directory,
	// while the run's finalization — the state record, env.sh — never
	// landed (a SIGTERM mid-run is the measured shape). Its own kind,
	// not env-not-linked: that kind means env.sh exists and wants
	// linking (`aes env --write --link-shell`), while a partial
	// install means the run itself wants finishing (`aes setup`), and
	// a consumer deciding between the two remedies must be able to
	// tell the states apart.
	driftPartialInstall driftKind = "partial-install"
)

// finding is one line of `aes doctor` output.
type finding struct {
	// Severity is "error", "warning", or "info". Only errors make the
	// command fail; the rest report on a healthy machine without turning it
	// red.
	Severity string    `json:"severity"`
	Kind     driftKind `json:"kind,omitempty"`
	Tool     string    `json:"tool,omitempty"`
	Message  string    `json:"message"`
}

// doctorReport is the whole `aes doctor` result.
type doctorReport struct {
	Findings []finding `json:"findings"`
	OK       bool      `json:"ok"`
	// Scoped/Scope mirror verify's: a scoped doctor asserts the health
	// of one selection (bootstrap phase 6), and the envelope says so.
	Scoped      bool          `json:"scoped,omitempty"`
	Scope       []string      `json:"scope,omitempty"`
	CatalogNote string        `json:"catalog_note,omitempty"`
	Error       *errorPayload `json:"error,omitempty"`
}

func runDoctor(ctx context.Context, app *App, f *Flags, extra any, args []string) error {
	rc, err := app.resolve(f)
	if err != nil {
		return err
	}
	st, err := openState(app)
	if err != nil {
		return err
	}

	rep := doctorReport{OK: true, CatalogNote: rc.CatalogNote}
	add := func(sev string, kind driftKind, tool, msg string) {
		rep.Findings = append(rep.Findings, finding{Severity: sev, Kind: kind, Tool: tool, Message: msg})
		if sev == "error" {
			rep.OK = false
		}
	}

	// Doctor judges the same scopes verify does, with one widening
	// on the bare form: drift is a disagreement between state and
	// reality, so a tool aes recorded installing is doctor's
	// business even when it is outside the default selection (an
	// explicit `setup --only pi` must not become invisible to the
	// bare doctor). An explicit scope (--only/--exclude/names/
	// --default, bootstrap phase 6) asserts exactly what was named
	// and never widens; --all judges the whole catalog.
	//
	// Either way doctor needs the same strategy directories on PATH
	// that verify reconstructs — without them it reports
	// go/npm/cargo tools as missing on a healthy machine, and its
	// drift findings would be about doctor's own search path.
	ts, err := scopedTools(rc, extra, args)
	if err != nil {
		return err
	}
	supported := ts.Tools
	rep.Scoped = ts.Scoped
	if !ts.Explicit && !ts.All {
		// Bare doctor: default selection plus every tracked
		// applicable tool, in catalog order after the selection.
		inScope := make(map[string]bool, len(supported))
		for _, t := range supported {
			inScope[t.Name] = true
		}
		for _, t := range rc.Catalog.All() {
			if inScope[t.Name] || !rc.Host.Supports(t) {
				continue
			}
			if _, tracked := st.Get(t.Name); tracked {
				supported = append(supported, t)
			}
		}
	}
	rep.Scope = toolNames(supported)
	// Alias findings follow the explicit scope only. On the bare and
	// --all forms doctor reports on the machine, and an alias
	// shadowing any verified tool is a machine fact worth a warning
	// whether or not the tool is in the default selection.
	var scope map[string]bool
	if ts.Explicit {
		scope = make(map[string]bool, len(supported))
		for _, name := range rep.Scope {
			scope[name] = true
		}
	}
	// The partial-install scan covers every applicable tool on the
	// bare and --all forms: an interrupted run's leftovers are a
	// fact about the machine, not about the selection, and a bare
	// doctor that only looked inside the default selection would
	// call an interrupted `--only` run healthy. An explicit scope
	// keeps the scan inside what was named (phase 6 asserts its
	// selection, not the machine's whole history).
	scanTools := supported
	if !ts.Explicit {
		all, err := applicable(rc.Catalog, rc.Host, nil)
		if err != nil {
			return err
		}
		scanTools = all
	}
	restores := binOnPathForStrategies(app, strategiesOf(rc, scanTools))
	defer func() {
		for i := len(restores) - 1; i >= 0; i-- {
			restores[i]()
		}
	}()
	reports := make(map[string]toolReport, len(scanTools))
	for _, t := range scanTools {
		reports[t.Name] = report(t, st, rc.target())
	}

	var aesBinTools, untrackedAESBin []string
	for _, t := range scanTools {
		r := reports[t.Name]
		if doctorPathUnderAESBin(app, r.Path) {
			aesBinTools = append(aesBinTools, r.Name)
			if !r.Installed {
				untrackedAESBin = append(untrackedAESBin, r.Name)
			}
		}
	}
	for _, t := range supported {
		r := reports[t.Name]
		// A binary resolving into AES's own bin directory is aes's
		// doing — no other installer writes there — so it is evidence
		// about aes runs, not about the user's own installs. The
		// partial-install collection above already recorded it.
		underAESBin := doctorPathUnderAESBin(app, r.Path)
		switch {
		case r.Installed && verifier.Status(r.Status) == verifier.StatusMissing:
			// The signature of drift: state remembers a tool whose binary
			// is gone. --force is the repair.
			add("error", driftDrifted, r.Name,
				"state records it as installed but the binary does not resolve; run: aes setup --force")
		case r.Installed && verifier.Status(r.Status) == verifier.StatusStale:
			add("warning", driftOutdated, r.Name, "installed but below the declared minimum")
		case !r.Installed && verifier.Status(r.Status) == verifier.StatusOK && !underAESBin:
			// Informational, not an error: a tool the user installed some
			// other way is not a broken machine. The AES-bin case is
			// excluded: aes put that binary there, so "not tracked" is
			// a run that never finished recording it — the
			// partial-install error below, not a shrug.
			add("info", driftUnmanaged, r.Name, "present on this machine but not tracked by aes")
		}
		// Independent of the drift switch: a shadowed tool can be installed
		// and current, and the shadow is still the reason a plain shell runs
		// a different program than the one aes verified. A warning, not an
		// error — the AES environment works; the name resolution outside it
		// is the user's PATH decision to make.
		if r.ShadowedBy != "" {
			add("warning", driftPathShadowed, r.Name,
				shadowWarning(r.Name, r.ShadowedBy, r.ShadowedProbeError, r.Path, r.Version))
		}
		if len(r.UnreadCandidates) > 0 {
			add("warning", driftUnknown, r.Name, unreadWarning(r.Name, r.UnreadCandidates))
		}
		// The primary's unknown finding fires only when the primary
		// itself went unread (its Version is empty exactly then). A
		// tool unknown solely through a companion gets the companion
		// finding below, naming the binary that actually failed.
		if verifier.Status(r.Status) == verifier.StatusUnknown && r.Version == "" {
			msg := "declares a minimum but its version could not be read"
			if s := probeErrorSummary(r.ProbeError); s != "" {
				msg += " (" + s + ")"
			}
			add("warning", driftUnknown, r.Name, msg)
		}
		// Companion findings mirror the primary's, per binary: a
		// shadowed or unreadable companion is invisible in the tool's
		// aggregate status alone, and the remedy names the companion.
		for _, c := range r.Companions {
			if c.ShadowedBy != "" {
				add("warning", driftPathShadowed, r.Name,
					shadowWarning(r.Name+" companion "+c.Name, c.ShadowedBy, c.ShadowedProbeError, c.Path, c.Version))
			}
			if len(c.UnreadCandidates) > 0 {
				add("warning", driftUnknown, r.Name, unreadWarning(r.Name+" companion "+c.Name, c.UnreadCandidates))
			}
			if verifier.Status(c.Status) == verifier.StatusUnknown {
				msg := fmt.Sprintf("companion %s declares a probe but its version could not be read", c.Name)
				if s := probeErrorSummary(c.ProbeError); s != "" {
					msg += " (" + s + ")"
				}
				add("warning", driftUnknown, r.Name, msg)
			}
			if r.Installed && verifier.Status(c.Status) == verifier.StatusStale {
				add("warning", driftOutdated, r.Name,
					fmt.Sprintf("companion %s is installed but below its declared minimum", c.Name))
			}
		}
	}
	// On the bare and --all forms, present-but-untracked tools
	// outside the judged scope still earn their unmanaged info:
	// doctor reports the machine's health, and a tool the user
	// installed another way is part of that picture. It is info,
	// never an error — the gate stays the judged scope. An explicit
	// scope asserts its selection and stays silent about the rest.
	if !ts.Explicit {
		judged := make(map[string]bool, len(supported))
		for _, t := range supported {
			judged[t.Name] = true
		}
		for _, t := range scanTools {
			if judged[t.Name] {
				continue
			}
			r := reports[t.Name]
			if !r.Installed && verifier.Status(r.Status) == verifier.StatusOK && !doctorPathUnderAESBin(app, r.Path) {
				add("info", driftUnmanaged, r.Name, "present on this machine but not tracked by aes")
			}
		}
	}
	addPartialInstallFindings(app, aesBinTools, untrackedAESBin, add)
	addEnvFindings(app, rc, add)
	addAliasFindings(app, rc, st, scope, add)

	if f.JSON {
		if !rep.OK {
			rep.Error = newErrorPayload("environment has problems", ExitVerifyFailed)
		}
		if err := writeJSON(app.Out, rep); err != nil {
			return err
		}
	} else {
		if len(rep.Findings) == 0 {
			fmt.Fprintln(app.Out, "no problems found")
		}
		for _, fi := range rep.Findings {
			label := string(fi.Kind)
			if fi.Tool != "" {
				label = fi.Tool
			}
			fmt.Fprintf(app.Out, "%-7s %-11s %s\n", fi.Severity, label, fi.Message)
		}
	}

	if !rep.OK {
		return &doctorError{n: countErrors(rep.Findings)}
	}
	return nil
}

func countErrors(findings []finding) int {
	n := 0
	for _, f := range findings {
		if f.Severity == "error" {
			n++
		}
	}
	return n
}

// doctorError makes an unhealthy environment exit 6.
//
// Doctor reports and never fixes. There is no --fix in the MVP, and that is
// deliberate: a self-fixing doctor makes changes the user cannot see, which
// is the opposite of what a diagnostic is for.
type doctorError struct{ n int }

func (e *doctorError) Error() string {
	return fmt.Sprintf("%d problem(s) found; drifted tools are repaired with 'aes setup --force'", e.n)
}

func (e *doctorError) ExitCode() int { return ExitVerifyFailed }

// addEnvFindings reports environment-level problems that belong to no single
// tool.
func addEnvFindings(app *App, rc *runContext, add func(string, driftKind, string, string)) {
	binDir := filepath.Join(app.Home, "bin")
	if !pathContains(os.Getenv("PATH"), binDir) {
		add("warning", driftNone, "", fmt.Sprintf(
			"PATH does not contain %s; run: aes env --write", binDir))
	}
	addEnvLinkFindings(app, add)

	// A tool whose install strategy needs a package manager that is not here
	// cannot be installed. Reporting it up front beats failing mid-setup.
	if rc.Host.Manager == "" {
		switch rc.Host.OS {
		case platform.OSDarwin:
			add("warning", driftNone, "", "no Homebrew installation found; package-managed tools cannot be installed")
		case platform.OSLinux:
			add("warning", driftNone, "", "apt-get not found; package-managed tools cannot be installed")
		}
	}

}

// addPartialInstallFindings reports the trace of a setup run that
// never finished: binaries in AES's own bin directory whose run never
// reached its finalization.
//
// Two gaps, one finding each — they are distinct facts with the same
// remedy, and either can occur without the other:
//
//   - env.sh does not exist at all, while AES binaries do: the run
//     installed tools and died before the env step, so a new terminal
//     finds none of them.
//   - state does not record a tool whose binary sits in the AES bin:
//     the run died before the state save, so aes disowns its own
//     install (and, before this check, doctor called it "unmanaged"
//     info on a healthy machine).
//
// Both are errors. The machine carries aes's work without aes's
// finishing steps, and "setup finished" is false. The remedy is
// `aes setup`, which adopts the binaries it finds and completes the
// steps the interrupted run skipped.
//
// A machine with no AES binaries gets neither finding: never having
// run aes is not a partial install, and the PATH warning in
// addEnvFindings already covers the fresh machine. The tool lists
// are scoped by construction — runDoctor collects them over the
// selection it judged — so a scoped doctor stays silent about
// leftovers outside its scope.
func addPartialInstallFindings(app *App, aesBinTools, untracked []string, add func(string, driftKind, string, string)) {
	if len(aesBinTools) == 0 {
		return
	}
	binDir := filepath.Join(app.Home, "bin")
	envPath := filepath.Join(app.Home, "env.sh")
	if _, err := os.Stat(envPath); os.IsNotExist(err) {
		add("error", driftPartialInstall, "", fmt.Sprintf(
			"an earlier setup run did not finish: %d tool(s) (%s) have binaries in %s but %s does not exist; run: aes setup",
			len(aesBinTools), partialToolList(aesBinTools), binDir, envPath))
	}
	if len(untracked) > 0 {
		add("error", driftPartialInstall, "", fmt.Sprintf(
			"an earlier setup run did not finish: %d tool(s) (%s) have binaries in %s that aes state does not track; run: aes setup to adopt them and finish",
			len(untracked), partialToolList(untracked), binDir))
	}
}

// partialToolList names the tools in a partial-install finding,
// capped: an interrupted full run can leave dozens of binaries, and
// the finding's job is to name the remedy, not to recite the catalog.
// The count in the message carries the total.
func partialToolList(names []string) string {
	const cap = 8
	sorted := append([]string(nil), names...)
	sort.Strings(sorted)
	if len(sorted) <= cap {
		return strings.Join(sorted, ", ")
	}
	return strings.Join(sorted[:cap], ", ") + fmt.Sprintf(", and %d more", len(sorted)-cap)
}

// doctorPathUnderAESBin reports whether p is a binary inside AES's
// own bin directory. It mirrors verifier.pathUnderAESBin, which is
// unexported: symlinks are resolved on both sides first (a relocated
// or symlinked AES_HOME must still match), and containment is a Rel
// test, never a string prefix — a prefix test would call
// ~/.aes/bin-old ours.
func doctorPathUnderAESBin(app *App, p string) bool {
	if p == "" {
		return false
	}
	binDir := filepath.Join(app.Home, "bin")
	if resolved, err := filepath.EvalSymlinks(binDir); err == nil {
		binDir = resolved
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	rel, err := filepath.Rel(binDir, p)
	return err == nil && rel != "." && rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// addEnvLinkFindings reports the gap between "env.sh is written" and "a
// new terminal can find the tools": env.sh on disk with the aes
// ownership header, but no shell startup file carrying the aes block.
//
// This is an error, not a warning. Every tool can verify while the
// environment is unusable from a fresh shell, and setup's promise is
// about the fresh shell. A partially linked pair (interactive rc
// linked, login rc not) is a warning: one of the two shell shapes
// works, and the remedy is the same command either way.
func addEnvLinkFindings(app *App, add func(string, driftKind, string, string)) {
	envPath := filepath.Join(app.Home, "env.sh")
	data, err := os.ReadFile(envPath)
	if err != nil {
		// No env.sh: there is no link to be missing. On a fresh
		// machine the PATH finding above is the whole story; with
		// AES binaries on disk, addPartialInstallFindings has
		// already named the interrupted run this absence belongs to.
		return
	}
	if !strings.HasPrefix(string(data), envgen.Header) {
		// Not ours. A foreign env.sh is the user's file; doctor does
		// not grade it.
		return
	}
	paths, err := shellRCPaths()
	if err != nil {
		add("warning", driftEnvNotLinked, "", fmt.Sprintf(
			"%s is written but aes cannot tell which shell startup file to link (%v); source it by hand: . %s",
			envPath, err, envPath))
		return
	}
	linked := 0
	for _, p := range paths {
		if b, rerr := os.ReadFile(p); rerr == nil && bytesContain(b, shellBlockStart) {
			linked++
		}
	}
	switch {
	case linked == 0:
		add("error", driftEnvNotLinked, "", fmt.Sprintf(
			"%s is written but no shell startup file sources it; a new terminal will not find aes tools. Run: aes env --write --link-shell",
			envPath))
	case linked < len(paths):
		add("warning", driftEnvNotLinked, "", fmt.Sprintf(
			"%s is linked from only some shell startup files; run: aes env --write --link-shell",
			envPath))
	}
}

// pathContains reports whether dir is an element of the PATH value.
//
// It compares whole elements. A substring test would report
// /home/u/.aes/bin as present when only /home/u/.aes/bin-old is on PATH —
// exactly the kind of false all-clear a diagnostic must not give.
func pathContains(pathValue, dir string) bool {
	if dir == "" {
		return false
	}
	for _, elem := range filepath.SplitList(pathValue) {
		if elem == dir {
			return true
		}
	}
	return false
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// envFlags are the flags specific to `aes env`.
type envFlags struct {
	Write     bool
	LinkShell bool
}

func registerEnvFlags(fs *flag.FlagSet) any {
	e := &envFlags{}
	fs.BoolVar(&e.Write, "write", false, "write ~/.aes/env.sh atomically")
	fs.BoolVar(&e.LinkShell, "link-shell", false, "also append a sourced block to the shell rc, after backing it up")
	return e
}

func runEnv(ctx context.Context, app *App, f *Flags, extra any, args []string) error {
	e, _ := extra.(*envFlags)
	if e == nil {
		e = &envFlags{}
	}

	// --link-shell modifies the user's shell startup, so it is never
	// implied: it requires --write too, and the pair is checked before any
	// file is touched.
	if e.LinkShell && !e.Write {
		return usagef("--link-shell requires --write: there is nothing to source otherwise")
	}
	if e.LinkShell && f.DryRun {
		return usagef("--link-shell cannot be combined with --dry-run: it would modify the shell rc")
	}

	rc, err := app.resolve(f)
	if err != nil {
		return err
	}
	tools, err := trackedTools(app, rc)
	if err != nil {
		return err
	}
	envTools := make([]envgen.Tool, 0, len(tools))
	for _, t := range tools {
		envTools = append(envTools, envgen.Tool{
			Name:        t.Name,
			Strategy:    strategyFor(rc, t),
			Aliases:     t.Aliases,
			PluginEntry: pluginEntryFor(rc, t),
		})
	}

	// env.sh is written into AES_HOME and describes AES_HOME. Passing the
	// user's home here — which is what this used to do — made the generated
	// file name a directory that only exists in the default configuration.
	home := app.Home
	envPath := filepath.Join(app.Home, "env.sh")

	if !e.Write {
		content, err := envgen.Generate(envTools, home)
		if err != nil {
			return err
		}
		_, err = app.Out.Write(content)
		return err
	}

	if err := envgen.Write(envPath, envTools, home); err != nil {
		return err
	}
	fmt.Fprintf(app.Err, "aes: wrote %s\n", envPath)

	// aliases.sh is written with env.sh, never separately: a user who runs
	// `aes env --write` to refresh their PATH must not be left with a
	// shortcuts file from an older run.
	aliasesPath := filepath.Join(app.Home, envgen.AliasesFileName)
	if err := envgen.WriteAliases(aliasesPath, envTools); err != nil {
		return err
	}
	fmt.Fprintf(app.Err, "aes: wrote %s\n", aliasesPath)

	if e.LinkShell {
		_, err := linkShellRC(app, envPath)
		return err
	}
	return nil
}

// strategyFor reports the strategy a tool would install with on this host,
// which is what selects its PATH destination.
// strategiesOf returns the distinct install strategies for a set of tools.
//
// Verify knows the tools but has no actions — it installs nothing — so it
// asks the manifests, through the same host lookup the resolver uses, which
// strategies are in play.
func strategiesOf(rc *runContext, tools []*manifest.Tool) []string {
	seen := make(map[string]bool, len(tools))
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		s := strategyFor(rc, t)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// pluginEntryFor is the shell-plugin entry filename for this host, or ""
// for every other strategy.
func pluginEntryFor(rc *runContext, t *manifest.Tool) string {
	target, ok := rc.Host.Target(t)
	if !ok || target.Strategy != manifest.StrategyShellPlugin {
		return ""
	}
	return target.Entry
}

func strategyFor(rc *runContext, t *manifest.Tool) string {
	target, ok := rc.Host.Target(t)
	if !ok {
		return ""
	}
	return target.Strategy
}

// trackedTools returns the catalog tools aes is tracking, sorted by name.
func trackedTools(app *App, rc *runContext) ([]*manifest.Tool, error) {
	st, err := openState(app)
	if err != nil {
		return nil, err
	}
	installed := st.Installed()
	out := make([]*manifest.Tool, 0, len(installed))
	for name := range installed {
		if t, ok := rc.Catalog.ByName(name); ok {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// shellBlockStart and shellBlockEnd delimit what aes owns inside a shell rc.
// The rc is only ever modified between them; everything outside is the
// user's and stays byte-identical.
const (
	shellBlockStart = "# >>> aes env >>>"
	shellBlockEnd   = "# <<< aes env <<<"
)

// linkShellRC appends the sourced block to every startup file the
// user's shell reads: the interactive rc AND the login rc.
//
// Both, because they are read by different shells. An interactive
// shell reads .bashrc/.zshrc; a login shell — `bash -lc`, an SSH
// session, a terminal configured as login — reads .profile (or
// .bash_profile) / .zprofile instead, and on a bare HOME the profile
// does not source the rc. Linking only the rc left exactly that
// shell unable to find aes or anything it installed: setup reported
// success and the next login shell disagreed. Measured on a bare
// HOME: `env -i HOME=<home> bash -lc 'command -v aes'` found nothing.
//
// It returns the files linked, interactive first. Every file is
// attempted; the first error is returned alongside whatever did link,
// so a failure names itself without abandoning the rest.
func linkShellRC(app *App, envPath string) ([]string, error) {
	paths, err := shellRCPaths()
	if err != nil {
		return nil, err
	}
	var linked []string
	var firstErr error
	for _, rcPath := range paths {
		if err := linkOneRC(app, rcPath, envPath); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		linked = append(linked, rcPath)
	}
	return linked, firstErr
}

// linkOneRC appends the sourced block to one startup file.
//
// The order is the contract: back it up FIRST, check for an existing
// block, then append. A backup taken after the edit is not a backup.
// A file that does not exist yet is created with just the block: a
// bare HOME has no .profile, and the login shell needs one to read.
func linkOneRC(app *App, rcPath, envPath string) error {
	existing, err := os.ReadFile(rcPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("aes: read %s: %w", rcPath, err)
	}
	if bytesContain(existing, shellBlockStart) {
		// Idempotent: a second run must not append a duplicate block.
		fmt.Fprintf(app.Err, "aes: %s already sources aes env; nothing to do\n", rcPath)
		return nil
	}

	// A timestamped name, not a fixed one. A fixed backup path — which is
	// what this used to do, and what ACFS does for a second file — overwrites
	// the previous backup on every run, so the only copy of a user's rc that
	// survives is the one before the most recent link.
	backup := rcPath + ".aes-backup." + time.Now().UTC().Format("20060102T150405Z")
	if err := os.WriteFile(backup, existing, 0o600); err != nil {
		return fmt.Errorf("aes: back up %s: %w", rcPath, err)
	}
	fmt.Fprintf(app.Err, "aes: backed up %s to %s\n", rcPath, backup)

	f, err := os.OpenFile(rcPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("aes: open %s: %w", rcPath, err)
	}
	defer f.Close()

	// The aliases file sits beside env.sh, so the path is derived from it
	// rather than spelled twice: a second spelling is a second place to get
	// the name wrong.
	aliasesPath := filepath.Join(filepath.Dir(envPath), envgen.AliasesFileName)

	// The guards mean a deleted env.sh or aliases.sh leaves the shell working
	// rather than erroring on every command.
	block := fmt.Sprintf("\n%s\n[ -f %s ] && . %s\n[ -f %s ] && . %s\n%s\n",
		shellBlockStart,
		shellSingleQuote(envPath), shellSingleQuote(envPath),
		shellSingleQuote(aliasesPath), shellSingleQuote(aliasesPath),
		shellBlockEnd)
	if _, err := f.WriteString(block); err != nil {
		return fmt.Errorf("aes: write %s: %w", rcPath, err)
	}
	fmt.Fprintf(app.Err, "aes: %s now sources aes env (restore with: cp %s %s)\n",
		rcPath, backup, rcPath)
	return nil
}

// ErrUnsupportedShell marks the one shell-link failure that is not a
// setup failure: aes cannot tell which rc file to use and refuses to
// guess. The environment file still exists for the user to source by
// hand, so callers warn rather than fail the run.
var ErrUnsupportedShell = errors.New("unsupported shell")

// shellRCPaths returns the startup files aes links: the login
// shell's interactive rc and login rc first, then the other
// supported shell's pair (see the both-shells rationale below).
//
// For bash the login file is the first of .bash_profile, .bash_login,
// .profile that exists — bash reads exactly one of them, in that
// order, so writing to a later one would be writing to a file bash
// never opens. When none exists, .profile is created: it is the
// portable choice and the one a bare HOME's login shell will read.
// passwdPath is where loginShell and userHomeDir look up the
// account when the environment does not say. A variable so tests
// can point it at a fixture.
var passwdPath = "/etc/passwd"

// parsePasswd finds uid's entry in passwd-format data, returning
// its home directory and login shell.
func parsePasswd(data []byte, uid int) (home, shell string, ok bool) {
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) < 7 {
			continue
		}
		if fields[2] == strconv.Itoa(uid) {
			return fields[5], fields[6], true
		}
	}
	return "", "", false
}

// passwdEntry reads the current user's passwd entry, when it can.
func passwdEntry() (home, shell string, ok bool) {
	data, err := os.ReadFile(passwdPath)
	if err != nil {
		return "", "", false
	}
	return parsePasswd(data, os.Getuid())
}

// loginShell is the shell whose rc files aes links: $SHELL when the
// environment names one, else the account's login shell from
// /etc/passwd. `env -i` and cron-style invocations arrive with
// SHELL="" and the old code refused to link anything, warning
// "cannot tell which rc to use from SHELL=\"\"" on a machine whose
// shell was perfectly knowable (retest B-8). A non-empty
// unsupported SHELL (fish) still refuses: the user said which shell
// they use, and it is not one aes links.
func loginShell() string {
	if shell := os.Getenv("SHELL"); shell != "" {
		return shell
	}
	if _, shell, ok := passwdEntry(); ok {
		return shell
	}
	return ""
}

// userHomeDir is os.UserHomeDir with the same passwd fallback, for
// invocations where HOME is unset along with SHELL.
func userHomeDir() (string, error) {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home, nil
	}
	if home, _, ok := passwdEntry(); ok && home != "" {
		return home, nil
	}
	return "", fmt.Errorf("cannot determine home directory")
}

func shellRCPaths() ([]string, error) {
	home, err := userHomeDir()
	if err != nil {
		return nil, fmt.Errorf("aes: %w", err)
	}
	shell := loginShell()
	// Both supported shells are linked, login shell first — not only
	// the login shell. The catalog installs zsh (and bash) as part of
	// the environment, so a user whose account shell is bash and who
	// opens zsh after setup — the exact "terminal + zoxide" shape the
	// one command promises — must find the AES environment there too.
	// Linking only the login shell left that zsh nearly empty after a
	// successful setup (retest round 4, measured: aes/zoxide/starship/
	// atuin all missing in interactive zsh). The files are created if
	// absent, with the same backup + delimited-block protection as
	// the login shell's; a shell the user never opens costs two small
	// files, and if they install/open it later the environment is
	// already wired. Order matters to callers: paths[0] is the login
	// shell's interactive rc, paths[1] its login rc.
	zshRCs := []string{filepath.Join(home, ".zshrc"), filepath.Join(home, ".zprofile")}
	bashRCs := []string{filepath.Join(home, ".bashrc"), bashLoginRC(home)}
	switch {
	case strings.HasSuffix(shell, "zsh"):
		return append(zshRCs, bashRCs...), nil
	case strings.HasSuffix(shell, "bash"):
		return append(bashRCs, zshRCs...), nil
	default:
		// Refusing beats guessing: appending to the wrong rc breaks a shell
		// the user did not ask us to touch.
		return nil, fmt.Errorf("aes: cannot tell which rc to use from SHELL=%q; supported: bash, zsh: %w", shell, ErrUnsupportedShell)
	}
}

// bashLoginRC is the login startup file bash will actually read.
func bashLoginRC(home string) string {
	for _, name := range []string{".bash_profile", ".bash_login"} {
		path := filepath.Join(home, name)
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return filepath.Join(home, ".profile")
}

// freshShellSmoke starts a login shell with an empty environment and
// asks it to find aes: `env -i HOME=<home> <shell> -lc 'command -v
// aes'`. It is the assertion the whole link step exists to make true,
// checked the way a user experiences it — a new shell, nothing
// inherited.
//
// The check has two halves, because "aes not found" has two causes
// with different owners. If the AES bin directory is not on the fresh
// shell's PATH, the link is broken and the setup is not finished. If
// the directory IS on PATH but no aes binary sits in it, aes was
// never installed there (a developer running a build from elsewhere)
// and the PATH contract — the part setup owns — holds.
func freshShellSmoke(ctx context.Context, app *App) (bool, string) {
	shell := loginShell()
	base := filepath.Base(shell)
	if base != "bash" && base != "zsh" {
		return true, "unsupported shell; skipped"
	}
	home, err := userHomeDir()
	if err != nil {
		return false, fmt.Sprintf("cannot determine home directory: %v", err)
	}
	cmd := fmt.Sprintf("env -i HOME=%s %s -lc %s",
		exec.ShellQuote(home), exec.ShellQuote(shell),
		exec.ShellQuote("command -v aes; printf '\\nPATH=%s\\n' \"$PATH\""))
	res, err := exec.Run(ctx, cmd, exec.Options{Timeout: 15 * time.Second})
	out := res.Stdout
	aesBin := filepath.Join(app.Home, "bin")
	pathHasBin := strings.Contains(out, "PATH=") &&
		strings.Contains(strings.SplitN(out, "PATH=", 2)[1], aesBin)
	found := strings.Contains(out, filepath.Join(aesBin, "aes")) ||
		(err == nil && strings.TrimSpace(strings.SplitN(out, "\n", 2)[0]) != "")
	if !pathHasBin {
		return false, fmt.Sprintf("a fresh %s login shell does not have %s on PATH (output: %q)", base, aesBin, strings.TrimSpace(out))
	}
	if _, statErr := os.Stat(filepath.Join(aesBin, "aes")); statErr == nil && !found {
		return false, fmt.Sprintf("a fresh %s login shell cannot find aes although %s is on PATH (output: %q)", base, aesBin, strings.TrimSpace(out))
	}
	return true, ""
}

// shellRCPath returns the interactive rc file for the user's login
// shell. Callers that only report or inspect use this; linking uses
// shellRCPaths, because a login shell reads a different file.
func shellRCPath() (string, error) {
	paths, err := shellRCPaths()
	if err != nil {
		return "", err
	}
	return paths[0], nil
}

func bytesContain(haystack []byte, needle string) bool {
	return strings.Contains(string(haystack), needle)
}

// shellSingleQuote renders s as a single-quoted POSIX shell word.
//
// It delegates to exec.ShellQuote. It was a byte-identical copy in three
// packages, and a quoting fix applied to one would have left the other two
// generating differently-quoted shell that consumes the same env.sh and PATH
// values.
func shellSingleQuote(s string) string { return exec.ShellQuote(s) }
