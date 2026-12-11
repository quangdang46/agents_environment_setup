// Package catalogsrc decides WHERE the tool catalog comes from on this run.
//
// Three sources exist, in falling order of freshness:
//
//	remote    the catalog.tar.gz asset of the latest GitHub release, verified
//	          against that release's own checksums.txt and cached per tag
//	checkout  tools/ in the source tree aes is running from — the developer
//	          path, where editing a tool.yaml takes effect without a rebuild
//	embedded  the catalog compiled into the binary, materialised under
//	          AES_HOME/share/<version>/tools — the only option for an
//	          installed binary with no network
//
// The remote source exists so a catalog fix does not require a new binary:
// the release workflow packs tools/ into catalog.tar.gz beside the platform
// archives, and the checksum that guards it is the same checksums.txt the
// installer already verifies tool downloads against.
//
// The fallback order is the contract. A network failure, a missing asset
// (a release that predates catalog.tar.gz), or a checksum mismatch all land
// on the newest cached catalog, and failing that on the embedded one — an
// offline machine must still be able to run `aes list`. Every fallback is
// reported through Result.Note so the user sees which catalog answered,
// never a silent substitution.
//
// Dry runs pass persist=false: the fetched catalog goes to a temporary
// directory that Release removes, because I6 says a dry run changes nothing
// and a cache write is a change.
package catalogsrc

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/quangdang46/agents_environment_setup/internal/verifier"
)

// DefaultBase is the release host. Tests point Base at a local server.
const DefaultBase = "https://github.com"

// DefaultRepo is the repository the catalog is fetched from — this one.
const DefaultRepo = "quangdang46/agents_environment_setup"

// catalogAsset is the release asset carrying tools/. It is deliberately NOT
// named aes-*.tar.gz: install.sh discovers the binary version by matching
// asset names against aes-<version>-<os>-<arch>, and a catalog asset in that
// namespace would be parsed as a platform build.
const catalogAsset = "catalog.tar.gz"

// catalogTimeout bounds one metadata or asset request. The catalog is a few
// hundred kilobytes of YAML; a server that cannot deliver it in this window
// is not going to, and the fallback exists precisely for that case.
const catalogTimeout = 30 * time.Second

// maxCatalogBytes caps the downloaded asset. tools/ is small; anything past
// this is a wrong URL or a hostile response.
const maxCatalogBytes = 64 << 20 // 64 MiB

// maxChecksumsBytes caps checksums.txt, which is a few lines.
const maxChecksumsBytes = 1 << 20 // 1 MiB

// Mode selects the catalog source policy.
type Mode int

const (
	// ModeRemote fetches the latest release catalog, falling back to the
	// newest cached copy and then to the embedded one. This is the default:
	// a catalog fix should not require a new binary.
	ModeRemote Mode = iota
	// ModeEmbedded skips the network entirely and uses the catalog compiled
	// into the binary — `--fixed`, and the honest answer offline.
	ModeEmbedded
)

// Resolver produces catalog roots. It is constructed once per process and is
// safe for concurrent use: every call builds its own HTTP state.
type Resolver struct {
	// Base is the release host. Empty means DefaultBase.
	Base string
	// Repo is "owner/name". Empty means DefaultRepo.
	Repo string
	// AESHome is ~/.aes (or AES_HOME). The remote cache lives under
	// <AESHome>/catalog and the embedded catalog under
	// <AESHome>/share/<version>/tools.
	AESHome string
	// Embedded materialises the compiled-in catalog. Nil means no embedded
	// fallback exists, which turns a remote failure into an error rather
	// than a silent empty catalog.
	Embedded func() (fs.FS, error)
	// Version is the binary version; it names the share directory and the
	// embedded source label.
	Version string
	// Client is the HTTP client for release requests. Nil means a client
	// with catalogTimeout.
	Client *http.Client
	// Checkout returns the tools/ directory of the source checkout aes is
	// running from, or "" when there is none. It is consulted only in
	// ModeRemote: a developer editing manifests must see their edits, and
	// --fixed exists for the case where the compiled catalog is wanted.
	Checkout func() string
	// Log receives fallback notes. Nil discards them; the CLI wires it to
	// stderr so a substituted catalog is never silent.
	Log io.Writer
}

// Catalog is a resolved catalog root plus the provenance a report needs.
type Catalog struct {
	// Root is the directory to hand to catalog.Load.
	Root string
	// Source names where the catalog came from: "remote@<tag>",
	// "cache@<tag>", "embedded@<version>", "checkout", or "override".
	Source string
	// Note explains a fallback, e.g. why the remote catalog was not used.
	// Empty when the primary source answered.
	Note string

	cleanup func()
}

// Release undoes whatever Resolve staged outside the cache — today only the
// temporary directory a non-persisting remote fetch extracts into. Call it
// once catalog.Load has consumed Root; it is safe to call on any Catalog.
func (c *Catalog) Release() {
	if c != nil && c.cleanup != nil {
		c.cleanup()
	}
}

// Resolve picks the catalog for this run.
//
// persist controls whether a successful remote fetch is written into the
// cache. It is false for --dry-run (I6: a dry run changes nothing) and true
// otherwise. A non-persisting fetch still verifies the checksum — the
// guarantee does not depend on where the bytes land.
func (r *Resolver) Resolve(ctx context.Context, mode Mode, persist bool) (*Catalog, error) {
	if mode == ModeEmbedded {
		return r.embedded(persist)
	}

	// A source checkout wins over remote: the working tree IS the catalog
	// being edited, and fetching a published one would silently test
	// different manifests than the ones on disk.
	if r.Checkout != nil {
		if dir := r.Checkout(); dir != "" {
			return &Catalog{Root: dir, Source: "checkout"}, nil
		}
	}

	cat, err := r.remote(ctx, persist)
	if err == nil {
		return cat, nil
	}
	note := fmt.Sprintf("remote catalog unavailable: %v", err)
	r.log("%s; trying the local cache", note)

	// The newest cached tag is the best stale answer: it is the catalog
	// this machine last proved it could fetch, verified when it was
	// written. Tag order is semver order, not directory order.
	if root, tag, ok := r.newestCached(); ok {
		return &Catalog{
			Root:   root,
			Source: "cache@" + tag,
			Note:   note + "; using the cached catalog from " + tag,
		}, nil
	}

	emb, eerr := r.embedded(persist)
	if eerr != nil {
		return nil, fmt.Errorf("%s, and the embedded catalog failed too: %w", note, eerr)
	}
	emb.Note = note + "; using the catalog embedded in this binary"
	return emb, nil
}

// remote resolves the latest release's catalog asset.
func (r *Resolver) remote(ctx context.Context, persist bool) (*Catalog, error) {
	tag, sums, err := r.latestChecksums(ctx)
	if err != nil {
		return nil, err
	}
	sum, ok := sums[catalogAsset]
	if !ok {
		return nil, fmt.Errorf("release %s carries no %s", tag, catalogAsset)
	}
	if !validTag(tag) {
		return nil, fmt.Errorf("release tag %q is not a usable directory name", tag)
	}

	// A cached copy of THIS tag was verified when it was written; reuse it
	// rather than re-downloading identical bytes.
	if root, ok := r.cached(tag); ok {
		return &Catalog{Root: root, Source: "remote@" + tag}, nil
	}

	assetURL := fmt.Sprintf("%s/%s/releases/download/%s/%s",
		r.base(), r.repo(), tag, catalogAsset)
	// Only the download is announced: the checksums lookup is a few
	// hundred milliseconds and printing it on every invocation is noise,
	// while a multi-second asset fetch with no output reads as a hang.
	r.log("fetching the tool catalog from release %s", tag)

	// The staging directory lives under CacheRoot when persisting so the
	// final move is a rename within one filesystem; a dry run stages in the
	// system temp dir instead and Release removes it.
	var work string
	if persist {
		if err := os.MkdirAll(r.cacheRoot(), 0o755); err != nil {
			return nil, fmt.Errorf("create catalog cache: %w", err)
		}
		work, err = os.MkdirTemp(r.cacheRoot(), ".fetch-")
	} else {
		work, err = os.MkdirTemp("", "aes-catalog-")
	}
	if err != nil {
		return nil, fmt.Errorf("create staging directory: %w", err)
	}
	staged := &Catalog{cleanup: func() { os.RemoveAll(work) }}
	defer func() {
		if staged.Root == "" {
			staged.Release()
		}
	}()

	archive := filepath.Join(work, catalogAsset)
	if err := r.download(ctx, assetURL, archive); err != nil {
		return nil, err
	}
	if err := verifyFileSum(archive, sum); err != nil {
		return nil, err
	}
	if err := extractCatalog(archive, work); err != nil {
		return nil, err
	}

	// The archive wraps its contents in tools/; the catalog root is that
	// directory, matching what the embedded materialise produces.
	toolsDir := filepath.Join(work, "tools")
	if !isPopulated(toolsDir) {
		return nil, fmt.Errorf("%s in release %s does not contain a tools/ catalog", catalogAsset, tag)
	}

	if !persist {
		staged.Root = toolsDir
		staged.Source = "remote@" + tag
		return staged, nil
	}

	if err := os.MkdirAll(r.cacheRoot(), 0o755); err != nil {
		return nil, fmt.Errorf("create catalog cache: %w", err)
	}
	dest := filepath.Join(r.cacheRoot(), tag)
	os.RemoveAll(dest)
	if err := os.Rename(toolsDir, dest); err != nil {
		return nil, fmt.Errorf("cache catalog %s: %w", tag, err)
	}
	staged.Root = dest
	staged.Source = "remote@" + tag
	return staged, nil
}

// latestChecksums fetches checksums.txt through the latest-release redirect
// and returns the concrete tag plus the asset→sha256 map.
//
// The tag comes from the FIRST redirect's Location, not the final URL: the
// asset endpoint bounces /releases/latest/download/x to
// /releases/download/<tag>/x and then on to a CDN, and only the middle hop
// still names the tag. No GitHub API call is needed, which also means a
// mirror that serves the release assets serves the whole resolution.
func (r *Resolver) latestChecksums(ctx context.Context) (string, map[string]string, error) {
	url := fmt.Sprintf("%s/%s/releases/latest/download/checksums.txt",
		r.base(), r.repo())

	client := *r.httpClient()
	var tag string
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if tag == "" {
			tag = tagFromPath(req.URL.Path)
		}
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("fetch %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("fetch %s: unexpected status %s", url, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxChecksumsBytes+1))
	if err != nil {
		return "", nil, fmt.Errorf("read checksums: %w", err)
	}
	if len(body) > maxChecksumsBytes {
		return "", nil, errors.New("checksums.txt exceeds the size cap")
	}
	if tag == "" {
		return "", nil, errors.New("the release endpoint did not redirect to a tagged download")
	}
	sums, err := parseSums(string(body))
	if err != nil {
		return "", nil, err
	}
	return tag, sums, nil
}

// download streams one release asset to path.
func (r *Resolver) download(ctx context.Context, url, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := r.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: unexpected status %s", url, resp.Status)
	}

	out, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	defer out.Close()

	written, err := io.Copy(out, io.LimitReader(resp.Body, maxCatalogBytes+1))
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	if written > maxCatalogBytes {
		return fmt.Errorf("%s exceeds %d bytes", catalogAsset, maxCatalogBytes)
	}
	return nil
}

// extractCatalog unpacks the verified tarball into dir.
//
// The traversal guard is the same rule the tool installer enforces: an
// archive is attacker-shaped input even after its checksum verifies, because
// the checksum proves the bytes are the ones released — not that the release
// itself was honest. Every entry name is checked before anything is written.
func extractCatalog(archivePath, dir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open %s: %w", catalogAsset, err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open %s: not a gzip stream: %w", catalogAsset, err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", catalogAsset, err)
		}
		name := filepath.ToSlash(hdr.Name)
		if err := safeEntryName(name); err != nil {
			return fmt.Errorf("%s: %w", catalogAsset, err)
		}
		target := filepath.Join(dir, filepath.FromSlash(name))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(out, io.LimitReader(tr, maxCatalogBytes+1))
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		default:
			// Symlinks, devices and friends have no place in a catalog of
			// YAML. Refusing the whole archive is safer than skipping the
			// entry: a tarball that needs one is not the artifact we ship.
			return fmt.Errorf("%s: unsupported entry type %d for %q", catalogAsset, hdr.Typeflag, name)
		}
	}
}

// safeEntryName rejects archive paths that are absolute or escape dir.
func safeEntryName(name string) error {
	switch {
	case name == "", name == ".":
		return fmt.Errorf("empty entry name")
	case strings.HasPrefix(name, "/"):
		return fmt.Errorf("%q is an absolute path", name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return fmt.Errorf("%q contains a parent-directory component", name)
		}
	}
	return nil
}

// verifyFileSum compares a downloaded file against the digest checksums.txt
// recorded for it. On mismatch the file is removed: a corrupt download must
// not be mistaken for a verified one by whatever runs next.
func verifyFileSum(path, expected string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open download: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("hash download: %w", err)
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != strings.ToLower(strings.TrimSpace(expected)) {
		os.Remove(path)
		return fmt.Errorf("checksum mismatch for %s: expected %s, got %s", catalogAsset, expected, actual)
	}
	return nil
}

// parseSums reads sha256sum-format lines into an asset→digest map.
func parseSums(text string) (map[string]string, error) {
	out := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("malformed checksums.txt line: %q", line)
		}
		name := strings.TrimPrefix(fields[1], "*")
		out[name] = fields[0]
	}
	if len(out) == 0 {
		return nil, errors.New("checksums.txt lists no assets")
	}
	return out, nil
}

// tagFromPath extracts the release tag from a /releases/download/<tag>/ URL
// path, or "" when the path is not one.
func tagFromPath(path string) string {
	parts := strings.Split(path, "/")
	for i := 0; i+2 < len(parts); i++ {
		if parts[i] == "releases" && parts[i+1] == "download" {
			return parts[i+2]
		}
	}
	return ""
}

// validTag reports whether tag is safe as a single directory name. Git tags
// permit slashes, which would escape the per-tag cache layout.
func validTag(tag string) bool {
	if tag == "" || strings.Contains(tag, "/") || strings.Contains(tag, "..") {
		return false
	}
	for _, r := range tag {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '-', r == '_', r == '+':
		default:
			return false
		}
	}
	return true
}

// cached returns the catalog root for an already-fetched tag.
func (r *Resolver) cached(tag string) (string, bool) {
	dir := filepath.Join(r.cacheRoot(), tag)
	if isPopulated(dir) {
		return dir, true
	}
	return "", false
}

// newestCached returns the highest-versioned cached catalog, for the
// fallback path. Version order is CompareVersions', not lexical: "v0.10.0"
// sorts before "v0.9.0" as a string and after it as a version.
func (r *Resolver) newestCached() (root, tag string, ok bool) {
	entries, err := os.ReadDir(r.cacheRoot())
	if err != nil {
		return "", "", false
	}
	best := ""
	for _, e := range entries {
		// ".fetch-" staging dirs are skipped by the dot prefix; a crashed
		// fetch must not be mistaken for a cached release.
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || !validTag(e.Name()) || !isPopulated(filepath.Join(r.cacheRoot(), e.Name())) {
			continue
		}
		if best == "" || verifier.CompareVersions(strings.TrimPrefix(e.Name(), "v"), strings.TrimPrefix(best, "v")) > 0 {
			best = e.Name()
		}
	}
	if best == "" {
		return "", "", false
	}
	return filepath.Join(r.cacheRoot(), best), best, true
}

// embedded materialises the compiled-in catalog under
// <AESHome>/share/<version>/tools, the same layout a released binary has
// always used.
func (r *Resolver) embedded(persist bool) (*Catalog, error) {
	if r.Embedded == nil {
		return nil, errors.New("no embedded catalog is available in this build")
	}
	catalogRoot := filepath.Join(r.AESHome, "share", r.Version, "tools")
	if isPopulated(catalogRoot) {
		// Already materialised by an earlier run: reading it writes
		// nothing, so a dry run may use it as-is.
		return &Catalog{Root: catalogRoot, Source: embeddedSource(r.Version)}, nil
	}
	if !persist {
		// I6: a dry run changes nothing. Materialising into
		// AES_HOME wrote ~70 files on a `--dry-run` (retest B-9);
		// stage into a temp directory instead and let Release
		// remove it, exactly as a non-persisting remote fetch does.
		tmp, err := os.MkdirTemp("", "aes-embedded-catalog-")
		if err != nil {
			return nil, fmt.Errorf("preparing the embedded catalog: %w", err)
		}
		root := filepath.Join(tmp, "tools")
		if err := materialise(r.Embedded, root); err != nil {
			os.RemoveAll(tmp)
			return nil, fmt.Errorf("preparing the embedded catalog: %w", err)
		}
		return &Catalog{
			Root:    root,
			Source:  embeddedSource(r.Version),
			cleanup: func() { os.RemoveAll(tmp) },
		}, nil
	}
	if err := materialise(r.Embedded, catalogRoot); err != nil {
		return nil, fmt.Errorf("preparing the embedded catalog: %w", err)
	}
	return &Catalog{Root: catalogRoot, Source: embeddedSource(r.Version)}, nil
}

func embeddedSource(version string) string {
	if version == "" {
		return "embedded"
	}
	return "embedded@" + version
}

// materialise writes an embedded fs.FS tree to dir, via a sibling staging
// directory and a rename, so an interrupted run cannot leave a
// half-copied catalog that later looks valid but incomplete.
func materialise(src func() (fs.FS, error), dir string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	staging := dir + ".tmp"
	if err := os.RemoveAll(staging); err != nil {
		return err
	}
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return err
	}

	tree, err := src()
	if err != nil {
		return err
	}
	if err := fs.WalkDir(tree, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(staging, filepath.FromSlash(p))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := fs.ReadFile(tree, p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	}); err != nil {
		os.RemoveAll(staging)
		return err
	}

	if err := os.RemoveAll(dir); err != nil {
		os.RemoveAll(staging)
		return err
	}
	return os.Rename(staging, dir)
}

// FindRepoRoot returns the aes source checkout's tools/ directory when aes
// runs inside one, or "" when it does not.
//
// The candidate must be aes's own module, not merely a Go project with a
// tools/ directory. "go.mod + populated tools/" was the old test, and it
// hijacked the catalog of any installed aes run inside a user's own Go
// project that keeps helper programs under tools/ — a common layout —
// failing as if the catalog were corrupt, or worse, loading the wrong
// one. The module path is the identity a checkout cannot fake by
// accident: it is the one line every aes checkout carries and no other
// project does.
func FindRepoRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		if data, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil {
			if modulePathOf(data) == "github.com/"+DefaultRepo {
				tools := filepath.Join(dir, "tools")
				if isPopulated(tools) {
					return tools
				}
			}
			return ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// modulePathOf extracts the module path from go.mod contents, or "" when
// there is no module line. Only the first field after "module" counts;
// a trailing comment is not part of the path.
func modulePathOf(goMod []byte) string {
	for _, line := range strings.Split(string(goMod), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) >= 2 && fields[0] == "module" {
			return fields[1]
		}
	}
	return ""
}

// isPopulated reports whether a directory actually has entries.
func isPopulated(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) > 0
}

func (r *Resolver) base() string {
	if r.Base != "" {
		return strings.TrimSuffix(r.Base, "/")
	}
	return DefaultBase
}

func (r *Resolver) repo() string {
	if r.Repo != "" {
		return strings.Trim(r.Repo, "/")
	}
	return DefaultRepo
}

func (r *Resolver) cacheRoot() string {
	return filepath.Join(r.AESHome, "catalog")
}

func (r *Resolver) httpClient() *http.Client {
	if r.Client != nil {
		return r.Client
	}
	return &http.Client{Timeout: catalogTimeout}
}

func (r *Resolver) log(format string, args ...any) {
	if r.Log != nil {
		fmt.Fprintf(r.Log, "aes: "+format+"\n", args...)
	}
}
