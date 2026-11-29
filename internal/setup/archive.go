package setup

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// extractRunner publishes a complete directory only after the archive, links,
// gzip checksum, and ownership marker have all been checked. The caller holds
// the pool lock, and has already verified the archive's release SHA-256.
func extractRunner(archivePath, destination string, marker instanceMarker) error {
	if _, err := os.Lstat(destination); err == nil {
		return fmt.Errorf("runner destination already exists: %s", destination)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	staging, err := os.MkdirTemp(filepath.Dir(destination), ".ghaset-extract-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if err := extractArchive(archivePath, staging); err != nil {
		return fmt.Errorf("extract runner: %w", err)
	}
	data, err := json.MarshalIndent(marker, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(staging, "setup-instance.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(append(data, '\n'))
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	// A second existence check also avoids replacing an unrelated empty directory.
	if _, err := os.Lstat(destination); err == nil {
		return fmt.Errorf("runner destination appeared during extraction: %s", destination)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(staging, destination)
}

type archiveLink struct {
	name   string
	target string
	kind   byte
}

func extractArchive(archivePath, root string) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()
	compressed, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer compressed.Close()
	reader := tar.NewReader(compressed)
	seen := make(map[string]byte)
	var links []archiveLink
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name, err := cleanArchiveName(header.Name)
		if err != nil {
			return err
		}
		if name == "." && header.Typeflag == tar.TypeDir {
			continue
		}
		if name == "." || name == "setup-instance.json" {
			return fmt.Errorf("reserved archive path: %q", header.Name)
		}
		if previous, ok := seen[name]; ok && (previous != tar.TypeDir || header.Typeflag != tar.TypeDir) {
			return fmt.Errorf("duplicate archive entry: %q", name)
		}
		seen[name] = header.Typeflag
		destination := filepath.Join(root, filepath.FromSlash(name))
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(destination, 0o700); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
				return err
			}
			// There are no symlinks in the staging tree until all files are written.
			output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, os.FileMode(header.Mode)&0o777)
			if err != nil {
				return err
			}
			_, copyErr := io.CopyN(output, reader, header.Size)
			closeErr := output.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		case tar.TypeSymlink, tar.TypeLink:
			target, err := cleanArchiveLink(name, header.Linkname, header.Typeflag)
			if err != nil {
				return err
			}
			links = append(links, archiveLink{name: name, target: target, kind: header.Typeflag})
		default:
			return fmt.Errorf("unsupported archive entry type %d: %q", header.Typeflag, name)
		}
	}
	// tar EOF can arrive before the gzip footer. Drain to validate the footer and
	// detect a truncated compressed stream before publishing any runner files.
	if _, err := io.Copy(io.Discard, compressed); err != nil {
		return err
	}
	// Build every parent before installing any symlink, so a link can never redirect
	// a subsequent directory/file creation outside the private staging tree.
	for _, link := range links {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, filepath.FromSlash(link.name))), 0o700); err != nil {
			return err
		}
	}
	if err := extractHardLinks(root, links); err != nil {
		return err
	}
	for _, link := range links {
		if link.kind == tar.TypeSymlink {
			if err := os.Symlink(filepath.FromSlash(link.target), filepath.Join(root, filepath.FromSlash(link.name))); err != nil {
				return err
			}
		}
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	for _, link := range links {
		if link.kind != tar.TypeSymlink {
			continue
		}
		resolved, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(link.name)))
		if err != nil {
			return fmt.Errorf("unresolvable archive symlink %q: %w", link.name, err)
		}
		relative, err := filepath.Rel(resolvedRoot, resolved)
		if err != nil || !filepath.IsLocal(relative) {
			return fmt.Errorf("archive symlink escapes its directory: %q", link.name)
		}
	}
	return nil
}

func cleanArchiveName(name string) (string, error) {
	if name == "" || strings.ContainsAny(name, "\\\x00") || path.IsAbs(name) {
		return "", fmt.Errorf("unsafe archive path: %q", name)
	}
	for _, component := range strings.Split(name, "/") {
		if component == ".." {
			return "", fmt.Errorf("archive path traversal: %q", name)
		}
	}
	clean := path.Clean(name)
	if !filepath.IsLocal(filepath.FromSlash(clean)) {
		return "", fmt.Errorf("unsafe archive path: %q", name)
	}
	return clean, nil
}

func cleanArchiveLink(name, target string, kind byte) (string, error) {
	if target == "" || strings.ContainsAny(target, "\\\x00") || path.IsAbs(target) {
		return "", fmt.Errorf("unsafe archive link %q -> %q", name, target)
	}
	resolved := path.Clean(target)
	if kind == tar.TypeSymlink {
		resolved = path.Clean(path.Join(path.Dir(name), target))
	}
	if !filepath.IsLocal(filepath.FromSlash(resolved)) {
		return "", fmt.Errorf("archive link escapes its directory: %q -> %q", name, target)
	}
	if kind == tar.TypeSymlink {
		return target, nil
	}
	return resolved, nil
}

func extractHardLinks(root string, links []archiveLink) error {
	var pending []archiveLink
	for _, link := range links {
		if link.kind == tar.TypeLink {
			pending = append(pending, link)
		}
	}
	for len(pending) != 0 {
		remaining := make([]archiveLink, 0, len(pending))
		for _, link := range pending {
			target := filepath.Join(root, filepath.FromSlash(link.target))
			info, err := os.Lstat(target)
			if errors.Is(err, os.ErrNotExist) {
				remaining = append(remaining, link)
				continue
			}
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("archive hardlink target is not a regular file: %q", link.target)
			}
			if err := os.Link(target, filepath.Join(root, filepath.FromSlash(link.name))); err != nil {
				return err
			}
		}
		if len(remaining) == len(pending) {
			return fmt.Errorf("unresolvable archive hardlink: %q", remaining[0].name)
		}
		pending = remaining
	}
	return nil
}
