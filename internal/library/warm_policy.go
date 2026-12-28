package library

import (
	"fmt"
	"net/http"
	"strings"
	"sync"

	"flodni/internal/metadb"
)

const (
	WarmNormal = "normal"
	WarmCold   = "cold"
)

// WarmPolicies is the release-level override store. Its readers never reach
// SQLite or walk the library. One cold file may have several stub paths.
type WarmPolicies struct {
	db      *metadb.DB
	changed func(hash string, cold bool)

	mu       sync.RWMutex
	cold     map[string]*coldRelease
	numFiles int64
}

type coldRelease struct {
	paths map[string]int
	refs  map[int]int
}

func newColdRelease() *coldRelease {
	return &coldRelease{paths: make(map[string]int), refs: make(map[int]int)}
}

// LoadWarmPolicies loads the durable overrides before the library accepts
// requests. InitializeWarmPolicies inventories the files after configuring the
// manager. changed runs under the release lock after an actual policy change.
func LoadWarmPolicies(db *metadb.DB, changed func(hash string, cold bool)) (*WarmPolicies, error) {
	if db == nil {
		return nil, nil
	}
	hashes, err := db.ColdReleases()
	if err != nil {
		return nil, fmt.Errorf("load cold releases: %w", err)
	}
	p := &WarmPolicies{db: db, changed: changed, cold: make(map[string]*coldRelease, len(hashes))}
	for _, hash := range hashes {
		p.cold[hash] = newColdRelease()
	}
	return p, nil
}

// Cold reports whether automatic warming is disabled for this release. A nil
// store gives the normal policy.
func (p *WarmPolicies) Cold(hash string) bool {
	if p == nil {
		return false
	}
	hash = canonicalHashKey(hash)
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cold[hash] != nil
}

// ColdFiles counts distinct filed files covered by a cold override.
func (p *WarmPolicies) ColdFiles() int64 {
	if p == nil {
		return 0
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.numFiles
}

func (p *WarmPolicies) policy(hash string) string {
	if p.Cold(hash) {
		return WarmCold
	}
	return WarmNormal
}

// set persists the policy before publishing it. Callers hold the hash lock.
// files are the already-filed stubs, if any, when setting cold.
func (p *WarmPolicies) set(hash string, cold bool, files []AddedFile) error {
	if err := p.db.SetColdRelease(hash, cold); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if cold {
		p.cold[hash] = newColdRelease()
		for _, file := range files {
			p.recordFile(hash, file.Path, file.FileIndex)
		}
	} else if release := p.cold[hash]; release != nil {
		p.numFiles -= int64(len(release.refs))
		delete(p.cold, hash)
	}
	return nil
}

func (p *WarmPolicies) notify(hash string, cold bool) {
	if p != nil && p.changed != nil {
		p.changed(hash, cold)
	}
}

func (p *WarmPolicies) recordFiles(hash string, files []AddedFile) {
	if p == nil || len(files) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, file := range files {
		p.recordFile(hash, file.Path, file.FileIndex)
	}
}

// recordFile runs with mu held.
func (p *WarmPolicies) recordFile(hash, path string, index int) {
	release := p.cold[hash]
	if release == nil {
		return
	}
	if old, ok := release.paths[path]; ok {
		if old == index {
			return
		}
		p.removeFile(hash, path)
	}
	release.paths[path] = index
	if release.refs[index] == 0 {
		p.numFiles++
	}
	release.refs[index]++
}

func (p *WarmPolicies) forgetFile(hash, path string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.removeFile(hash, path)
}

// removeFile runs with mu held.
func (p *WarmPolicies) removeFile(hash, path string) {
	release := p.cold[hash]
	if release == nil {
		return
	}
	index, ok := release.paths[path]
	if !ok {
		return
	}
	delete(release.paths, path)
	release.refs[index]--
	if release.refs[index] == 0 {
		delete(release.refs, index)
		p.numFiles--
	}
}

// InitializeWarmPolicies inventories cold stubs once at startup, even when
// catch-up is off. Call before exposing the manager to concurrent requests.
func (m *Manager) InitializeWarmPolicies() error {
	p := m.cfg.WarmPolicies
	if p == nil || len(p.cold) == 0 {
		return nil
	}
	for i, kind := range []string{"movie", "tv"} {
		if i == 1 && m.cfg.TVDir == m.cfg.MoviesDir {
			break
		}
		items, err := m.List(kind)
		if err != nil {
			return err
		}
		p.mu.Lock()
		for _, it := range items {
			p.recordFile(it.Hash, it.Path, it.FileIndex)
		}
		p.mu.Unlock()
	}
	return nil
}

type PolicyRequest struct {
	Hash       string `json:"hash"`
	WarmPolicy string `json:"warm_policy"`
}

type PolicyResponse struct {
	Hash       string `json:"hash"`
	WarmPolicy string `json:"warm_policy"`
}

// SetWarmPolicy changes the automatic warm policy of a filed release or
// clears an override left by an interrupted add or removal.
func (m *Manager) SetWarmPolicy(req PolicyRequest) (*PolicyResponse, error) {
	if m.cfg.Replacements.Paused() {
		return nil, replacementPaused()
	}
	hash := strings.ToLower(strings.TrimSpace(req.Hash))
	if !reInfoHash.MatchString(hash) {
		return nil, errf(http.StatusBadRequest, "malformed info hash %q", hash)
	}
	policy := strings.ToLower(strings.TrimSpace(req.WarmPolicy))
	if policy != WarmNormal && policy != WarmCold {
		return nil, errf(http.StatusBadRequest, "warm_policy must be normal or cold")
	}
	p := m.cfg.WarmPolicies
	if p == nil {
		return nil, errf(http.StatusServiceUnavailable, "the release warm policy store is unavailable")
	}

	hash = canonicalHashKey(hash)
	defer m.lockHash(hash)()
	if recovery := m.cfg.Replacements; recovery != nil {
		recovery.mu.RLock()
		defer recovery.mu.RUnlock()
	}
	defer m.removalLocks.Lock(hash)()
	if m.cfg.Replacements.Paused() {
		return nil, replacementPaused()
	}
	files, err := m.filedRelease(hash)
	if err != nil {
		return nil, err
	}
	wasCold := p.Cold(hash)
	if len(files) == 0 && (policy != WarmNormal || !wasCold) {
		return nil, errf(http.StatusNotFound, "no stub carries hash %s", hash)
	}
	if cold := policy == WarmCold; cold != wasCold {
		if err := p.set(hash, cold, files); err != nil {
			m.cfg.Logger.Warn("cannot persist the release warm policy", "hash", hash, "err", err)
			return nil, errf(http.StatusServiceUnavailable, "cannot persist the release warm policy")
		}
		if len(files) > 0 {
			p.notify(hash, cold)
		}
	}
	return &PolicyResponse{Hash: hash, WarmPolicy: policy}, nil
}

func (m *Manager) filedRelease(hash string) ([]AddedFile, error) {
	var files []AddedFile
	for i, kind := range []string{"movie", "tv"} {
		if i == 1 && m.cfg.TVDir == m.cfg.MoviesDir {
			break
		}
		found, err := m.findByHash(kind, hash)
		if err != nil {
			return nil, err
		}
		files = append(files, found...)
	}
	return files, nil
}

// Policy serves POST /api/library/policy.
func (h *Handler) Policy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req PolicyRequest
	if err := decode(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	resp, err := h.mgr.SetWarmPolicy(req)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
