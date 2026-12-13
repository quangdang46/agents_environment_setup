package installer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/quangdang46/agents_environment_setup/internal/manifest"
	"github.com/quangdang46/agents_environment_setup/internal/platform"
)

func pluginTarball(t *testing.T, files map[string]string, symlink bool) ([]byte, string, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader, Size: 0}); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: "plug-1.0/" + name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if symlink {
		if err := tw.WriteHeader(&tar.Header{Name: "plug-1.0/evil", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	entry := sha256.Sum256([]byte(files["plug.zsh"]))
	return buf.Bytes(), hex.EncodeToString(sum[:]), hex.EncodeToString(entry[:])
}

func pluginAction(sum, entrySum string) Action {
	return Action{
		Tool: "plug",
		Host: &platform.Host{OS: "linux", Arch: "amd64"},
		Target: manifest.Target{
			Strategy: manifest.StrategyShellPlugin, Repository: "o/plug",
			ReleaseTag: "v1.0", PluginAsset: "v1.0.tar.gz", PluginSHA256: sum,
			Entry: "plug.zsh", EntrySHA256: entrySum,
		},
	}
}

func TestShellPluginInstallAndUninstall(t *testing.T) {
	data, sum, entrySum := pluginTarball(t, map[string]string{
		"plug.zsh": "# plug\n", "sub/extra.zsh": "# extra\n",
	}, false)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/o/plug/archive/refs/tags/v1.0.tar.gz" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_, _ = w.Write(data)
	}))
	defer srv.Close()

	home := t.TempDir()
	inst := &ShellPlugin{AESHome: home, DownloadBase: srv.URL}
	a := pluginAction(sum, entrySum)
	if err := inst.Install(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"plug.zsh", "sub/extra.zsh"} {
		if _, err := os.Stat(filepath.Join(home, "plugins", "plug", rel)); err != nil {
			t.Errorf("missing %s: %v", rel, err)
		}
	}
	// Reinstall over itself (atomic swap) works.
	if err := inst.Install(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	out, err := inst.Uninstall(context.Background(), a)
	if err != nil || !out.Removed {
		t.Fatalf("uninstall = %+v, %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(home, "plugins", "plug")); !os.IsNotExist(err) {
		t.Fatal("plugin dir still present after uninstall")
	}
}

func TestShellPluginSkipsSymlinkAndRefusesBadChecksum(t *testing.T) {
	data, sum, entrySum := pluginTarball(t, map[string]string{"plug.zsh": "# plug\n"}, true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	home := t.TempDir()
	inst := &ShellPlugin{AESHome: home, DownloadBase: srv.URL}
	// Symlink entries are skipped, never written: the install succeeds
	// and no link exists on disk to point outside the tree.
	if err := inst.Install(context.Background(), pluginAction(sum, entrySum)); err != nil {
		t.Fatalf("symlink entry must be skipped, install failed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(home, "plugins", "plug", "evil")); !os.IsNotExist(err) {
		t.Fatal("symlink entry was written to disk")
	}
	if _, err := os.Stat(filepath.Join(home, "plugins", "plug", "plug.zsh")); err != nil {
		t.Fatalf("entry missing after symlink-skip install: %v", err)
	}
	bad := pluginAction(sum, entrySum)
	bad.Target.PluginSHA256 = entrySum
	if err := inst.Install(context.Background(), bad); err == nil {
		t.Fatal("checksum mismatch must be refused")
	}
}

func TestShellPluginRefusesHardlink(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := "# plug\n"
	if err := tw.WriteHeader(&tar.Header{Name: "plug-1.0/plug.zsh", Mode: 0o644, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "plug-1.0/evil", Typeflag: tar.TypeLink, Linkname: "/etc/passwd"}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	sum := sha256.Sum256(data)
	entry := sha256.Sum256([]byte(body))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	home := t.TempDir()
	inst := &ShellPlugin{AESHome: home, DownloadBase: srv.URL}
	a := pluginAction(hex.EncodeToString(sum[:]), hex.EncodeToString(entry[:]))
	if err := inst.Install(context.Background(), a); err == nil {
		t.Fatal("hardlink tarball must be refused")
	}
	if _, err := os.Stat(filepath.Join(home, "plugins", "plug")); !os.IsNotExist(err) {
		t.Fatal("refused install left a plugin dir")
	}
}
