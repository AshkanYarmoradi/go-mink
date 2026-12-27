package commands

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// openProjectDir creates and opens a directory through the project root.
// Keep file operations relative to the returned handle so a replaced parent
// symlink can't redirect a write after path validation.
func openProjectDir(root, dir string) (*os.Root, error) {
	project, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = project.Close() }()
	return openProjectSubdir(project, dir)
}

func openProjectSubdir(project *os.Root, dir string) (*os.Root, error) {
	// os.Root rejects absolute links, even to a directory inside the
	// project. Use the verified relative target for both operations.
	rel, err := relativeInsideDir(project.Name(), dir)
	if err != nil {
		return nil, err
	}
	if err := project.MkdirAll(rel, 0o755); err != nil {
		return nil, err
	}
	return project.OpenRoot(rel)
}

// createProjectFile creates a new, non-sensitive source file or placeholder.
// Exclusive creation also rejects dangling symlinks.
func createProjectFile(dir *os.Root, name string, data []byte) error {
	f, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = dir.Remove(name)
	}
	return err
}

// replaceProjectFile never truncates the previous inode, even if it is
// hard-linked elsewhere or swapped for a symlink during generation.
func replaceProjectFile(dir *os.Root, name string, data []byte) error {
	info, err := dir.Lstat(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("refusing to overwrite non-regular file %q", name)
	}
	tmp := ".mink-" + rand.Text()
	if err := createProjectFile(dir, tmp, data); err != nil {
		return err
	}
	if err := dir.Rename(tmp, name); err != nil {
		_ = dir.Remove(tmp)
		return err
	}
	return nil
}

// ensureInsideDir verifies that path, once made absolute, cleaned and with
// symbolic links resolved, lies inside root (or is root itself). It is the
// containment check applied to every file location the CLI derives from
// untrusted input: values read from mink.yaml and rows read back from the
// migrations table.
//
// Relative paths are resolved against the current working directory, matching
// how the CLI has always interpreted them. The check is not purely lexical: a
// symbolic link inside the project (for example <root>/internal/link pointing
// at a directory elsewhere) would otherwise let a configured output path
// escape the root while looking contained. Both root and path therefore have
// their symlinks evaluated first — see resolvePath for how a path whose tail
// does not exist yet is handled — and the containment test runs on the
// resolved locations. A path that resolves to a different volume, to an
// ancestor of root, or to a sibling tree is rejected with an error that names
// both the offending path and the root it had to stay in.
func ensureInsideDir(root, path string) error {
	_, err := relativeInsideDir(root, path)
	return err
}

func relativeInsideDir(root, path string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve root %q: %w", root, err)
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve path %q: %w", path, err)
	}

	realRoot, err := resolvePath(absRoot)
	if err != nil {
		return "", fmt.Errorf("resolve root %q: %w", root, err)
	}
	realPath, err := resolvePath(absPath)
	if err != nil {
		return "", fmt.Errorf("resolve path %q: %w", path, err)
	}

	rel, err := filepath.Rel(realRoot, realPath)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("path %q resolves outside %q", path, absRoot)
	}
	return rel, nil
}

// resolvePath returns path with symbolic links evaluated. path must be
// absolute and cleaned (as filepath.Abs returns it).
//
// The locations the CLI checks are usually about to be created, so the whole
// path cannot simply be handed to filepath.EvalSymlinks: it fails on anything
// that does not exist. Instead the longest existing prefix of path is found by
// walking up one component at a time, that prefix is resolved with
// EvalSymlinks, and the not-yet-created tail is appended back lexically. The
// tail cannot hide a link because none of it exists yet; everything that does
// exist — including a link whose target is outside the tree — is resolved to
// where it really points.
//
// A prefix that exists but cannot be resolved (a dangling link, a link loop)
// is an error rather than a pass: os.MkdirAll would follow such a link to
// wherever it points, so the location must not be approved. When nothing on
// the way up exists at all (for example a volume that is not mounted) there
// are no links to follow, and the lexical path is returned unchanged.
func resolvePath(path string) (string, error) {
	prefix := path
	tail := ""
	for {
		if _, err := os.Lstat(prefix); err == nil {
			resolved, err := filepath.EvalSymlinks(prefix)
			if err != nil {
				return "", err
			}
			return filepath.Join(resolved, tail), nil
		} else if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return "", err
		}

		parent := filepath.Dir(prefix)
		if parent == prefix {
			return path, nil
		}
		tail = filepath.Join(filepath.Base(prefix), tail)
		prefix = parent
	}
}
