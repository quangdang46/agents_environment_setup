package installer

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/quangdang46/agents_environment_setup/internal/exec"
	"github.com/quangdang46/agents_environment_setup/internal/manifest"
)

// NewNPMInstaller returns the npm strategy, installing into the
// AES-owned prefix.
//
// A bare `npm install -g` writes into npm's global prefix — /usr on
// a distro node — which an unprivileged user cannot write. Every
// npm tool then fails with EACCES on a clean machine, measured in
// the retest (B-3): `mkdir /usr/lib/node_modules/wrangler` denied.
// The strategy is declared privilege-free, so it must write
// somewhere the user owns: the AES prefix, whose bin directory
// env.sh already puts on PATH. NPM_CONFIG_PREFIX carries that
// decision into npm, and Destination reports the same directory, so
// install, verify and env generation cannot disagree about where
// npm binaries live.
func NewNPMInstaller(prefix string) *Ecosystem {
	e := &Ecosystem{
		name:      manifest.StrategyNPM,
		Toolchain: "npm",
		Command: func(coord string) string {
			return "env NPM_CONFIG_PREFIX=" + exec.ShellQuote(prefix) + " npm install -g " + coord
		},
	}
	e.validate = func() error {
		if prefix == "" {
			return fmt.Errorf("strategy %s requires an AES-owned npm prefix; "+
				"installing into npm's global prefix would need privilege this strategy does not have",
				manifest.StrategyNPM)
		}
		return nil
	}
	e.binDir = func(context.Context) (string, error) {
		if prefix == "" {
			return "", fmt.Errorf("strategy %s has no AES-owned npm prefix to report", manifest.StrategyNPM)
		}
		return filepath.Join(prefix, "bin"), nil
	}
	return e
}
