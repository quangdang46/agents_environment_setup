package installer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quangdang46/agents_environment_setup/internal/exec"
	"github.com/quangdang46/agents_environment_setup/internal/manifest"
)

// A declared apt source's writes are privileged commands, and they run
// only after the privilege decision — never while the source is merely
// being prepared.
//
// The bug this pins: the keyring used to be written straight into
// /usr/share/keyrings before any privilege check, so on a non-root
// machine the write failed, the repository was never added, and the
// run reported a misleading "installed but stale" (measured 2026-09-30
// on vault). Now the fetch and digest check happen unprivileged into a
// temp directory, and the writes are `install` commands in the same
// privileged batch as the install itself.
//
// When sudo refuses, the PrivilegeError must name the WHOLE sequence —
// keyring, sources list, index refresh, install — because a remedy
// naming only the install sends the user into an exit-5 loop: running
// it changes nothing about the missing repository.
func TestAptSourceSudoRefusalIsAPrivilegeErrorWithTheFullManualCommand(t *testing.T) {
	t.Parallel()

	keyringBytes := append([]byte{0x99}, []byte("fake-binary-keyring")...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(keyringBytes)
	}))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(keyringBytes)

	keyrings := t.TempDir()
	rec := &recorder{privErr: errors.New("sudo: a password is required")}
	unpriv, priv := rec.installers()

	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return false },
		NonInteractive:  true,
		KeyringsDir:     keyrings,
		Out:             io.Discard,
	}

	a := pkgAction(manifest.ManagerApt, "vault")
	a.Tool = "vault"
	a.Target.AptSource = &manifest.AptSource{
		URL:           "https://apt.example.invalid noble main",
		KeyringURL:    srv.URL + "/gpg",
		KeyringSHA256: hex.EncodeToString(sum[:]),
	}

	err := p.Install(context.Background(), a)

	var pe *exec.PrivilegeError
	if !errors.As(err, &pe) {
		t.Fatalf("Install error = %v (%T), want a *exec.PrivilegeError", err, err)
	}
	if !pe.NonInteractive {
		t.Error("the PrivilegeError does not carry NonInteractive, so the CLI would " +
			"prompt under --non-interactive — the hang that flag exists to prevent")
	}
	for _, want := range []string{"install -D -m 644", "vault-archive-keyring.gpg", "sources.list.d/vault.list", "update", "install -y vault"} {
		if !strings.Contains(pe.Command, want) {
			t.Errorf("PrivilegeError.Command = %q, want it to contain %q: the remedy must be the whole sequence, not only the install", pe.Command, want)
		}
	}
	// Nothing was written into the keyrings directory: the write is a
	// privileged command that never ran, not a file that appeared.
	entries, _ := os.ReadDir(keyrings)
	if len(entries) != 0 {
		t.Errorf("keyrings dir holds %v after a refused run; the keyring must not be written before authorization", entries)
	}
}

// The complement of the refusal case: with working sudo, the source
// writes run as privileged commands, in order, before the refresh and
// the install.
func TestAptSourceInstallsThroughPrivilegedCommandsInOrder(t *testing.T) {
	t.Parallel()

	keyringBytes := append([]byte{0x99}, []byte("fake-binary-keyring")...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(keyringBytes)
	}))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(keyringBytes)

	rec := &recorder{}
	unpriv, priv := rec.installers()
	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return false },
		NonInteractive:  true,
		KeyringsDir:     t.TempDir(),
		Out:             io.Discard,
	}

	a := pkgAction(manifest.ManagerApt, "vault")
	a.Tool = "vault"
	a.Target.AptSource = &manifest.AptSource{
		URL:           "https://apt.example.invalid noble main",
		KeyringURL:    srv.URL + "/gpg",
		KeyringSHA256: hex.EncodeToString(sum[:]),
	}

	if err := p.Install(context.Background(), a); err != nil {
		t.Fatalf("Install: %v", err)
	}
	joined := strings.Join(rec.privileged, "\n")
	keyringAt := strings.Index(joined, "vault-archive-keyring.gpg")
	sourcesAt := strings.Index(joined, "sources.list.d/vault.list")
	updateAt := strings.Index(joined, " update")
	installAt := strings.Index(joined, "install -y vault")
	if keyringAt < 0 || sourcesAt < 0 || updateAt < 0 || installAt < 0 {
		t.Fatalf("privileged calls = %v, want keyring, sources, update and install", rec.privileged)
	}
	if !(keyringAt < sourcesAt && sourcesAt < updateAt && updateAt < installAt) {
		t.Errorf("privileged order wrong: %v", rec.privileged)
	}
	for _, c := range rec.privileged {
		if !strings.HasPrefix(c, "sudo -n ") {
			t.Errorf("privileged call %q does not use sudo -n in non-interactive mode", c)
		}
	}
}

// A keyring whose digest does not match is an integrity failure, not a
// privilege failure: running the command by hand would fetch the same
// wrong bytes. It must surface as its own diagnosis (exit 6), never
// dressed as exit 5.
func TestAptSourceDigestMismatchIsNotAPrivilegeError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte{0x99, 1, 2, 3})
	}))
	t.Cleanup(srv.Close)

	rec := &recorder{}
	unpriv, priv := rec.installers()
	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return false },
		NonInteractive:  true,
		KeyringsDir:     t.TempDir(),
		Out:             io.Discard,
	}

	a := pkgAction(manifest.ManagerApt, "vault")
	a.Tool = "vault"
	a.Target.AptSource = &manifest.AptSource{
		URL:           "https://apt.example.invalid noble main",
		KeyringURL:    srv.URL + "/gpg",
		KeyringSHA256: strings.Repeat("ab", 32),
	}

	err := p.Install(context.Background(), a)
	if err == nil {
		t.Fatal("a keyring digest mismatch was accepted")
	}
	var pe *exec.PrivilegeError
	if errors.As(err, &pe) {
		t.Errorf("digest mismatch reported as a PrivilegeError (%v); exit 5 would tell the user to run by hand a command that fails identically by hand", err)
	}
	if !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Errorf("error = %v, want it to name the digest mismatch", err)
	}
	if len(rec.privileged) != 0 {
		t.Errorf("privileged calls ran despite the mismatch: %v", rec.privileged)
	}
}

// The complement: a tool that declares no apt source must not be sent down the
// keyring path at all.
//
// Note what this does NOT assert: that an apt install needs no privilege. On a
// non-root machine it very much does — `sudo -n apt-get install -y jq` is
// correct and expected. The claim is only that the apt-SOURCE machinery, which
// writes to a root-owned directory, stays out of the way of a tool that never
// asked for a repository.
func TestNoAptSourceMeansNoKeyringWork(t *testing.T) {
	t.Parallel()

	keyrings := filepath.Join(t.TempDir(), "never-created")
	rec := &recorder{}
	unpriv, priv := rec.installers()
	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return false },
		NonInteractive:  true,
		KeyringsDir:     keyrings,
		Out:             io.Discard,
	}

	if err := p.Install(context.Background(), pkgAction(manifest.ManagerApt, "jq")); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if _, err := os.Stat(keyrings); !os.IsNotExist(err) {
		t.Errorf("the keyring directory was created for a tool that declares no apt_source (%s)", keyrings)
	}
}

// A manifest whose keyring digest is malformed must be refused outright rather
// than fetched: the whole safety property of `keyring_url` is that the bytes
// are pinned by a value a reviewer can check, and a digest that is not a
// digest pins nothing.
func TestMalformedKeyringDigestIsRefusedBeforeAnyFetch(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	unpriv, priv := rec.installers()
	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return true },
		Out:             io.Discard,
	}

	a := pkgAction(manifest.ManagerApt, "vault")
	a.Tool = "vault"
	a.Target.AptSource = &manifest.AptSource{
		URL:           "https://example.invalid noble main",
		KeyringURL:    "https://example.invalid/gpg",
		KeyringSHA256: "not-a-digest",
	}

	err := p.Install(context.Background(), a)
	if err == nil {
		t.Fatal("a malformed keyring digest was accepted")
	}
	if !strings.Contains(err.Error(), "64 hex characters") {
		t.Errorf("error = %v, want it to name the malformed digest", err)
	}
	if len(rec.unprivileged) != 0 || len(rec.privileged) != 0 {
		t.Errorf("a command ran despite the refusal: %v %v", rec.unprivileged, rec.privileged)
	}
}

// An armored keyring with no gpg available must be an error, not a pass-through.
//
// The bytes are ARMORED and apt's signed-by= needs the binary form. Writing the
// armored bytes anyway produced the one failure the dearmor step exists to
// prevent — apt reports NO_PUBKEY for a key that is sitting in the file, and
// the message points at the key rather than at the format. Measured 2026-09-30
// in a clean ubuntu:24.04 with only ca-certificates, curl and git: gpg is not
// installed, and `vault` reported NO_PUBKEY for a key the manifest had already
// verified byte for byte.
//
// A test that only checked "the file has the right bytes" passes either way,
// because the armored bytes ARE the right bytes. The assertion is about what
// the caller is told.
func TestArmoredKeyringWithoutGpgIsAnError(t *testing.T) {
	// Not parallel: it narrows PATH, and t.Setenv is incompatible with
	// t.Parallel by construction.
	dir := t.TempDir()
	armored := "-----BEGIN PGP PUBLIC KEY BLOCK-----\n\nmQINBF0000000\n-----END PGP PUBLIC KEY BLOCK-----\n"
	path := filepath.Join(dir, "repo.gpg")
	if err := os.WriteFile(path, []byte(armored), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	// A PATH with no gpg on it, and nothing else either — LookPath must fail
	// rather than find a system copy.
	empty := t.TempDir()
	t.Setenv("PATH", empty)

	_, err := dearmorKeyring(path)
	if err == nil {
		t.Fatal("an armored keyring was accepted with no gpg available; the file " +
			"apt reads would hold a keyring it cannot use")
	}
	if !strings.Contains(err.Error(), "gnupg") {
		t.Errorf("error = %v, want it to name the package that provides the converter", err)
	}
}
