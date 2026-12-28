package library

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"flodni/internal/atomicfile"
	"flodni/internal/vfs"
)

const (
	FileRetryWarmup = "retry-warmup"
	FileEvictCache  = "evict-cache"
	FileRepair      = "repair"
)

// FileActionHooks connects exact-file cache operations to the daemon.
type FileActionHooks struct {
	ScopedAuth  func() bool
	Retry       func(hash string, index int, size int64, execute bool) string
	Evict       func(hash string, index int, execute bool) (int64, string)
	Open        func(hash string, index int) bool
	RepairProbe func(context.Context, Item) ProbeResult
	Invalidate  func(path string)
}

type fileActionRequest struct {
	Action    string `json:"action,omitempty"`
	Hash      string `json:"hash"`
	FileIndex int    `json:"file_index"`
	Path      string `json:"path"`
	PreviewID string `json:"preview_id,omitempty"`
}

type fileActionPreview struct {
	Action          string `json:"action"`
	Hash            string `json:"hash"`
	FileIndex       int    `json:"file_index"`
	Path            string `json:"path"`
	Size            int64  `json:"size"`
	Replacement     int    `json:"replacement_file_index,omitempty"`
	Eligible        bool   `json:"eligible"`
	Reason          string `json:"reason"`
	PreviewID       string `json:"preview_id"`
	replacementPath string
}

type fileActionTarget struct {
	root          *os.Root
	rel, physical string
}

func (m *Manager) fileActionTarget(path string) (fileActionTarget, error) {
	base, rel, _ := strings.Cut(path, "/")
	for _, dir := range m.mediaDirs() {
		if filepath.Base(dir) != base {
			continue
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			break
		}
		return fileActionTarget{root: root, rel: rel, physical: filepath.Join(dir, rel)}, nil
	}
	return fileActionTarget{}, errf(http.StatusNotFound, "no matching stub")
}

func (t fileActionTarget) read() ([]byte, os.FileInfo, stub, error) {
	for parent := filepath.Dir(t.rel); parent != "."; parent = filepath.Dir(parent) {
		if info, err := t.root.Lstat(parent); err != nil || !info.IsDir() {
			return nil, nil, stub{}, errf(http.StatusNotFound, "no matching stub")
		}
	}
	data, info, err := vfs.ReadStubBytesAt(t.root, t.rel)
	if err != nil {
		return nil, nil, stub{}, errf(http.StatusNotFound, "no matching stub")
	}
	state, err := parseStub(data)
	if err != nil {
		return nil, nil, stub{}, errf(http.StatusConflict, "stub cannot be parsed")
	}
	return data, info, state, nil
}

func (m *Manager) repairCandidate(req fileActionRequest, size int64) (TorrentFile, string) {
	if m.cfg.StoredFiles == nil || m.cfg.FileActions.RepairProbe == nil || m.cfg.FileActions.Open == nil || m.cfg.FileActions.Invalidate == nil {
		return TorrentFile{}, "repair_unavailable"
	}
	files := m.cfg.StoredFiles(req.Hash)
	if len(files) == 0 {
		return TorrentFile{}, "stored_files_unavailable"
	}
	var candidate TorrentFile
	matches := 0
	for _, file := range files {
		if file.Length != size {
			continue
		}
		if file.Index == req.FileIndex {
			return TorrentFile{}, "index_matches"
		}
		matches++
		candidate = file
	}
	if matches > 1 {
		return TorrentFile{}, "ambiguous_replacement"
	}
	if candidate.Index <= 0 {
		return TorrentFile{}, "replacement_missing"
	}
	if candidate.Path == "" || normaliseVirtualName(req.Hash, req.Path) != normaliseVirtualName(req.Hash, candidate.Path) {
		return TorrentFile{}, "replacement_name_unverified"
	}
	if m.cfg.FileActions.Open(req.Hash, req.FileIndex) || m.cfg.FileActions.Open(req.Hash, candidate.Index) {
		return TorrentFile{}, "file_open"
	}
	return candidate, ""
}

func (m *Manager) fileActionPreview(req fileActionRequest, target fileActionTarget) (fileActionPreview, error) {
	data, _, state, err := target.read()
	if err != nil {
		return fileActionPreview{}, err
	}
	if state.Hash != req.Hash || state.FileIndex != req.FileIndex || state.Size <= 0 {
		return fileActionPreview{}, errf(http.StatusConflict, "stub identity changed")
	}
	p := fileActionPreview{Action: req.Action, Hash: req.Hash, FileIndex: req.FileIndex, Path: req.Path, Size: state.Size}
	var facts FileFacts
	if m.cfg.FileState != nil {
		facts = m.cfg.FileState(req.Hash, req.FileIndex)
	}
	hooks := m.cfg.FileActions
	var candidate TorrentFile
	var cacheBytes int64
	switch req.Action {
	case FileRetryWarmup:
		switch {
		case m.cfg.WarmPolicies.policy(req.Hash) == WarmCold:
			p.Reason = "cold_policy"
		case hooks.Retry == nil:
			p.Reason = "warmup_unavailable"
		default:
			p.Reason = hooks.Retry(req.Hash, req.FileIndex, state.Size, false)
		}
	case FileEvictCache:
		if hooks.Evict == nil {
			p.Reason = "cache_unavailable"
		} else {
			cacheBytes, p.Reason = hooks.Evict(req.Hash, req.FileIndex, false)
		}
	case FileRepair:
		candidate, p.Reason = m.repairCandidate(req, state.Size)
		p.Replacement, p.replacementPath = candidate.Index, candidate.Path
	}
	p.Eligible = p.Reason == ""
	if p.Eligible {
		p.Reason = "ready"
	}
	// The receipt binds this exact stub and the state used to admit the action.
	// Authorization comes from the scope, not from keeping the receipt secret.
	binding, err := json.Marshal(struct {
		Preview    fileActionPreview
		Stub       [32]byte
		Facts      FileFacts
		Candidate  TorrentFile
		CacheBytes int64
	}{p, sha256.Sum256(data), facts, candidate, cacheBytes})
	if err != nil {
		return fileActionPreview{}, errf(http.StatusInternalServerError, "cannot encode preview")
	}
	digest := sha256.Sum256(binding)
	p.PreviewID = hex.EncodeToString(digest[:])
	return p, nil
}

func (m *Manager) repairFile(ctx context.Context, req fileActionRequest, p fileActionPreview, target fileActionTarget, probePath string) error {
	item := Item{Hash: p.Hash, FileIndex: p.Replacement, Size: p.Size, Path: p.replacementPath, FusePath: p.Path}
	result := m.cfg.FileActions.RepairProbe(ctx, item)
	if ctx.Err() != nil || result.Outcome != "served" || result.Reason != "verified" {
		return errf(http.StatusConflict, "replacement read was not verified")
	}
	fresh, err := m.fileActionPreview(req, target)
	if err != nil {
		return err
	}
	if fresh.PreviewID != p.PreviewID || !fresh.Eligible {
		return errf(http.StatusConflict, "file state changed during the read")
	}
	_, info, previous, err := target.read()
	if err != nil {
		return err
	}
	data, err := encodeStub(m.streamURL(p.Hash, p.Replacement), p.Size, p.Hash, previous.IMDB)
	if err != nil {
		return errf(http.StatusInternalServerError, "cannot encode replacement stub")
	}
	// Keep a concurrent API writer from cancelling the probe between its final
	// check and the atomic publication. Invalidation only touches this path.
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil || m.writers[probePath] != 0 {
		return errf(http.StatusConflict, "stub writer active")
	}
	if m.cfg.Replacements.Paused() {
		return replacementPaused()
	}
	if err := atomicfile.WriteFileAt(target.root, target.rel, data, info.Mode().Perm()); err != nil {
		m.cfg.Logger.Warn("cannot publish repaired stub", "err", err)
		return errf(http.StatusInternalServerError, "cannot publish replacement stub")
	}
	m.cfg.FileActions.Invalidate(target.physical)
	return nil
}

// FileAction creates the preview handler when action is empty, or one exact
// dispatch handler when the route has a fixed action.
func (h *Handler) FileAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "POST only")
			return
		}
		m := h.mgr
		if m.cfg.FileActions.ScopedAuth == nil || !m.cfg.FileActions.ScopedAuth() {
			writeError(w, http.StatusForbidden, "scoped authentication required")
			return
		}
		body := http.MaxBytesReader(w, r.Body, 8<<10)
		d := json.NewDecoder(body)
		d.DisallowUnknownFields()
		var req fileActionRequest
		if err := d.Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid file action body")
			return
		}
		if _, err := d.Token(); err != io.EOF || r.URL.RawQuery != "" ||
			!reHex40.MatchString(req.Hash) || req.Hash != strings.ToLower(req.Hash) ||
			req.FileIndex <= 0 || !fs.ValidPath(req.Path) || !strings.Contains(req.Path, "/") ||
			strings.ContainsAny(req.Path, "\\") || strings.ContainsFunc(req.Path, func(r rune) bool { return r < 32 || r == 127 }) ||
			!strings.EqualFold(filepath.Ext(req.Path), ".mkv") {
			writeError(w, http.StatusBadRequest, "invalid file action identity")
			return
		}
		if action == "" {
			if req.PreviewID != "" || (req.Action != FileRetryWarmup && req.Action != FileEvictCache && req.Action != FileRepair) {
				writeError(w, http.StatusBadRequest, "invalid preview action")
				return
			}
		} else {
			receipt, err := hex.DecodeString(req.PreviewID)
			if req.Action != "" || err != nil || len(receipt) != sha256.Size {
				writeError(w, http.StatusBadRequest, "expected preview receipt")
				return
			}
			req.Action = action
		}
		if !m.fileActionMu.TryLock() {
			writeError(w, http.StatusTooManyRequests, "file action busy")
			return
		}
		defer m.fileActionMu.Unlock()
		target, err := m.fileActionTarget(req.Path)
		if err != nil {
			writeAPIError(w, err)
			return
		}
		defer func() { _ = target.root.Close() }()
		if action == "" {
			p, err := m.fileActionPreview(req, target)
			if err != nil {
				writeAPIError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, p)
			return
		}
		m.dispatchFileAction(w, r, req, target)
	}
}

func (m *Manager) dispatchFileAction(w http.ResponseWriter, r *http.Request, req fileActionRequest, target fileActionTarget) {
	if m.cfg.Replacements.Paused() {
		writeAPIError(w, replacementPaused())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 65*time.Second)
	defer cancel()
	unlock, ok := m.hashLocks.TryLock(req.Hash)
	if !ok {
		writeError(w, http.StatusTooManyRequests, "file action busy")
		return
	}
	defer unlock()
	unlockRemoval, ok := m.removalLocks.TryLock(req.Hash)
	if !ok {
		writeError(w, http.StatusTooManyRequests, "file action busy")
		return
	}
	defer unlockRemoval()
	realParent, err := filepath.EvalSymlinks(filepath.Dir(target.physical))
	if err != nil {
		writeError(w, http.StatusNotFound, "no matching stub")
		return
	}
	probePath := filepath.Join(realParent, filepath.Base(target.physical))
	done, ok := m.admitProbe(probePath, req.Hash, cancel)
	if !ok {
		writeError(w, http.StatusTooManyRequests, "file action busy")
		return
	}
	defer done()
	p, err := m.fileActionPreview(req, target)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	if ctx.Err() != nil || !p.Eligible || p.PreviewID != req.PreviewID {
		writeError(w, http.StatusConflict, "file action preview changed or is ineligible")
		return
	}
	res := struct {
		fileActionPreview
		Status string `json:"status"`
		Bytes  int64  `json:"evicted_bytes,omitempty"`
	}{fileActionPreview: p}
	var reason string
	switch req.Action {
	case FileRetryWarmup:
		reason = m.cfg.FileActions.Retry(p.Hash, p.FileIndex, p.Size, true)
		res.Status = "queued"
	case FileEvictCache:
		res.Bytes, reason = m.cfg.FileActions.Evict(p.Hash, p.FileIndex, true)
		res.Status = "evicted"
	case FileRepair:
		if err := m.repairFile(ctx, req, p, target, probePath); err != nil {
			writeAPIError(w, err)
			return
		}
		res.Status = "repaired"
	}
	if reason != "" {
		if res.Bytes == 0 {
			writeError(w, http.StatusConflict, reason)
			return
		}
		res.Status, res.Reason = "partial", reason
	}
	writeJSON(w, http.StatusOK, res)
}
