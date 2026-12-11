package exec

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// StdinFile is how `sudo -v` reads its password from the terminal
// when the process's own stdin is a pipe. The file must reach the
// child as its stdin, byte for byte.
func TestRunReadsStdinFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(path, []byte("from-the-terminal\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()

	res, err := Run(context.Background(), "cat", Options{StdinFile: f})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Stdout != "from-the-terminal\n" {
		t.Errorf("stdout = %q, want the file's contents", res.Stdout)
	}
}

// StdinFile takes precedence over Stdin: a caller that opened the
// terminal must not have its input replaced by a buffered string.
func TestStdinFileBeatsStdin(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(path, []byte("file wins\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()

	res, err := Run(context.Background(), "cat", Options{StdinFile: f, Stdin: "string loses\n"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(res.Stdout, "file wins") || strings.Contains(res.Stdout, "string loses") {
		t.Errorf("stdout = %q, want the file's contents only", res.Stdout)
	}
}
