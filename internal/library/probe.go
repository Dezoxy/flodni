package library

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"flodni/internal/vfs"
)

// ProbeResult reports swarm evidence, never the bytes themselves.
type ProbeResult struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
}

type activeProbe struct {
	hash   string
	cancel context.CancelFunc
	done   chan struct{}
}

// The add lock cannot double as probe admission. A removal skips its cleanup
// when an add owns the hash, but a probe must never keep a torrent alive.
func (m *Manager) admitProbe(path, hash string, cancel context.CancelFunc) (func(), bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.probes) >= 3 || m.probes[path] != nil || m.writers[path] != 0 {
		return nil, false
	}
	for _, p := range m.probes {
		if p.hash == hash {
			return nil, false
		}
	}
	p := &activeProbe{hash: hash, cancel: cancel, done: make(chan struct{})}
	if m.probes == nil {
		m.probes = make(map[string]*activeProbe)
	}
	m.probes[path] = p
	return func() {
		m.mu.Lock()
		delete(m.probes, path)
		close(p.done)
		m.mu.Unlock()
	}, true
}

// A probe must finish its bookkeeping before a removal or replacement
// invalidates the stub. Wait only for this path, outside the manager lock.
func (m *Manager) suspendProbes(path string) func() {
	// Remove accepts directory aliases within the library. Resolve only the
	// parent: removing a final symlink unlinks the symlink itself. A new
	// stub's parent may not exist yet, in which case no probe can read it.
	if parent, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		path = filepath.Join(parent, filepath.Base(path))
	}
	m.mu.Lock()
	if m.writers == nil {
		m.writers = make(map[string]int)
	}
	m.writers[path]++
	p := m.probes[path]
	m.mu.Unlock()
	if p != nil {
		p.cancel()
		<-p.done
	}
	return func() {
		m.mu.Lock()
		m.writers[path]--
		if m.writers[path] == 0 {
			delete(m.writers, path)
		}
		m.mu.Unlock()
	}
}

func (m *Manager) writeStub(path, streamURL string, size int64, hash, imdbID string) error {
	defer m.suspendProbes(path)()
	return writeStubUnder(m.cfg.MoviesDir, path, streamURL, size, hash, imdbID)
}

// Accept exactly one hash and one mount-relative path. The probe cannot
// take a magnet, a source URL or a caller-selected byte range.
func probeTarget(body io.Reader) (hash, path string, ok bool) {
	const limit = 8 << 10
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil || len(data) > limit || !utf8.Valid(data) {
		return "", "", false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return "", "", false
	}
	for range 2 {
		key, err := d.Token()
		if err != nil {
			return "", "", false
		}
		switch key {
		case "hash":
			err = d.Decode(&hash)
		case "fuse_path":
			err = d.Decode(&path)
		default:
			return "", "", false
		}
		if err != nil {
			return "", "", false
		}
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return "", "", false
	}
	hash = strings.ToLower(hash)
	_, err = d.Token()
	return hash, path, err == io.EOF && reHex40.MatchString(hash) && fs.ValidPath(path) &&
		!strings.ContainsAny(path, "\x00\\") && strings.EqualFold(filepath.Ext(path), ".mkv")
}

// Read the small physical stub directly. Root confines even a concurrent
// path swap, and a symlink is never a filed title.
func probeStub(dir, rel, hash string, allowShortEpisode bool) (Item, int) {
	const maxStub = 64 << 10
	root, err := os.OpenRoot(dir)
	if err != nil {
		return Item{}, http.StatusNotFound
	}
	defer func() { _ = root.Close() }()
	for parent := filepath.Dir(rel); parent != "."; parent = filepath.Dir(parent) {
		if info, err := root.Lstat(parent); err != nil || !info.IsDir() {
			return Item{}, http.StatusNotFound
		}
	}
	before, err := root.Lstat(rel)
	if err != nil || !before.Mode().IsRegular() || before.Size() > maxStub {
		return Item{}, http.StatusNotFound
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return Item{}, http.StatusNotFound
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !os.SameFile(info, before) {
		return Item{}, http.StatusConflict
	}
	data, err := io.ReadAll(io.LimitReader(f, maxStub+1))
	if err != nil || len(data) > maxStub {
		return Item{}, http.StatusConflict
	}
	tvRoot := ""
	if allowShortEpisode {
		tvRoot = dir
	}
	meta, err := vfs.ParseVideoMetadata(data, info, filepath.Join(dir, rel), tvRoot)
	if err != nil {
		return Item{}, http.StatusConflict
	}
	h, index := vfs.ExtractHashAndIndex(meta.URL)
	if h != hash || index <= 0 {
		return Item{}, http.StatusConflict
	}
	return Item{Hash: hash, FileIndex: index, Size: meta.Size}, http.StatusOK
}

// Probe serves POST /api/library/probe. It can write readability evidence,
// so refuse probes if authentication isn't enforced on the control port.
func (h *Handler) Probe(w http.ResponseWriter, r *http.Request) {
	m := h.mgr
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	if m.cfg.TokenSet == nil || !m.cfg.TokenSet() {
		writeError(w, http.StatusForbidden, "probe requires authentication")
		return
	}
	if m.cfg.Probe == nil {
		writeError(w, http.StatusServiceUnavailable, "probe unavailable")
		return
	}
	hash, path, ok := probeTarget(r.Body)
	if !ok || !strings.Contains(path, "/") || r.URL.RawQuery != "" {
		writeError(w, http.StatusBadRequest, "expected hash and fuse_path")
		return
	}
	result, err := m.probe(r.Context(), hash, path)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Hash string `json:"hash"`
		ProbeResult
	}{hash, result})
}

func (m *Manager) probe(parent context.Context, hash, path string) (ProbeResult, error) {
	ctx, cancel := context.WithTimeout(parent, 75*time.Second)
	defer cancel()
	base, rel, _ := strings.Cut(path, "/")
	for _, dir := range m.mediaDirs() {
		if filepath.Base(dir) != base {
			continue
		}
		// Resolve the configured root only. The request's relative path must
		// remain confined to probeStub's os.Root, which rejects aliases.
		root, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return ProbeResult{}, errf(http.StatusNotFound, "no matching stub")
		}
		done, admitted := m.admitProbe(filepath.Join(root, rel), hash, cancel)
		if !admitted {
			return ProbeResult{}, errf(http.StatusTooManyRequests, "probe busy")
		}
		defer done()
		allowShortEpisode := dir == filepath.Clean(m.cfg.TVDir) && dir != filepath.Clean(m.cfg.MoviesDir)
		if allowShortEpisode {
			info, err := os.Lstat(dir)
			allowShortEpisode = err == nil && info.IsDir()
		}
		item, status := probeStub(root, rel, hash, allowShortEpisode)
		if status != http.StatusOK {
			return ProbeResult{}, errf(status, "no matching stub")
		}
		item.FusePath = path
		var result ProbeResult
		if ctx.Err() == nil {
			result = m.cfg.Probe(ctx, item)
		}
		if ctx.Err() != nil {
			return ProbeResult{}, errf(http.StatusRequestTimeout, "probe cancelled")
		}
		return result, nil
	}
	return ProbeResult{}, errf(http.StatusNotFound, "no matching stub")
}
