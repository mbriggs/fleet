package store

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/mbriggs/fleet/internal/fleet"
)

// EnsureOwnerDir ensures path exists as a non-symlink directory with mode 0700.
func EnsureOwnerDir(path string) error {
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fleet.Forbidden(fmt.Sprintf("refusing to use symlinked directory %s", path))
		}
		if !info.IsDir() {
			return fleet.InvalidInput(fmt.Sprintf("expected directory at %s", path))
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(path, 0o700); mkErr != nil {
			return fleet.IOErr("creating "+path, mkErr)
		}
	} else {
		return fleet.IOErr("stat "+path, err)
	}
	if err := os.Chmod(path, 0o700); err != nil { //nolint:gosec // G302: owner-only 0700 directory requires execute bit for traversal
		return fleet.IOErr("chmod 0700 "+path, err)
	}
	return nil
}

// EnsureNoSymlinkComponents verifies no path component under root along rel is a symlink
// and returns filepath.Join(root, rel).
func EnsureNoSymlinkComponents(root, rel string) (string, error) {
	cleaned := filepath.Clean(rel)
	if cleaned == "." || cleaned == "" {
		return root, nil
	}
	cur := root
	for _, part := range strings.Split(filepath.ToSlash(cleaned), "/") {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", fleet.Forbidden(fmt.Sprintf("refusing to follow symlink at %s", cur))
		}
	}
	return cur, nil
}

// ReadBytesNoSymlink opens a regular file with O_NOFOLLOW and reads at most maxBytes.
// Returns (nil, false, nil) when the file does not exist.
func ReadBytesNoSymlink(path string, maxBytes int) ([]byte, bool, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil, false, nil
		}
		if errors.Is(err, syscall.ELOOP) {
			return nil, false, fleet.Forbidden("refusing to follow symlink " + path)
		}
		return nil, false, fleet.IOErr("reading "+path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, false, fleet.IOErr("stat "+path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, fleet.Forbidden("refusing to read non-regular file " + path)
	}
	if info.Size() > int64(maxBytes) {
		return nil, false, fleet.InvalidInput(fmt.Sprintf("file %s exceeds maximum size of %d bytes", path, maxBytes))
	}

	limit := int64(maxBytes) + 1
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, false, fleet.IOErr("reading "+path, err)
	}
	if len(data) > maxBytes {
		return nil, false, fleet.InvalidInput(fmt.Sprintf("file %s exceeds maximum size of %d bytes", path, maxBytes))
	}
	return data, true, nil
}

// ReadFileNoSymlink reads a UTF-8 regular file without following symlinks.
// Returns ("", false, nil) when the file does not exist.
func ReadFileNoSymlink(path string, maxBytes int) (string, bool, error) {
	data, exists, err := ReadBytesNoSymlink(path, maxBytes)
	if err != nil || !exists {
		return "", exists, err
	}
	if !utf8.Valid(data) {
		return "", false, fleet.InvalidInput(fmt.Sprintf("file %s is not valid UTF-8", path))
	}
	return string(data), true, nil
}

func ensureSafeParentDir(path string) (string, error) {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", fleet.Forbidden("refusing to overwrite symlink " + path)
	}
	parent := filepath.Dir(path)
	if parent == "" || parent == path {
		return "", fleet.InvalidInput(fmt.Sprintf("path '%s' has no parent directory", path))
	}
	if pInfo, err := os.Lstat(parent); err == nil {
		if pInfo.Mode()&os.ModeSymlink != 0 {
			return "", fleet.Forbidden("refusing to write under symlinked parent " + parent)
		}
		return parent, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fleet.IOErr("stat "+parent, err)
	}
	if mkErr := os.MkdirAll(parent, 0o700); mkErr != nil {
		return "", fleet.IOErr("creating "+parent, mkErr)
	}
	return parent, nil
}

func prepareTempFile(path string, data []byte) (string, error) {
	parent, err := ensureSafeParentDir(path)
	if err != nil {
		return "", err
	}
	base := filepath.Base(path)
	if base == "" || base == "." || base == "/" {
		base = "fleet-file"
	}
	tmp, err := os.CreateTemp(parent, "."+base+".tmp.*")
	if err != nil {
		return "", fleet.IOErr("creating temp file in "+parent, err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := writeAndSyncTemp(tmp, path, data); err != nil {
		cleanup()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", fleet.IOErr("closing temp file for "+path, err)
	}
	return tmpPath, nil
}

func writeAndSyncTemp(tmp *os.File, path string, data []byte) error {
	if err := tmp.Chmod(0o600); err != nil {
		return fleet.IOErr("chmod 0600 "+path, err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fleet.IOErr("writing temp file for "+path, err)
	}
	if err := tmp.Sync(); err != nil {
		return fleet.IOErr("syncing temp file for "+path, err)
	}
	return nil
}

// AtomicWrite writes data to a 0600 sibling temp file and atomically renames it into place.
func AtomicWrite(path string, data []byte) error {
	tmpPath, err := prepareTempFile(path, data)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fleet.IOErr("persisting "+path, err)
	}
	return nil
}

// AtomicWriteNoClobber atomically creates path only if it does not already exist.
// Returns (true, nil) if newly created, (false, nil) if path already existed.
func AtomicWriteNoClobber(path string, data []byte) (bool, error) {
	tmpPath, err := prepareTempFile(path, data)
	if err != nil {
		return false, err
	}
	defer func() { _ = os.Remove(tmpPath) }()

	if err := os.Link(tmpPath, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, fleet.IOErr("persisting "+path, err)
	}
	return true, nil
}

// TightenOwnerOnlyPerms tightens any regular file with group/world permissions to 0600.
func TightenOwnerOnlyPerms(path string) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	perm := info.Mode().Perm()
	if perm&0o077 != 0 {
		slog.Warn("tightening overly permissive file mode to 0600",
			"path", path,
			"mode", fmt.Sprintf("%04o", perm),
		)
		_ = os.Chmod(path, 0o600)
	}
}

// RemoveRegularFile removes a regular file, refusing symlinks and non-regular files.
func RemoveRegularFile(path, entity, label string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fleet.NotFound(entity, label)
		}
		return fleet.IOErr("stat "+path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fleet.Forbidden(fmt.Sprintf("refusing to delete symlinked %s file %s", entity, path))
	}
	if !info.Mode().IsRegular() {
		return fleet.NotFound(entity, label)
	}
	if err := os.Remove(path); err != nil {
		return fleet.IOErr("removing "+path, err)
	}
	return nil
}
