package envgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quangdang46/agents_environment_setup/internal/manifest"
)

func integrationTools() []Tool {
	return []Tool{
		{Name: "zoxide", Strategy: manifest.StrategyGithubRelease},
		{Name: "starship", Strategy: manifest.StrategyGithubRelease},
		{Name: "fzf", Strategy: manifest.StrategyGithubRelease},
		{Name: "direnv", Strategy: manifest.StrategyPackage},
		{Name: "atuin", Strategy: manifest.StrategyGithubRelease},
	}
}

// Retest round 4 measured the gap this closes: after a full setup,
// `type z` was not found and the prompt was the shell default in both
// bash and zsh, because env.sh only set PATH and aliases. The init
// lines must be present for both shells, each guarded by command -v
// so a removed binary cannot break shell startup, inside an
// interactive-only, wire-once guard.
func TestGenerateWiresShellIntegration(t *testing.T) {
	t.Parallel()
	content, err := Generate(integrationTools(), "/home/u/.aes")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	s := string(content)
	for _, want := range []string{
		"case $- in",
		"__AES_SHELL_INTEGRATION",
		`[ -n "${ZSH_VERSION:-}" ]`,
		`[ -n "${BASH_VERSION:-}" ]`,
		`if command -v zoxide >/dev/null 2>&1; then eval "$(zoxide init zsh)"; fi`,
		`if command -v zoxide >/dev/null 2>&1; then eval "$(zoxide init bash)"; fi`,
		`eval "$(starship init zsh)"`,
		`eval "$(starship init bash)"`,
		`eval "$(fzf --zsh 2>/dev/null)"`,
		`eval "$(fzf --bash 2>/dev/null)"`,
		`eval "$(direnv hook zsh)"`,
		`eval "$(direnv hook bash)"`,
		`eval "$(atuin init zsh)"`,
		`eval "$(atuin init bash)"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("env.sh missing %q:\n%s", want, s)
		}
	}
	// atuin after fzf in both branches: both bind Ctrl-R, last wins,
	// and atuin is the history tool.
	for _, shell := range []string{"zsh", "bash"} {
		fzfAt := strings.Index(s, "fzf --"+shell)
		atuinAt := strings.Index(s, "atuin init "+shell)
		if fzfAt < 0 || atuinAt < 0 || atuinAt < fzfAt {
			t.Errorf("%s branch: atuin must be wired after fzf (fzf@%d atuin@%d)", shell, fzfAt, atuinAt)
		}
	}
	// Integration comes after PATH: command -v must see ~/.aes/bin.
	if strings.Index(s, "export PATH") > strings.Index(s, "zoxide init") {
		t.Errorf("integration wired before PATH is exported:\n%s", s)
	}
}

// Only installed tools are wired. env.sh describes this machine;
// wiring a tool aes did not install claims an environment that was
// never set up.
func TestGenerateWiresOnlyInstalledIntegrationTools(t *testing.T) {
	t.Parallel()
	content, err := Generate([]Tool{{Name: "rg", Strategy: manifest.StrategyGithubRelease}}, "/home/u/.aes")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if strings.Contains(string(content), "__AES_SHELL_INTEGRATION") {
		t.Errorf("no integration tools installed, but env.sh wires some:\n%s", content)
	}

	content, err = Generate([]Tool{{Name: "zoxide", Strategy: manifest.StrategyGithubRelease}}, "/home/u/.aes")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	s := string(content)
	if !strings.Contains(s, "zoxide init") || strings.Contains(s, "atuin init") || strings.Contains(s, "starship init") {
		t.Errorf("only zoxide installed, env.sh must wire only zoxide:\n%s", s)
	}
}

// Real-shell proof with stub binaries: an interactive bash and zsh
// that source env.sh get the init evaluated exactly once even when
// env.sh is sourced twice, and a non-interactive shell gets none of
// it. The stubs print a marker increment, standing in for the hook
// appends real zoxide/atuin/direnv perform.
func TestShellIntegrationRunsOnceInteractiveOnly(t *testing.T) {
	for _, shell := range []string{"bash", "zsh"} {
		t.Run(shell, func(t *testing.T) {
			if _, err := exec.LookPath(shell); err != nil {
				t.Skipf("no %s available", shell)
			}
			home := t.TempDir()
			aesHome := filepath.Join(home, ".aes")
			bin := filepath.Join(aesHome, "bin")
			if err := os.MkdirAll(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			stub := "#!/bin/sh\necho '__AES_STUB_COUNT=$(( ${__AES_STUB_COUNT:-0} + 1 ))'\n"
			for _, name := range []string{"zoxide", "starship", "fzf", "direnv", "atuin"} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(stub), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			envPath := filepath.Join(aesHome, "env.sh")
			if err := Write(envPath, integrationTools(), aesHome); err != nil {
				t.Fatalf("Write: %v", err)
			}

			run := func(args ...string) string {
				cmd := exec.Command(shell, args...)
				cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "TERM=dumb"}
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%s %v: %v\n%s", shell, args, err, out)
				}
				return string(out)
			}
			script := ". " + envPath + "; . " + envPath + `; printf 'count=%s' "${__AES_STUB_COUNT:-0}"`
			if got := run("-i", "-c", script); !strings.Contains(got, "count=5") {
				t.Errorf("interactive %s sourcing twice: got %q, want count=5 (5 tools, wired once)", shell, got)
			}
			if got := run("-c", script); !strings.Contains(got, "count=0") {
				t.Errorf("non-interactive %s: got %q, want count=0 (no prompt hooks)", shell, got)
			}
		})
	}
}
