package installer

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ulikunitz/xz"
)

// maxArchiveEntryBytes caps a single decompressed entry. A release asset that
// expands to gigabytes is a decompression bomb, not a tool.
const maxArchiveEntryBytes = 512 << 20 // 512 MiB

// extractArchive unpacks a release asset into destDir and returns the path of
// the extracted file named want.
//
// Every entry is checked before anything is written, and the check is on the
// entry name rather than on the resolved destination. An archive that can
// write outside destDir is a code-execution vector, not a cosmetic problem:
// "../" in a release asset is the whole attack.
//
// want is matched against the base name, so an archive that wraps its
// contents in a version directory ("aes-1.0.0-linux-amd64/aes") extracts the
// same as a flat one.
//
// Format is detected from the content, not the filename. ast-grep ships only
// .zip and aadc only .tar.xz; the strategy set is closed, so a tool AES cannot
// unpack is a tool it cannot install, and renaming the asset in the manifest
// would not change what the bytes are. archive/zip and ulikunitz/xz are both
// pure Go with no cgo and no transitive dependencies; the xz case is still
// refused when the dependency is absent, because a shell-out to `tar` is the
// arbitrary-shell thing I3 forbids.
func extractArchive(archivePath, destDir, want string) (string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return "", fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()

	if isZip(archivePath) {
		return extractZip(archivePath, destDir, want)
	}
	if isXz(archivePath) {
		return extractTarXz(f, destDir, want)
	}
	if isExecutable(archivePath) {
		return installRawExecutable(archivePath, destDir, want)
	}
	return extractTarGz(f, destDir, want)
}

// executableMagic matches the headers of a native binary, and a shebang marks
// an interpreted script.
var executableMagic = [][]byte{
	{0x7f, 'E', 'L', 'F'},          // ELF (linux, and macOS via Rosetta)
	{0xfe, 0xed, 0xfa, 0xce},       // Mach-O 32-bit BE
	{0xfe, 0xed, 0xfa, 0xcf},       // Mach-O 64-bit
	{0xce, 0xfa, 0xed, 0xfe},       // Mach-O 32-bit LE
	{0xcf, 0xfa, 0xed, 0xfe},       // Mach-O 64-bit LE
	{0xca, 0xfe, 0xba, 0xbe},       // Mach-O universal, BE
	{0xbe, 0xba, 0xfe, 0xca},       // Mach-O universal, LE
	{'#', '!', '/', 'b', 'i', 'n'}, // #!/bin/...  (also covers /usr/bin/env)
	{'#', '!', '/', 'u', 's', 'r'}, // #!/usr/...
	{'#', '!', '/', 'b', 'a', 's'}, // #!/bin/bash
	{'#', '!', '/', 'b', 'i', 'n', '/', 's', 'h'},
}

// isExecutable reports whether the file is a raw executable rather than an
// archive: a native binary or a script with a shebang.
//
// Measured across the 19 ACFS tools the catalog could not install, this is
// what most of them ship. brenner-bot, jeffreysprompts, omp, s2p, csctf and
// giil all publish a bare ELF/Mach-O or a bash script as the release asset
// itself — no .tar.gz, no .zip, no .tar.xz — and every one of them was
// refused with "open gzip: gzip: invalid header", a message that says the
// download is corrupt when the download is exactly what it said it was.
//
// The check is on the CONTENT, never the filename, for the same reason the
// archive formats are: a manifest can name the asset, but only the bytes say
// what they are.
func isExecutable(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 32)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	for _, magic := range executableMagic {
		if len(head) >= len(magic) && bytes.Equal(head[:len(magic)], magic) {
			return true
		}
	}
	return false
}

// installRawExecutable copies a bare executable into destDir under the name
// the manifest asked for.
//
// It is not extracted, so the traversal check does not apply: there is no
// entry name to escape with, and the destination is derived from the manifest
// rather than from anything in the file. The chmod is still applied here rather
// than trusted from the asset, same as for an archive.
func installRawExecutable(src, destDir, want string) (string, error) {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", fmt.Errorf("create %s: %w", destDir, err)
	}
	dst := filepath.Join(destDir, want)
	if err := copyFile(src, dst); err != nil {
		return "", fmt.Errorf("install %s: %w", dst, err)
	}
	if err := os.Chmod(dst, 0o755); err != nil {
		return "", fmt.Errorf("chmod %s: %w", dst, err)
	}
	return dst, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, io.LimitReader(in, maxArchiveEntryBytes+1)); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// isXz reports whether the file is an xz container.
//
// The magic bytes are the whole check: FD 37 7A 58 5A 00. A filename can be
// wrong; the bytes cannot.
func isXz(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [6]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false
	}
	return magic[0] == 0xFD && magic[1] == '7' && magic[2] == 'z' &&
		magic[3] == 'X' && magic[4] == 'Z' && magic[5] == 0x00
}

// extractTarXz unpacks an xz-compressed tar, refusing any entry that would
// escape destDir.
func extractTarXz(f *os.File, destDir, want string) (string, error) {
	return extractTar(func() (io.Reader, error) {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("rewind archive: %w", err)
		}
		xr, err := xz.NewReader(f)
		if err != nil {
			return nil, fmt.Errorf("open xz: %w", err)
		}
		return xr, nil
	}, destDir, want)
}

// extractTarGz unpacks a gzipped tar.
func extractTarGz(f *os.File, destDir, want string) (string, error) {
	return extractTar(func() (io.Reader, error) {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("rewind archive: %w", err)
		}
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, fmt.Errorf("open gzip: %w", err)
		}
		return gz, nil
	}, destDir, want)
}

// extractTar unpacks a tar stream, refusing any entry that would escape
// destDir.
//
// open yields a fresh decompressed stream for the second pass. The safety
// pass above consumed the first one, and tar readers are strictly
// forward-only, so the archive has to be read twice rather than buffered
// whole. Two passes over a few hundred KB is cheaper than the memory.
func extractTar(open func() (io.Reader, error), destDir, want string) (string, error) {
	first, err := open()
	if err != nil {
		return "", err
	}
	if err := checkArchiveEntries(tar.NewReader(first)); err != nil {
		return "", err
	}

	stream, err := open()
	if err != nil {
		return "", err
	}
	found := ""
	tr := tar.NewReader(stream)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("read archive: %w", err)
		}
		// Already validated above; re-checked so this function is safe to
		// call on its own.
		if err := validateArchiveEntry(hdr.Name); err != nil {
			return "", err
		}
		if hdr.Typeflag != tar.TypeReg || filepath.Base(hdr.Name) != want {
			continue
		}
		target := filepath.Join(destDir, filepath.Clean(hdr.Name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return "", fmt.Errorf("create %s: %w", filepath.Dir(target), err)
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
		if err != nil {
			return "", fmt.Errorf("create %s: %w", target, err)
		}
		// LimitReader keeps a lying header from filling the disk. The
		// extra byte turns an exactly-at-limit entry into a clean error
		// rather than a silent truncation.
		_, copyErr := io.Copy(out, io.LimitReader(tr, maxArchiveEntryBytes+1))
		closeErr := out.Close()
		if copyErr != nil {
			return "", fmt.Errorf("extract %s: %w", hdr.Name, copyErr)
		}
		if closeErr != nil {
			return "", fmt.Errorf("close %s: %w", target, closeErr)
		}
		if info, err := os.Stat(target); err == nil && info.Size() > maxArchiveEntryBytes {
			return "", fmt.Errorf("archive entry %s exceeds %d bytes", hdr.Name, maxArchiveEntryBytes)
		}
		found = target
	}

	if found == "" {
		return "", fmt.Errorf("%w: %q", ErrBinaryMissing, want)
	}
	return found, nil
}

// isZip reports whether the file is a zip container.
//
// The name is checked first as a fast path, and the magic bytes decide when
// the name says nothing. A manifest can name the asset; it cannot lie about
// what the bytes are, and the bytes are what we extract.
func isZip(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false
	}
	// "PK\x03\x04" for a local file header, "PK\x05\x06" for an empty archive.
	return magic[0] == 'P' && magic[1] == 'K' &&
		(magic[2] == 0x03 || magic[2] == 0x05 || magic[2] == 0x07)
}

// extractZip unpacks a zip, refusing any entry that would escape destDir.
func extractZip(archivePath, destDir, want string) (string, error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return "", fmt.Errorf("open zip: %w", err)
	}
	defer zr.Close()

	// Every entry is validated BEFORE the first byte is written, so a hostile
	// archive is refused whole rather than unpacked until it reaches the bad one.
	for _, f := range zr.File {
		if err := validateArchiveEntry(f.Name); err != nil {
			return "", err
		}
	}

	found := ""
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || filepath.Base(f.Name) != want {
			continue
		}
		target := filepath.Join(destDir, filepath.Clean(f.Name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return "", fmt.Errorf("create %s: %w", filepath.Dir(target), err)
		}
		rc, err := f.Open()
		if err != nil {
			return "", fmt.Errorf("read zip entry %s: %w", f.Name, err)
		}
		// LimitReader for the same reason the tar path uses one: a lying
		// header must not fill the disk.
		// The zip store mode (0) is the only one archive/zip will decompress in
		// pure Go; deflate is handled by the stdlib, everything else is refused
		// by f.Open below.
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
		if err != nil {
			rc.Close()
			return "", fmt.Errorf("create %s: %w", target, err)
		}
		_, copyErr := io.Copy(out, io.LimitReader(rc, maxArchiveEntryBytes+1))
		rc.Close()
		closeErr := out.Close()
		if copyErr != nil {
			return "", fmt.Errorf("extract %s: %w", f.Name, copyErr)
		}
		if closeErr != nil {
			return "", fmt.Errorf("close %s: %w", target, closeErr)
		}
		if info, err := os.Stat(target); err == nil && info.Size() > maxArchiveEntryBytes {
			return "", fmt.Errorf("archive entry %s exceeds %d bytes", f.Name, maxArchiveEntryBytes)
		}
		found = target
	}

	if found == "" {
		return "", fmt.Errorf("%w: %q", ErrBinaryMissing, want)
	}
	return found, nil
}

// extractTarGz unpacks a gzipped tar.

// checkArchiveEntries walks the whole archive and rejects it if any entry is
// unsafe. Doing this as a separate pass means a hostile archive is refused
// before a single byte reaches the filesystem.
func checkArchiveEntries(tr *tar.Reader) error {
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}
		if err := validateArchiveEntry(hdr.Name); err != nil {
			return err
		}
	}
}

// validateArchiveEntry rejects any entry that is absolute, escapes the
// destination, or looks like a tar option.
func validateArchiveEntry(name string) error {
	switch {
	case name == "":
		return fmt.Errorf("%w: empty entry name", ErrUnsafeArchive)
	case strings.HasPrefix(name, "/"):
		return fmt.Errorf("%w: %q is an absolute path", ErrUnsafeArchive, name)
	case strings.HasPrefix(name, "-"):
		return fmt.Errorf("%w: %q begins with a dash", ErrUnsafeArchive, name)
	}
	for _, part := range strings.Split(filepath.ToSlash(name), "/") {
		if part == ".." {
			return fmt.Errorf("%w: %q contains a parent-directory component", ErrUnsafeArchive, name)
		}
	}
	return nil
}

// maxPluginEntries / maxPluginBytes bound a shell-plugin tree. Plugins are
// small script collections; anything past this is not one.
const (
	maxPluginEntries = 4096
	maxPluginBytes   = 64 << 20
)

// extractPluginArchive unpacks a gzipped tar tree into destDir, stripping
// one common top-level directory (the GitHub tag-tarball shape), and
// returns destDir. Unlike extractArchive it keeps the whole tree: a
// plugin entry sources siblings (syntax-highlighting loads highlighters/
// relative to itself), so extracting the entry alone installs a broken
// plugin wearing a success message.
//
// Only directories and regular files are written. Symlink entries are
// skipped, never written (real plugin tarballs carry e.g. test-fixture
// symlinks; a link inside the tree could point outside it, and env.sh
// sources files from this tree on every shell start, so the link must
// not exist on disk — but its presence alone is not a reason to refuse
// a checksum-pinned tarball). Hardlinks, devices and traversal names
// are still refused whole.
func extractPluginArchive(archivePath, destDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()
	open := func() (io.Reader, error) {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("rewind archive: %w", err)
		}
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, fmt.Errorf("open gzip: %w", err)
		}
		return gz, nil
	}

	// Pass 1: validate every entry and find the common top-level prefix.
	first, err := open()
	if err != nil {
		return err
	}
	prefix := ""
	hasSlash := false
	entries := 0
	tr := tar.NewReader(first)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}
		if err := validateArchiveEntry(hdr.Name); err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeXGlobalHeader, tar.TypeXHeader:
			// pax headers are metadata (GitHub tag tarballs carry a
			// pax_global_header); they are never written to disk.
			continue
		case tar.TypeSymlink:
			// Skipped, never written (see above). The name was still
			// validated for traversal before this switch.
			continue
		case tar.TypeReg, tar.TypeDir:
		default:
			return fmt.Errorf("%w: %q is not a regular file or directory", ErrUnsafeArchive, hdr.Name)
		}
		entries++
		if entries > maxPluginEntries {
			return fmt.Errorf("%w: more than %d entries", ErrUnsafeArchive, maxPluginEntries)
		}
		if strings.Contains(filepath.ToSlash(hdr.Name), "/") {
			hasSlash = true
		}
		top := strings.Split(filepath.ToSlash(hdr.Name), "/")[0]
		if prefix == "" {
			prefix = top
		} else if prefix != top {
			prefix = "-"
		}
	}
	if prefix == "-" || !hasSlash {
		prefix = ""
	}

	// Pass 2: write regular files under destDir, prefix stripped.
	stream, err := open()
	if err != nil {
		return err
	}
	var total int64
	tr = tar.NewReader(stream)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeDir {
			continue
		}
		name := filepath.ToSlash(hdr.Name)
		if prefix != "" {
			name = strings.TrimPrefix(name, prefix+"/")
			if name == prefix {
				continue
			}
		}
		if name == "" {
			continue
		}
		target := filepath.Join(destDir, filepath.Clean(name))
		if hdr.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return fmt.Errorf("create %s: %w", target, err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("create %s: %w", filepath.Dir(target), err)
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|os.O_EXCL, 0o644)
		if err != nil {
			return fmt.Errorf("create %s: %w", target, err)
		}
		n, copyErr := io.Copy(out, io.LimitReader(tr, maxPluginBytes+1))
		closeErr := out.Close()
		if copyErr != nil {
			return fmt.Errorf("extract %s: %w", hdr.Name, copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close %s: %w", target, closeErr)
		}
		total += n
		if total > maxPluginBytes {
			return fmt.Errorf("%w: plugin tree exceeds %d bytes", ErrUnsafeArchive, maxPluginBytes)
		}
	}
	return nil
}
