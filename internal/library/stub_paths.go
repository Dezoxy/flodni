package library

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"

	"flodni/internal/vfs"
)

func localMediaPath(dir, path string) (string, error) {
	rel, err := filepath.Rel(dir, path)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return "", errf(http.StatusBadRequest, "stub path escapes the media directory")
	}
	return rel, nil
}

func (m *Manager) openTVRootForWrite() (*os.Root, error) {
	if err := os.MkdirAll(m.cfg.TVDir, 0755); err != nil {
		return nil, err
	}
	return os.OpenRoot(m.cfg.TVDir)
}

func (m *Manager) openTVRoot() (*os.Root, error) {
	root, err := os.OpenRoot(m.cfg.TVDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return root, err
}

// A Remove path can have an alias to another configured media directory.
// Resolve only its parent, then access the final component through a root.
func (m *Manager) openAliasedMediaStub(path string) (*os.Root, string, error) {
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return nil, "", err
	}
	resolved := filepath.Join(parent, filepath.Base(path))
	for _, dir := range m.mediaDirs() {
		realDir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			continue
		}
		rel, err := localMediaPath(realDir, resolved)
		if err != nil {
			continue
		}
		root, err := os.OpenRoot(realDir)
		return root, rel, err
	}
	return nil, "", errf(http.StatusBadRequest, "stub path escapes the media directories")
}

func readStubAt(root *os.Root, rel string) (stub, error) {
	data, _, err := vfs.ReadStubBytesAt(root, rel)
	if err != nil {
		return stub{}, err
	}
	return parseStub(data)
}

// Paths discovered by a hash walk use lexical paths within the configured
// directories. The walk never descends into a symlink.
func (m *Manager) openWalkedMediaStub(path string, roots map[string]*os.Root) (*os.Root, string, error) {
	for _, dir := range m.mediaDirs() {
		rel, err := localMediaPath(dir, path)
		if err != nil {
			continue
		}
		if root := roots[dir]; root != nil {
			return root, rel, nil
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return nil, "", err
		}
		roots[dir] = root
		return root, rel, nil
	}
	return nil, "", errf(http.StatusBadRequest, "stub path escapes the media directories")
}
