package daemon

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"flodni/internal/catalog/mediaserver"
	"flodni/internal/vfs"
)

// subtitlePartMatcher authorizes Plex media by its full path. The path map
// identifies library files visible in this process and can also translate the
// FUSE mount prefix between namespaces. Checking an original stub never opens a
// virtual video or depends on its name being the same as the library symlink.
type subtitlePartMatcher struct {
	source     *os.Root
	mount      string
	pathMap    map[string]string
	roots      map[string]*os.Root
	unreadable bool
}

func newSubtitlePartMatcher(source, mount string, pathMap map[string]string) (*subtitlePartMatcher, error) {
	mount, err := filepath.Abs(mount)
	if err != nil {
		return nil, errors.New("cannot establish the Flodni mount path")
	}
	root, err := os.OpenRoot(source)
	if err != nil {
		return nil, errors.New("cannot open the Flodni source directory")
	}
	return &subtitlePartMatcher{source: root, mount: mount, pathMap: pathMap, roots: make(map[string]*os.Root)}, nil
}

func (m *subtitlePartMatcher) close() {
	_ = m.source.Close()
	for _, root := range m.roots {
		_ = root.Close()
	}
}

// identity requires all versions and parts to belong to Flodni. It describes
// the torrent files, so renaming or remapping a library path does not turn a
// previous Analyze into a new submission for the same media.
func (m *subtitlePartMatcher) identity(item mediaserver.PlexLeaf, kind string) string {
	if item.Type != kind || item.RatingKey <= 0 || len(item.Media) == 0 {
		return ""
	}
	var parts []string
	for _, media := range item.Media {
		if len(media.Parts) == 0 || !subtitleMKVContainer(media.Container) {
			return ""
		}
		for _, part := range media.Parts {
			if !subtitleMKVContainer(part.Container) {
				return ""
			}
			id := m.partIdentity(part.File)
			if id == "" {
				return ""
			}
			parts = append(parts, id)
		}
	}
	slices.Sort(parts)
	return subtitleDigest([]byte(strings.Join(parts, "\n")))
}

func subtitleMKVContainer(container string) bool {
	return container == "" || strings.EqualFold(container, "mkv") || strings.EqualFold(container, "matroska")
}

func (m *subtitlePartMatcher) partIdentity(plexPath string) string {
	if !filepath.IsAbs(plexPath) || filepath.Clean(plexPath) != plexPath || !strings.EqualFold(filepath.Ext(plexPath), ".mkv") {
		return ""
	}
	local, rootPath, rel := m.translate(plexPath)
	if _, underMount := subtitleRelativePath(m.mount, local); underMount {
		return m.stub(local)
	}
	return m.stub(m.libraryTarget(plexPath, rootPath, rel))
}

func (m *subtitlePartMatcher) libraryTarget(plexPath, rootPath, rel string) string {
	// Never inspect arbitrary paths advertised by PMS. Only an explicit map
	// permits reading the corresponding local library symlink.
	if rootPath == "" || rel == "." {
		return ""
	}
	root := m.roots[rootPath]
	if root == nil {
		var err error
		root, err = os.OpenRoot(rootPath)
		if err != nil {
			m.unreadable = true
			return ""
		}
		m.roots[rootPath] = root
	}
	if !subtitlePathParents(root, rel) {
		return ""
	}
	target, err := root.Readlink(rel)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			m.unreadable = true
		}
		return ""
	}
	if !filepath.IsAbs(target) {
		if !cleanRelativeSubtitleTarget(target) {
			return ""
		}
		// Relative links are interpreted by Plex from the reported parent in
		// its namespace before a mapping translates the destination.
		target = filepath.Join(filepath.Dir(plexPath), target)
	} else if filepath.Clean(target) != target {
		return ""
	}
	resolved, _, _ := m.translate(target)
	return resolved
}

func (m *subtitlePartMatcher) translate(path string) (local, root, relative string) {
	local = path
	best := ""
	for prefix, dir := range m.pathMap {
		if len(prefix) <= len(best) {
			continue
		}
		if rel, ok := subtitleRelativePath(prefix, path); ok {
			best, root, relative = prefix, dir, rel
			local = filepath.Join(dir, rel)
		}
	}
	return local, root, relative
}

func (m *subtitlePartMatcher) stub(path string) string {
	meta, _ := m.stubMetadata(path)
	if meta == nil {
		return ""
	}
	hash, index := vfs.ExtractHashAndIndex(meta.URL)
	if hash != "" {
		return fmt.Sprintf("%s:%d:%d", hash, index, meta.Size)
	}
	return subtitleDigest([]byte(fmt.Sprintf("%s:%d", meta.URL, meta.Size)))
}

func (m *subtitlePartMatcher) stubMetadata(path string) (*vfs.FileMetadata, os.FileInfo) {
	const maxStubSize = 64 << 10
	rel, ok := subtitleRelativePath(m.mount, path)
	if !ok || !isStubPath(rel) || !subtitlePathParents(m.source, rel) {
		return nil, nil
	}
	before, err := m.source.Lstat(rel)
	if err != nil || !before.Mode().IsRegular() || before.Size() > maxStubSize {
		return nil, nil
	}
	// Nonblocking open also handles a stub swapped with a FIFO after Lstat.
	f, err := m.source.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) || info.Size() > maxStubSize {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxStubSize+1))
	if err != nil || len(data) > maxStubSize {
		return nil, nil
	}
	meta, err := vfs.ParseVideoMetadata(data, info, rel, "tv")
	if err != nil {
		return nil, nil
	}
	return meta, info
}

func subtitlePathParents(root *os.Root, rel string) bool {
	for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
		info, err := root.Lstat(dir)
		if err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}

// A leading parent traversal is common in a relative library symlink. An
// interior parent traversal may cross a symlink before changing directories,
// so its lexical destination provides no identity proof.
func cleanRelativeSubtitleTarget(path string) bool {
	path = strings.TrimPrefix(path, "./")
	for strings.HasPrefix(path, "../") {
		path = strings.TrimPrefix(path, "../")
	}
	return path != "" && filepath.Clean(path) == path
}

func subtitleRelativePath(root, path string) (string, bool) {
	rel, err := filepath.Rel(root, path)
	return rel, err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
