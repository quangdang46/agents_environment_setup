package verifier

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/quangdang46/agents_environment_setup/internal/manifest"
)

func TestVerifyPlugin(t *testing.T) {
	home := t.TempDir()
	body := []byte("# plug\n")
	sum := sha256.Sum256(body)
	tool := &manifest.Tool{
		Name: "plug",
		Verify: &manifest.Verify{Plugin: &manifest.PluginVerify{
			Entry: "plug.zsh", EntrySHA256: hex.EncodeToString(sum[:]),
		}},
		Install: map[string]manifest.Target{"linux": {
			Strategy: manifest.StrategyShellPlugin, ReleaseTag: "v1.0",
		}},
	}
	tgt := Target{AESHome: home}
	if got := VerifyIn(tgt, tool); got.Status != StatusMissing {
		t.Fatalf("absent plugin = %s, want missing", got.Status)
	}
	dir := filepath.Join(home, "plugins", "plug")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plug.zsh"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	got := VerifyIn(tgt, tool)
	if got.Status != StatusOK || got.Version != "v1.0" {
		t.Fatalf("installed plugin = %+v, want ok v1.0", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "plug.zsh"), []byte("# tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := VerifyIn(tgt, tool); got.Status != StatusStale {
		t.Fatalf("tampered plugin = %s, want stale", got.Status)
	}
}
