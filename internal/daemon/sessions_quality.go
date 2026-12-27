package daemon

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"flodni/internal/apiauth"
)

// Only the fields needed to correlate live reader counters belong on the wire.
type qualityReader struct {
	Source          string    `json:"source"`
	FileKey         string    `json:"file_key"`
	ID              uint64    `json:"id"`
	OpenedAt        time.Time `json:"opened_at"`
	Confirmed       bool      `json:"confirmed"`
	Stalls          int64     `json:"stalls"`
	StallsAfterSeek int64     `json:"stalls_after_seek"`
	FailedReads     int64     `json:"failed_reads"`
	PendingMS       *int64    `json:"pending_ms,omitempty"`
}

type qualityResponse struct {
	Key      string          `json:"key"`
	Complete bool            `json:"complete"`
	Readers  []qualityReader `json:"readers"`
}

func sessionQualityHandler(source string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, ok := apiauth.IdentityFrom(r.Context())
		if !ok || !id.Scopes.Has(apiauth.ScopeRead) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if os.Getenv("FLODNI_SESSION_QUALITY") != "1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var key [32]byte
		if _, err := rand.Read(key[:]); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		readers, complete := qualityReaders(source, key[:], r.URL.Query().Get("pending") == "1")
		if !complete {
			readers = []qualityReader{}
		}
		writeJSON(w, http.StatusOK, qualityResponse{Key: hex.EncodeToString(key[:]), Complete: complete, Readers: readers})
	}
}

const qualityPathLimit = 4096

func qualityPathOK(path string) bool {
	return len(path) <= qualityPathLimit && path != "." && filepath.IsLocal(path) &&
		filepath.Clean(path) == path && utf8.ValidString(path) && !strings.Contains(path, "\\") &&
		strings.IndexFunc(path, unicode.IsControl) == -1
}

func qualityFileKey(key []byte, path string) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(path))
	return hex.EncodeToString(mac.Sum(nil))
}

// Match the exact FUSE open, even when a torrent session survives a
// reopen or two Usenet handles share a path. A nil map omits the field.
type qualityPending map[any]int64

func pendingReadAges(now time.Time) (qualityPending, bool) {
	ages := make(qualityPending)
	visited := 0
	fuseReadsInFlight.Range(func(key, owner any) bool {
		visited++
		if visited > 2*dashboardSessionLimit {
			return false
		}
		ages[owner] = max(ages[owner], now.Sub(fuseReadStart(key)).Milliseconds())
		return true
	})
	return ages, visited <= 2*dashboardSessionLimit
}

func (ages qualityPending) milliseconds(owner any) *int64 {
	if ages == nil {
		return nil
	}
	ms := ages[owner]
	return &ms
}

// Walk handles, not the TTFF registry. A session can survive its last close.
// Bound even released entries awaiting deletion and count duplicate handles
// against the limit before deciding which rows have unique identities.
func qualityReaders(source string, key []byte, includePending bool) ([]qualityReader, bool) {
	if source == "" || len(source) > qualityPathLimit || app == nil {
		return nil, false
	}
	torrents := make(map[string]*MkvHandle)
	visited, live := 0, 0
	complete := true
	app.activeHandles.Range(func(k, _ any) bool {
		visited++
		if visited > 2*dashboardSessionLimit {
			complete = false
			return false
		}
		h := k.(*MkvHandle)
		if h.released.Load() {
			return true
		}
		live++
		if live > dashboardSessionLimit || len(h.path) > qualityPathLimit || filepath.Clean(h.path) != h.path {
			complete = false
			return false
		}
		path, ok := subtitleRelativePath(source, h.path)
		if !ok || !qualityPathOK(path) {
			complete = false
			return false
		}
		if _, duplicate := torrents[path]; duplicate {
			torrents[path] = nil
		} else {
			torrents[path] = h
		}
		return true
	})
	if !complete {
		return nil, false
	}
	total, handles := liveUsenetSessions(dashboardSessionLimit - live)
	if total > len(handles) {
		return nil, false
	}
	var ages qualityPending
	if includePending {
		ages, complete = pendingReadAges(time.Now())
		if !complete {
			return nil, false
		}
	}
	rows := make([]qualityReader, 0, len(torrents)+total)
	for path, h := range torrents {
		if h == nil || h.released.Load() {
			continue
		}
		value, ok := sessions.Load(h.path)
		if !ok {
			continue
		}
		s := value.(*TTFFSession)
		if s.closed.Load() || s.playStopped.Load() || s.hash != h.openHash {
			continue
		}
		seek := s.seekStalls.Load()
		rows = append(rows, qualityReader{
			Source: "torrent", FileKey: qualityFileKey(key, path), ID: s.id,
			OpenedAt: time.Unix(0, s.openedAt.Load()).UTC(), Confirmed: s.confirmed.Load(),
			Stalls: s.stallCount.Load(), StallsAfterSeek: seek, FailedReads: s.failedReads.Load(),
			PendingMS: ages.milliseconds(h),
		})
	}
	for _, s := range handles {
		s.mu.Lock()
		v := s.view
		s.mu.Unlock()
		if !qualityPathOK(v.Path) || !strings.HasPrefix(v.Path, usenetRootName+"/") {
			return nil, false
		}
		rows = append(rows, qualityReader{
			Source: "usenet", FileKey: qualityFileKey(key, v.Path), ID: v.ID,
			OpenedAt: time.Unix(0, v.OpenedAt).UTC(), Stalls: v.Stalls,
			StallsAfterSeek: v.StallsAfterSeek, FailedReads: v.FailedReads,
			PendingMS: ages.milliseconds(s),
		})
	}
	// A handle may close while we wait for its counters. Never return such
	// a row, or infer uniqueness if another handle opened concurrently.
	count, now := liveUsenetSessions(dashboardSessionLimit - live)
	if count != total || !slices.Equal(now, handles) {
		return nil, false
	}
	return rows, true
}
