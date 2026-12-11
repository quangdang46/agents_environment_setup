package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// SHELL="" (env -i, cron, a bare container exec) must not stop the
// rc link: the account's login shell is in /etc/passwd, and the old
// code warned "cannot tell which rc to use from SHELL=\"\"" on a
// machine whose shell was perfectly knowable (retest B-8).
func TestShellRCPathsFallsBackToPasswd(t *testing.T) {
	home := t.TempDir()
	passwd := filepath.Join(t.TempDir(), "passwd")
	entry := "aes:x:" + strconv.Itoa(os.Getuid()) + ":1000::" + home + ":/bin/zsh\n"
	if err := os.WriteFile(passwd, []byte(entry), 0o644); err != nil {
		t.Fatalf("write passwd: %v", err)
	}
	prev := passwdPath
	passwdPath = passwd
	t.Cleanup(func() { passwdPath = prev })

	t.Setenv("SHELL", "")
	t.Setenv("HOME", home)

	paths, err := shellRCPaths()
	if err != nil {
		t.Fatalf("shellRCPaths with SHELL=\"\": %v", err)
	}
	want := []string{filepath.Join(home, ".zshrc"), filepath.Join(home, ".zprofile")}
	if len(paths) != len(want) || paths[0] != want[0] || paths[1] != want[1] {
		t.Errorf("paths = %v, want %v (the passwd login shell's rc files)", paths, want)
	}
}

// A non-empty unsupported SHELL still refuses: the user named their
// shell, and guessing another one's rc files would touch a shell
// they did not ask aes to touch.
func TestShellRCPathsRefusesUnsupportedShell(t *testing.T) {
	t.Setenv("SHELL", "/usr/bin/fish")
	t.Setenv("HOME", t.TempDir())
	if _, err := shellRCPaths(); !errors.Is(err, ErrUnsupportedShell) {
		t.Errorf("error = %v, want ErrUnsupportedShell", err)
	}
}

func TestParsePasswd(t *testing.T) {
	t.Parallel()

	data := []byte("root:x:0:0:root:/root:/bin/bash\n" +
		"# a comment line\n" +
		"short:x:1\n" +
		"dev:x:1000:1000:Dev:/home/dev:/bin/zsh\n")
	home, shell, ok := parsePasswd(data, 1000)
	if !ok || home != "/home/dev" || shell != "/bin/zsh" {
		t.Errorf("parsePasswd(1000) = %q, %q, %v", home, shell, ok)
	}
	if _, _, ok := parsePasswd(data, 4242); ok {
		t.Error("parsePasswd found a uid that is not there")
	}
}
