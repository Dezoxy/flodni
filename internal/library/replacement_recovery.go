package library

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"flodni/internal/metadb"
)

// ReplacementRecovery is shared by the startup pass, filing and cleanup.
// Only publication holds the exclusive lock. Engine I/O and sampling run
// outside it. A review hold is terminal for this process.
type ReplacementRecovery struct {
	dir, tv string
	db      *metadb.DB
	logger  *slog.Logger
	mu      sync.RWMutex
	paused  atomic.Bool
	step    func(string) error // deterministic interruption points in tests
}

func (r *ReplacementRecovery) boundary(name string) error {
	if r.step == nil {
		return nil
	}
	return r.step(name)
}

func (r *ReplacementRecovery) Paused() bool { return r != nil && r.paused.Load() }

func (r *ReplacementRecovery) pause() {
	if !r.paused.Swap(true) && r.logger != nil {
		r.logger.Error("TV replacement needs review. Library changes and automatic removals paused until review and restart. See backup and recovery guide.")
	}
}

func replacementPaused() error {
	return errf(http.StatusServiceUnavailable, "TV replacement needs review. Library changes paused until restart.")
}

// WithMaintenance prevents the registry watchdog from unregistering rows
// while an episode is changing or awaiting review.
func (r *ReplacementRecovery) WithMaintenance(run func()) {
	if r != nil {
		r.mu.RLock()
		defer r.mu.RUnlock()
	}
	if !r.Paused() {
		run()
	}
}

// RecoverReplacements runs before any library scan, writer or automatic
// removal. No engine dependency is needed, even for an interrupted commit.
func RecoverReplacements(dir, tv string, db *metadb.DB, logger *slog.Logger) *ReplacementRecovery {
	r := &ReplacementRecovery{dir: dir, tv: tv, db: db, logger: logger}
	// Legacy migration clears the episode table before importing JSON.
	// Coexisting sources of registry truth need review, even if a pending
	// operation would otherwise have validated against SQLite alone.
	if _, err := os.Lstat(filepath.Join(dir, journalName)); !errors.Is(err, os.ErrNotExist) {
		if _, err := os.Lstat(filepath.Join(dir, "tv_episode_registry.json")); !errors.Is(err, os.ErrNotExist) {
			r.pause()
			return r
		}
	}
	if _, err := r.reconcile(nil); err != nil {
		r.pause()
	}
	return r
}

type replacementPlan struct {
	update        metadb.EpisodeUpdate
	file          AddedFile
	before, after []byte
	attempted     bool // a rename may have succeeded before directory sync failed
	oldRemoved    bool // unlink succeeded, even if a subsequent sync failed
}

type replacementIntent struct {
	Version                  int
	Nonce, Title, Date, Hash string
	Root                     fileID
	Entries                  []replacementEntry
}

type replacementEntry struct {
	Season, Episode       int
	Update                metadb.EpisodeUpdate
	Parent                fileID
	Before, After, Backup stubEvidence
	OldParent             fileID
	Old                   stubEvidence // a separate path, never the in-place backup
}

func (e replacementEntry) distinct() bool {
	return e.Update.Before != nil && e.Update.Before.FilePath != e.Update.After.FilePath
}

// A previous TV directory or an empty path can establish row ownership
// only. Never resolve a non-local predecessor, even to suspend probes.
func rowOnlyPrior(tv, path string) bool {
	if path == "" {
		return true
	}
	_, err := localMediaPath(tv, path)
	return err != nil
}

func (e replacementEntry) validPrior(tv, title string) bool {
	b := e.Update.Before
	if b == nil {
		return true
	}
	old := canonicalHashKey(b.Hash)
	if b.EpisodeKey != e.Update.After.EpisodeKey || !reHex40.MatchString(old) {
		return false
	}
	if !e.distinct() || b.FilePath == "" {
		return true
	}
	path := b.FilePath
	if filepath.Clean(path) != path || strings.Contains(path, "\\") || !utf8.ValidString(path) || strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return false
	}
	if rel, err := localMediaPath(tv, path); err == nil {
		return filepath.Base(filepath.Dir(rel)) == fmt.Sprintf("Season.%02d", e.Season) &&
			e.validPriorName(rel, title, old) && (e.Old.Hash == "" || e.Old.Hash == old)
	}
	// Require a clean absolute path outside this tree even on a case-folding
	// filesystem. Check the episode basename without walking the old tree.
	rel, err := filepath.Rel(strings.ToLower(tv), strings.ToLower(path))
	return err == nil && filepath.IsAbs(path) && strings.HasPrefix(rel, ".."+string(filepath.Separator)) &&
		strings.EqualFold(filepath.Base(path), EpisodeFilename(title, e.Season, e.Episode, old[:8]))
}

var validReplacementNonce = regexp.MustCompile(`^[A-Z2-7]{26}$`)

// A caller can change the case of the title or supply a different year.
// Check the original spelling against its own folder, key and hash suffix.
func (e replacementEntry) validPriorName(rel, title, hash string) bool {
	folder := filepath.Base(filepath.Dir(filepath.Dir(rel)))
	show := folder
	if n := len(folder); n > 7 && folder[n-7:n-5] == " (" && folder[n-1] == ')' && isASCIIDigits(folder[n-5:n-1]) {
		show = folder[:n-7]
	}
	if !strings.EqualFold(show, SanitizeShowName(title)) ||
		filepath.Base(rel) != EpisodeFilename(show, e.Season, e.Episode, hash[:8]) {
		return false
	}
	key := e.Update.Before.EpisodeKey
	return show == SanitizeShowName(title) || key == EpisodeKey(show, e.Season, e.Episode) || key == legacyEpisodeKey(show, e.Season, e.Episode)
}

func (in *replacementIntent) valid(tv string) bool {
	if in.Version != 1 || !validReplacementNonce.MatchString(in.Nonce) || !reHex40.MatchString(in.Hash) || in.Title == "" || len(in.Entries) == 0 || len(in.Entries) > maxReplacementEpisodes {
		return false
	}
	paths := make(map[string]bool)
	keys := make(map[string]bool)
	for _, e := range in.Entries {
		a, b := e.Update.After, e.Update.Before
		key := a.EpisodeKey
		if e.Season < 0 || e.Episode <= 0 || keys[key] || key != EpisodeKey(in.Title, e.Season, e.Episode) && key != legacyEpisodeKey(in.Title, e.Season, e.Episode) {
			return false
		}
		keys[key] = true
		dir := fmt.Sprintf("Season.%02d", e.Season)
		dest := filepath.Join(tv, ShowFolderName(in.Title, in.Date), dir, EpisodeFilename(in.Title, e.Season, e.Episode, in.Hash[:8]))
		if a.FilePath != dest || canonicalHashKey(a.Hash) != in.Hash || paths[strings.ToLower(dest)] || e.After.Hash != in.Hash || e.After.Index <= 0 || e.After.Size <= 0 || e.After.ID.Inode == 0 {
			return false
		}
		paths[strings.ToLower(dest)] = true
		if !e.validPrior(tv, in.Title) {
			return false
		}
		if e.distinct() && b.FilePath != "" {
			prior := strings.ToLower(b.FilePath)
			if paths[prior] {
				return false
			}
			paths[prior] = true
		}
		if (!e.distinct() || rowOnlyPrior(tv, b.FilePath)) && (e.Old != stubEvidence{} || e.OldParent != fileID{}) {
			return false
		}
		if e.Before.Hash != "" && e.Before.Hash != in.Hash && (b == nil || e.distinct() || canonicalHashKey(b.Hash) != e.Before.Hash || !strings.HasPrefix(e.Before.Hash, in.Hash[:8])) {
			return false
		}
		if e.Before.Hash != "" && e.Before != e.After {
			backup := e.Backup
			backup.ID = e.Before.ID
			if backup != e.Before || e.Backup.ID.Inode == 0 {
				return false
			}
		} else if e.Backup != (stubEvidence{}) {
			return false
		}
	}
	return true
}

func (r *ReplacementRecovery) apply(req AddRequest, hash, streamBase string, plans []replacementPlan, prepare func() error) ([]ReplacedFile, error) {
	if r.db == nil || len(plans) > maxReplacementEpisodes {
		return nil, errf(http.StatusServiceUnavailable, "cannot prepare TV replacement")
	}
	state, _, err := checkedRoot(r.dir)
	if err != nil {
		r.pause()
		return nil, replacementPaused()
	}
	defer func() { _ = state.Close() }()
	data, err := readIntent(state)
	marker, _, dbErr := r.db.ReplacementMarker()
	if err != nil || data != nil || dbErr != nil || marker != "" {
		r.pause()
		return nil, replacementPaused()
	}
	tv, id, err := checkedRoot(r.tv)
	if err != nil {
		return nil, errf(http.StatusConflict, "cannot verify TV root")
	}
	defer func() { _ = tv.Close() }()
	in := replacementIntent{Version: 1, Nonce: rand.Text(), Title: req.Title, Date: req.FirstAirDate, Hash: hash, Root: id}
	var replaced []ReplacedFile
	for i, p := range plans {
		e := replacementEntry{Season: p.file.Season, Episode: p.file.Episode, Update: p.update}
		if !e.validPrior(r.tv, req.Title) {
			r.discardStages(tv, &in)
			r.pause()
			return nil, replacementPaused()
		}
		e, err := r.stage(tv, &in, i, p, e, streamBase)
		in.Entries = append(in.Entries, e)
		if err != nil {
			r.discardStages(tv, &in)
			return nil, errf(http.StatusConflict, "cannot safely stage TV replacement")
		}
		old := e.Old
		if !e.distinct() && e.Before.Hash != hash {
			old = e.Before
		}
		if old.Hash != "" && p.update.Before != nil {
			replaced = append(replaced, ReplacedFile{Path: p.update.Before.FilePath, Hash: old.Hash, FileIndex: old.Index})
		}
	}
	data, err = json.Marshal(in)
	if err != nil || len(data) > maxJournalBytes || !in.valid(r.tv) {
		r.discardStages(tv, &in)
		return nil, errf(http.StatusConflict, "cannot verify TV replacement")
	}
	if err := r.checkAll(tv, &in, false, checkStaged); err != nil {
		r.discardStages(tv, &in)
		r.pause()
		return nil, replacementPaused()
	}
	if err := r.publishIntent(state, in.Nonce, data); err != nil {
		if current, readErr := readIntent(state); readErr == nil && current == nil {
			r.discardStages(tv, &in)
			return nil, errf(http.StatusInternalServerError, "cannot write TV replacement intent")
		}
		r.pause()
		return nil, replacementPaused()
	}
	saved, err := readIntent(state)
	digest, digestErr := journalDigest(state, data)
	if err != nil || digestErr != nil || !bytes.Equal(saved, data) {
		r.pause()
		return nil, replacementPaused()
	}
	if err := r.db.PrepareReplacement(digest); err != nil {
		r.pause()
		return nil, replacementPaused()
	}
	// A failed COMMIT can still have reached durable storage. Re-read its
	// marker and validate the entire operation before choosing either side.
	err = prepare()
	if err == nil {
		err = r.publish(tv, &in, digest, plans)
	}
	committed, recoverErr := r.reconcile(func(i int) { plans[i].oldRemoved = true })
	if recoverErr != nil {
		r.pause()
		return nil, replacementPaused()
	}
	if err != nil && !committed {
		var apiErr *Error
		if errors.As(err, &apiErr) {
			return nil, apiErr
		}
		return nil, errf(http.StatusInternalServerError, "TV replacement rolled back")
	}
	if !committed {
		r.pause()
		return nil, replacementPaused()
	}
	return replaced, nil
}

func (r *ReplacementRecovery) publish(tv *os.Root, in *replacementIntent, digest string, plans []replacementPlan) error {
	if err := r.boundary("prepared"); err != nil {
		return err
	}
	updates := make([]metadb.EpisodeUpdate, 0, len(in.Entries))
	for i, e := range in.Entries {
		updates = append(updates, e.Update)
		if e.Before == e.After {
			continue
		}
		plans[i].attempted = true
		if err := r.visit(tv, in, i, false, publishStub, nil); err != nil {
			return err
		}
		if err := r.boundary(fmt.Sprintf("stub-%d", i)); err != nil {
			return err
		}
	}
	if err := r.checkAll(tv, in, false, checkPublished); err != nil {
		return err
	}
	if err := r.db.CommitReplacement(digest, updates); err != nil {
		return err
	}
	return r.boundary("committed")
}

func (r *ReplacementRecovery) reconcile(oldRemoved func(int)) (bool, error) {
	state, _, err := checkedRoot(r.dir)
	if err != nil {
		return false, err
	}
	defer func() { _ = state.Close() }()
	data, err := readIntent(state)
	if err != nil {
		return false, err
	}
	if r.db == nil {
		if data != nil {
			return false, errOwnership
		}
		return false, nil
	}
	digest, committed, err := r.db.ReplacementMarker()
	if err != nil {
		return false, err
	}
	if digest == "" && data == nil {
		return false, nil
	}
	actual, err := journalDigest(state, data)
	if data == nil || err != nil || digest != actual {
		return false, errOwnership
	}
	var in replacementIntent
	if err := json.Unmarshal(data, &in); err != nil || !in.valid(r.tv) {
		return false, errOwnership
	}
	// Only the canonical encoding is written. Reject unknown, repeated or
	// case-folded fields and trailing content even with a matching marker.
	canonical, err := json.Marshal(in)
	if err != nil || !bytes.Equal(data, canonical) {
		return false, errOwnership
	}
	tv, id, err := checkedRoot(r.tv)
	if err != nil {
		return false, err
	}
	defer func() { _ = tv.Close() }()
	if id != in.Root {
		return false, errOwnership
	}
	if err := r.checkAll(tv, &in, committed, checkStub); err != nil {
		return false, err
	}
	for i := range in.Entries {
		if err := r.visit(tv, &in, i, committed, recoverStub, oldRemoved); err != nil {
			return false, err
		}
		if err := r.boundary(fmt.Sprintf("cleanup-%d", i)); err != nil {
			return false, err
		}
	}
	if err := r.checkAll(tv, &in, committed, checkFinished); err != nil {
		return false, err
	}
	now, err := readIntent(state)
	actual, digestErr := journalDigest(state, now)
	if err != nil || digestErr != nil || actual != digest || !bytes.Equal(now, data) {
		return false, errOwnership
	}
	if err := r.db.ClearReplacement(digest, committed); err != nil {
		return false, err
	}
	if err := r.boundary("marker-cleared"); err != nil {
		return false, err
	}
	if err := state.Remove(journalName); err != nil {
		return false, err
	}
	return committed, errors.Join(r.boundary("retire-sync"), syncRoot(state))
}
