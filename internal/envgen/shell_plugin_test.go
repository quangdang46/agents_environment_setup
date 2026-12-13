package envgen

import (
	"strings"
	"testing"

	"github.com/quangdang46/agents_environment_setup/internal/manifest"
)

func TestShellPluginsZshOnlyHighlightingLast(t *testing.T) {
	tools := []Tool{
		{Name: "atuin", Strategy: manifest.StrategyGithubRelease},
		{Name: "zsh-syntax-highlighting", Strategy: manifest.StrategyShellPlugin, PluginEntry: "zsh-syntax-highlighting.zsh"},
		{Name: "zsh-autosuggestions", Strategy: manifest.StrategyShellPlugin, PluginEntry: "zsh-autosuggestions.zsh"},
	}
	out, err := Generate(tools, "/home/u/.aes")
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	atuin := strings.Index(s, "atuin init zsh")
	auto := strings.Index(s, "plugins/zsh-autosuggestions/zsh-autosuggestions.zsh")
	hl := strings.Index(s, "plugins/zsh-syntax-highlighting/zsh-syntax-highlighting.zsh")
	if atuin < 0 || auto < 0 || hl < 0 {
		t.Fatalf("missing wiring:\n%s", s)
	}
	if !(atuin < auto && auto < hl) {
		t.Fatalf("order atuin=%d autosuggestions=%d highlighting=%d, want atuin < autosuggestions < highlighting", atuin, auto, hl)
	}
	// Bash branch must not source zsh plugins.
	bash := s[strings.Index(s, "BASH_VERSION"):]
	if strings.Contains(bash, "plugins/") {
		t.Fatalf("bash branch sources zsh plugins:\n%s", bash)
	}
	if !strings.Contains(s, "[ -f '/home/u/.aes/plugins/zsh-autosuggestions/zsh-autosuggestions.zsh' ]") {
		t.Fatalf("plugin source not guarded:\n%s", s)
	}
}
