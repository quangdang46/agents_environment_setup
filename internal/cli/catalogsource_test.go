package cli

import (
	"strings"
	"testing"

	"github.com/quangdang46/agents_environment_setup/internal/catalogsrc"
)

// --remote and --fixed are opposites; passing both is a usage error, checked
// before any command runs.
func TestRemoteAndFixedConflict(t *testing.T) {
	h := newHarness(t, [3]string{"demo", "utility", "go"})
	if code := h.run("list", "--remote", "--fixed"); code != ExitUsage {
		t.Fatalf("exit = %d, want %d (usage)\n%s", code, ExitUsage, h.stderr.String())
	}
	if !strings.Contains(h.stderr.String(), "contradict") {
		t.Errorf("error does not name the contradiction: %q", h.stderr.String())
	}
}

// The catalog source must be visible in the dry-run plan: a run against a
// fetched catalog is a different promise than one against the compiled-in
// copy.
func TestDryRunPlanNamesCatalogSource(t *testing.T) {
	h := newSetupHarness(t, toolSpec{name: "demo", category: "utility", provides: "demo"})
	code, sum := h.run(t, "--only", "demo", "--dry-run")
	if code != ExitOK {
		t.Fatalf("exit = %d\n%s", code, h.stderr.String())
	}
	if sum.CatalogSource != "override" {
		t.Errorf("summary catalog_source = %q, want override", sum.CatalogSource)
	}
	// The human plan goes to stderr under --json.
	if !strings.Contains(h.stderr.String(), "catalog: override") {
		t.Errorf("dry-run plan does not name the catalog source:\n%s", h.stderr.String())
	}
}

func TestCatalogModeFlagsBeatEnv(t *testing.T) {
	// catalogMode is the single place flags and AES_CATALOG_SOURCE meet;
	// a flag is a stronger statement than an environment.
	t.Setenv("AES_CATALOG_SOURCE", "embedded")
	if got := catalogMode(&Flags{}); got != catalogsrc.ModeEmbedded {
		t.Errorf("env embedded not honoured: %v", got)
	}
	if got := catalogMode(&Flags{Remote: true}); got != catalogsrc.ModeRemote {
		t.Errorf("--remote did not beat env: %v", got)
	}
	if got := catalogMode(&Flags{Fixed: true}); got != catalogsrc.ModeEmbedded {
		t.Errorf("--fixed: %v", got)
	}
	t.Setenv("AES_CATALOG_SOURCE", "nonsense")
	if got := catalogMode(&Flags{}); got != catalogsrc.ModeRemote {
		t.Errorf("unknown env value should fall back to remote, got %v", got)
	}
}
