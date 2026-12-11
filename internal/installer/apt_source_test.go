package installer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	osexec "os/exec"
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
	for _, want := range []string{"install -D -m 644", "aes-apt-source-", ".gpg", "sources.list.d/aes-apt-source-", ".list", "update", "install -y vault"} {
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
	keyringAt := strings.Index(joined, "aes-apt-source-")
	sourcesAt := strings.Index(joined, "sources.list.d/aes-apt-source-")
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

// Dearmoring must not need gpg. Staging a keyring happens before the
// privilege decision — before gnupg can have been installed — so
// shelling out to gpg made the first apt-source tool on a clean
// machine fail with "gpg is not installed" and only a rerun, after
// some other tool had pulled gnupg in, succeeded (retest B-2). The
// conversion is base64 plus a CRC; Go does it directly.
//
// The bytes are ARMORED and apt's signed-by= needs the binary form.
// Writing the armored bytes anyway produced the one failure the
// dearmor step exists to prevent — apt reports NO_PUBKEY for a key
// that is sitting in the file. So the assertion is byte equality
// with the binary the armor wraps, on a PATH with no gpg at all.
func TestDearmorNeedsNoGpg(t *testing.T) {
	// Not parallel: it narrows PATH, and t.Setenv is incompatible with
	// t.Parallel by construction.
	binary := []byte{0x99, 0x00, 0x0d, 0x04, 0x5f, 0x3a, 0x11, 0x01, 0x08, 0x00, 0x7e, 0x20, 0x9a, 0x42}
	armored := armorForTest(binary)

	dir := t.TempDir()
	path := filepath.Join(dir, "repo.gpg")
	if err := os.WriteFile(path, []byte(armored), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	// A PATH with no gpg on it, and nothing else either.
	t.Setenv("PATH", t.TempDir())

	out, err := dearmorKeyring(path)
	if err != nil {
		t.Fatalf("dearmorKeyring with no gpg on PATH: %v", err)
	}
	if !bytes.Equal(out, binary) {
		t.Errorf("dearmored = %x, want the binary the armor wraps %x", out, binary)
	}
}

// The Go dearmor must produce the same bytes gpg --dearmor does, on
// the same fixture, when gpg is available to compare against.
func TestDearmorMatchesGpg(t *testing.T) {
	t.Parallel()

	gpg, err := osexec.LookPath("gpg")
	if err != nil {
		t.Skip("no gpg to compare against")
	}
	binary := []byte{0x99, 0x01, 0x2c, 0x04, 0x60, 0x00, 0x00, 0x00, 0x01, 0x08, 0x00, 0x8f, 0x01, 0x02, 0x03}
	dir := t.TempDir()
	path := filepath.Join(dir, "repo.asc")
	if err := os.WriteFile(path, []byte(armorForTest(binary)), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	wantPath := filepath.Join(dir, "want.gpg")
	if err := osexec.Command(gpg, "--batch", "--yes", "--dearmor", "--output", wantPath, path).Run(); err != nil {
		t.Skipf("gpg --dearmor rejects the fixture, nothing to compare: %v", err)
	}
	want, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("read gpg output: %v", err)
	}
	got, err := dearmorKeyring(path)
	if err != nil {
		t.Fatalf("dearmorKeyring: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("Go dearmor = %x, gpg --dearmor = %x", got, want)
	}
}

// A corrupt armor checksum is an error, never a best-effort decode:
// the manifest pins the downloaded bytes, and silently accepting a
// damaged envelope would install key material nobody verified.
func TestDearmorRejectsBadChecksumAndGarbage(t *testing.T) {
	t.Parallel()

	binary := []byte{0x99, 0x00, 0x03, 0x04, 0x01, 0x02}
	good := armorForTest(binary)
	bad := strings.Replace(good, "=AAAA", "=BBBB", 1)
	if bad == good {
		// The fixture CRC is not AAAA; corrupt the last base64 char
		// of the CRC line instead.
		i := strings.LastIndex(good, "=")
		bad = good[:i+1] + "AAAA" + good[i+5:]
	}
	for name, data := range map[string]string{
		"bad checksum": bad,
		"garbage":      "this is not a keyring at all",
		"empty":        "",
		"truncated":    "-----BEGIN PGP PUBLIC KEY BLOCK-----\n\nmQIN\n",
	} {
		if _, err := dearmorKeyringBytes([]byte(data)); err == nil {
			t.Errorf("%s: dearmorKeyringBytes accepted it", name)
		}
	}
	// A binary keyring passes through untouched.
	out, err := dearmorKeyringBytes(binary)
	if err != nil || !bytes.Equal(out, binary) {
		t.Errorf("binary passthrough = %x, %v; want the input bytes", out, err)
	}
}

// armorForTest wraps binary key material in a PGP public-key armor
// block with a header and the CRC-24 checksum line, the shape
// repositories publish.
func armorForTest(binary []byte) string {
	enc := base64.StdEncoding.EncodeToString(binary)
	var b strings.Builder
	b.WriteString("-----BEGIN PGP PUBLIC KEY BLOCK-----\n")
	b.WriteString("Comment: aes test fixture\n\n")
	for len(enc) > 64 {
		b.WriteString(enc[:64] + "\n")
		enc = enc[64:]
	}
	b.WriteString(enc + "\n")
	crc := crc24ForTest(binary)
	b.WriteString("=" + base64.StdEncoding.EncodeToString([]byte{byte(crc >> 16), byte(crc >> 8), byte(crc)}) + "\n")
	b.WriteString("-----END PGP PUBLIC KEY BLOCK-----\n")
	return b.String()
}

// crc24ForTest is the OpenPGP CRC-24 (RFC 4880 §6.1), written out in
// the test so the fixture's checksum does not come from the code
// under test.
func crc24ForTest(data []byte) uint32 {
	crc := uint32(0xB704CE)
	for _, c := range data {
		crc ^= uint32(c) << 16
		for i := 0; i < 8; i++ {
			crc <<= 1
			if crc&0x1000000 != 0 {
				crc ^= 0x1864CFB
			}
		}
	}
	return crc & 0xFFFFFF
}

// Two tools declaring the same repository (node + npm both declare
// NodeSource) must produce ONE physical apt source. Naming the keyring
// and list after the tool made apt refuse the whole sources set with
// "Conflicting values set for option Signed-By", which failed every
// apt tool in the run — measured on a clean machine, retest B-1.
func TestDuplicateAptSourcesShareOnePhysicalSource(t *testing.T) {
	t.Parallel()

	keyringBytes := append([]byte{0x99}, []byte("fake-binary-keyring")...)
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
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
		Preauthorized:   true,
		KeyringsDir:     t.TempDir(),
		Out:             io.Discard,
	}

	source := &manifest.AptSource{
		URL:           "https://deb.nodesource.com/node_22.x nodistro main",
		KeyringURL:    srv.URL + "/gpg",
		KeyringSHA256: hex.EncodeToString(sum[:]),
	}
	node := pkgAction(manifest.ManagerApt, "nodejs")
	node.Tool = "node"
	node.Target.AptSource = source
	npm := pkgAction(manifest.ManagerApt, "nodejs")
	npm.Tool = "npm"
	npm.Target.AptSource = source

	nodeWork, err := p.AptWorkFor(context.Background(), node)
	if err != nil {
		t.Fatalf("AptWorkFor node: %v", err)
	}
	npmWork, err := p.AptWorkFor(context.Background(), npm)
	if err != nil {
		t.Fatalf("AptWorkFor npm: %v", err)
	}
	if nodeWork.SourceID == "" || nodeWork.SourceID != npmWork.SourceID {
		t.Errorf("SourceIDs = %q / %q, want one shared identity", nodeWork.SourceID, npmWork.SourceID)
	}
	if hits != 1 {
		t.Errorf("keyring fetched %d times, want 1 (the shared source is prepared once)", hits)
	}
	// Both works name the same physical destinations.
	for _, w := range []AptWork{nodeWork, npmWork} {
		joined := strings.Join(w.SourceCommands, "\n")
		if !strings.Contains(joined, "aes-apt-source-"+nodeWork.SourceID+".gpg") {
			t.Errorf("%s source commands do not name the shared keyring:\n%s", w.Tool, joined)
		}
		if !strings.Contains(joined, "aes-apt-source-"+nodeWork.SourceID+".list") {
			t.Errorf("%s source commands do not name the shared list:\n%s", w.Tool, joined)
		}
		if strings.Contains(joined, w.Tool+"-archive-keyring.gpg") && !strings.Contains(joined, "rm -f") {
			t.Errorf("%s still installs a per-tool keyring:\n%s", w.Tool, joined)
		}
	}

	if err := p.RunAptPreamble(context.Background(), []AptWork{nodeWork, npmWork}, false, "manual"); err != nil {
		t.Fatalf("RunAptPreamble: %v", err)
	}
	keyringInstalls, listInstalls := 0, 0
	for _, c := range rec.privileged {
		if strings.Contains(c, "install -D -m 644") && strings.HasSuffix(c, ".gpg") {
			keyringInstalls++
		}
		if strings.Contains(c, "install -D -m 644") && strings.HasSuffix(c, ".list") {
			listInstalls++
		}
	}
	if keyringInstalls != 1 || listInstalls != 1 {
		t.Errorf("preamble installed keyring %d times and list %d times, want exactly 1 each: %v",
			keyringInstalls, listInstalls, rec.privileged)
	}
	// Legacy per-tool files from the broken naming are removed for both
	// tools, so a machine that already ran the broken version converges.
	joined := strings.Join(rec.privileged, "\n")
	for _, legacy := range []string{"node.list", "npm.list", "node-archive-keyring.gpg", "npm-archive-keyring.gpg"} {
		if !strings.Contains(joined, "rm -f") || !strings.Contains(joined, legacy) {
			t.Errorf("preamble does not remove legacy %s:\n%s", legacy, joined)
		}
	}
}

// The same repository declared with two different keyrings is a
// contradiction apt would reject at update time. The installer must
// refuse it while computing the plan, not write both and let apt fail
// every tool in the run.
func TestSameRepoDifferentKeyringIsRefused(t *testing.T) {
	t.Parallel()

	keyA := append([]byte{0x99}, []byte("key-a")...)
	keyB := append([]byte{0x99}, []byte("key-b")...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/b") {
			_, _ = w.Write(keyB)
			return
		}
		_, _ = w.Write(keyA)
	}))
	t.Cleanup(srv.Close)
	sumA := sha256.Sum256(keyA)
	sumB := sha256.Sum256(keyB)

	rec := &recorder{}
	unpriv, priv := rec.installers()
	p := &PackageInstaller{
		RunUnprivileged: unpriv,
		RunPrivileged:   priv,
		IsRoot:          func() bool { return false },
		KeyringsDir:     t.TempDir(),
		Out:             io.Discard,
	}
	mk := func(tool, path string, sum [32]byte) Action {
		a := pkgAction(manifest.ManagerApt, "nodejs")
		a.Tool = tool
		a.Target.AptSource = &manifest.AptSource{
			URL:           "https://deb.nodesource.com/node_22.x nodistro main",
			KeyringURL:    srv.URL + path,
			KeyringSHA256: hex.EncodeToString(sum[:]),
		}
		return a
	}
	if _, err := p.AptWorkFor(context.Background(), mk("node", "/a", sumA)); err != nil {
		t.Fatalf("AptWorkFor node: %v", err)
	}
	_, err := p.AptWorkFor(context.Background(), mk("npm", "/b", sumB))
	if err == nil {
		t.Fatal("the same repository with a different keyring was accepted")
	}
	if !strings.Contains(err.Error(), "conflicting") {
		t.Errorf("error = %v, want it to name the conflict", err)
	}
}
