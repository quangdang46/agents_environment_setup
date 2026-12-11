// Command aes takes a machine from nothing to a complete, verified AI coding
// environment.
//
// The North Star is one command: `aes setup`. Everything else here exists to
// either set it up or show what it did.
//
// Exit codes are a public contract, not an implementation detail — they are
// how an agent parses this tool. See internal/cli for the table.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"syscall"

	aessetup "github.com/quangdang46/agents_environment_setup"
	"github.com/quangdang46/agents_environment_setup/internal/catalog"
	"github.com/quangdang46/agents_environment_setup/internal/catalogsrc"
	"github.com/quangdang46/agents_environment_setup/internal/cli"
	"github.com/quangdang46/agents_environment_setup/internal/installer"
	"github.com/quangdang46/agents_environment_setup/internal/platform"
	"github.com/quangdang46/agents_environment_setup/internal/selection"
	"github.com/quangdang46/agents_environment_setup/internal/tui"
)

// version is overridden at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	aesHome, err := resolveHome()
	if err != nil {
		fmt.Fprintf(os.Stderr, "aes: %v\n", err)
		os.Exit(cli.ExitFailure)
	}

	app := &cli.App{
		In:       os.Stdin,
		Out:      os.Stdout,
		Err:      os.Stderr,
		Home:     aesHome,
		Registry: installer.NewRegistry(filepath.Join(aesHome, "bin")),
		CatalogSrc: &catalogsrc.Resolver{
			AESHome:  aesHome,
			Embedded: aessetup.Tools,
			Version:  version,
			Checkout: catalogsrc.FindRepoRoot,
			Log:      os.Stderr,
		},
	}
	cli.Version = version

	// SIGINT/SIGTERM cancel the run context instead of killing the
	// process outright. Setup checks the context between tools, saves
	// the state it has already verified, prints a resume command, and
	// exits 130/143 — an interrupted run is resumable, not a mystery.
	// A second signal restores the default behaviour (the runtime
	// exits immediately), which is the escape hatch a user mashing
	// Ctrl-C is asking for.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var gotSignal atomic.Value // os.Signal
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		gotSignal.Store(sig)
		cancel()
		<-sigCh
		signal.Reset(os.Interrupt, syscall.SIGTERM)
	}()
	app.Context = ctx
	app.InterruptSignal = func() os.Signal {
		if sig, ok := gotSignal.Load().(os.Signal); ok {
			return sig
		}
		return nil
	}

	app.RunTUI = func() error { return runTUI(ctx, app) }

	os.Exit(app.Run(os.Args[1:]))
}

// resolveHome returns AES_HOME, defaulting to ~/.aes.
//
// AES_HOME is overridable because the sandbox tests need it. A test that
// installs real tools has to be able to point aes at a throwaway home, or it
// writes to the developer's real ~/.aes and then asserts - against that same
// directory - that it did not. That assertion cannot be made honestly while the
// thing under test is the one being mutated.
//
// It is also the honest way to try a release without touching a live install,
// which is worth having for a tool whose entire job is modifying a machine.
func resolveHome() (string, error) {
	if home := os.Getenv("AES_HOME"); home != "" {
		return home, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		// Without a home directory there is nowhere to put ~/.aes, and every
		// command would fail later in a less obvious way.
		return "", fmt.Errorf("cannot determine home directory (set AES_HOME to override): %w", err)
	}
	return filepath.Join(home, ".aes"), nil
}

// runTUI opens the human frontend.
//
// The TUI collects a selection and hands it back through App.SetupSelection,
// which runs the same pipeline `aes setup --only <selection>` runs. The TUI
// itself cannot install anything — it does not import the installer — so this
// is the only way anything gets installed from the interactive path.
//
// The catalog resolves through the same catalogRoot path the CLI commands
// use, with default flags: remote source, persisting cache. There is no way
// to pass --fixed to a bare `aes`, so AES_CATALOG_SOURCE=embedded is the
// offline answer here.
func runTUI(ctx context.Context, app *cli.App) error {
	src, err := app.ResolveCatalog(&cli.Flags{})
	if err != nil {
		return fmt.Errorf("resolve catalog: %w", err)
	}
	cat, err := catalog.Load(src.Root)
	src.Release()
	if err != nil {
		return fmt.Errorf("load catalog: %w", err)
	}
	host, err := platform.Current()
	if err != nil {
		return fmt.Errorf("detect host: %w", err)
	}

	m := tui.New(cat, host)
	m.OnInstall = func(sel selection.Selection) {
		// A fresh screen first: the setup summary is longer than a TUI
		// frame, and interleaving it with the list is unreadable.
		fmt.Print("\x1b[H\x1b[2J")
		if err := app.SetupSelection(ctx, sel, &cli.Flags{NonInteractive: false}); err != nil {
			m.Err = err.Error()
		} else {
			m.Result = "installed " + sel.String()
		}
	}
	return tui.Run(ctx, m, os.Stdin, os.Stdout, os.Stderr)
}
