package installer

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/quangdang46/agents_environment_setup/internal/manifest"
)

// ShellPlugin installs a pinned zsh plugin source tarball into
// $AES_HOME/plugins/<tool>/. No sudo, no binary: env.sh sources the
// entry file in interactive zsh only.
type ShellPlugin struct {
	// AESHome is the directory aes installed into; plugins live under it.
	AESHome string
	// DownloadBase overrides the host. Empty means GitHub. Tests point
	// this at a local server.
	DownloadBase string
	Client       *http.Client
	Log          io.Writer
	retry        *retrier
}

func NewShellPlugin(aesHome string) *ShellPlugin { return &ShellPlugin{AESHome: aesHome} }

// PluginDir is where a tool's plugin tree lives. One computation, shared
// by installer, uninstall and (via the same join) the verifier.
func PluginDir(aesHome, tool string) string {
	return filepath.Join(aesHome, "plugins", tool)
}

func (s *ShellPlugin) Install(ctx context.Context, a Action) error {
	if s.AESHome == "" {
		return fmt.Errorf("install %s: shell-plugin installer has no AES_HOME", a.Tool)
	}
	t := a.Target
	pluginsRoot := filepath.Join(s.AESHome, "plugins")
	if err := os.MkdirAll(pluginsRoot, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", pluginsRoot, err)
	}
	work, err := os.MkdirTemp(pluginsRoot, ".aes-plugin-")
	if err != nil {
		return fmt.Errorf("create staging directory: %w", err)
	}
	defer os.RemoveAll(work)

	archivePath := filepath.Join(work, "plugin.tar.gz")
	if err := s.download(ctx, s.assetURL(t), archivePath); err != nil {
		return err
	}
	if err := verifyChecksum(archivePath, t.PluginSHA256); err != nil {
		return err
	}
	stage := filepath.Join(work, "tree")
	if err := os.MkdirAll(stage, 0o755); err != nil {
		return fmt.Errorf("create staging directory: %w", err)
	}
	if err := extractPluginArchive(archivePath, stage); err != nil {
		return err
	}
	// The entry must exist with the pinned bytes before anything is
	// swapped into place: a tarball that verifies but lacks the entry
	// env.sh will source is a broken install, not a successful one.
	entryPath := filepath.Join(stage, t.Entry)
	if err := verifyChecksum(entryPath, t.EntrySHA256); err != nil {
		return fmt.Errorf("plugin entry %s: %w", t.Entry, err)
	}

	final := PluginDir(s.AESHome, a.Tool)
	// Atomic swap with the predecessor retained until the new tree is
	// in place; on failure the old tree goes back.
	prev := ""
	if _, err := os.Lstat(final); err == nil {
		prev = filepath.Join(work, "prev")
		if err := os.Rename(final, prev); err != nil {
			return fmt.Errorf("retain previous plugin %s: %w", final, err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat %s: %w", final, err)
	}
	if err := os.Rename(stage, final); err != nil {
		if prev != "" {
			_ = os.Rename(prev, final)
		}
		return fmt.Errorf("install %s: %w", final, err)
	}
	return nil
}

func (s *ShellPlugin) assetURL(t manifest.Target) string {
	base := s.DownloadBase
	if base == "" {
		base = DefaultDownloadBase
	}
	return fmt.Sprintf("%s/%s/archive/refs/tags/%s", base,
		strings.TrimSuffix(t.Repository, "/"), t.PluginAsset)
}

func (s *ShellPlugin) download(ctx context.Context, url, dest string) error {
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: downloadTimeout}
	}
	out, err := os.Create(dest)
	if err != nil {
		return fmt.Errorf("create %s: %w", dest, err)
	}
	defer out.Close()
	r := newRetrier()
	if s.retry != nil {
		r = *s.retry
	}
	return r.download(ctx, client, url, out, s.Log)
}

// Uninstall removes the plugin tree AES itself placed.
func (s *ShellPlugin) Uninstall(ctx context.Context, a Action) (Outcome, error) {
	dir := PluginDir(s.AESHome, a.Tool)
	if _, err := os.Lstat(dir); err != nil {
		if os.IsNotExist(err) {
			return NotRemoved(fmt.Sprintf("%s is not present at %s", a.Tool, dir)), nil
		}
		return Outcome{}, fmt.Errorf("stat %s: %w", dir, err)
	}
	if err := os.RemoveAll(dir); err != nil {
		return Outcome{}, fmt.Errorf("remove %s: %w", dir, err)
	}
	return Removed(), nil
}
