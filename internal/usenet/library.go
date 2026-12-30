package usenet

import (
	"context"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"flodni/internal/flog"
	"flodni/internal/mkvfilter"
)

var ErrCatalogFull = errors.New("Usenet catalog full")
var ErrManifestConflict = errors.New("Usenet manifest already exists on disk")

type Fetcher interface {
	Fetch(context.Context, string) (Article, error)
	// CheckAvailable verifies the entire selection without downloading the
	// bodies. A confirmed missing article returns ErrUnsupported.
	CheckAvailable(ctx context.Context, ids []string) error
}

// Release and its files are immutable after publication. Only the names,
// decoded sizes and content identity are safe to expose through the API.
type Release struct {
	ID     string            `json:"id"`
	Files  []*File           `json:"files"`
	digest [sha256.Size]byte // Full envelope, including any sealed member key.
}

type File struct {
	Name           string `json:"name"`
	Size           int64  `json:"size"`
	release        *Release
	ordinal        int
	spans          []span
	crypt          *archiveKey
	windowKeys     [2][32]byte
	windowCoverage [2]atomic.Int64
}

// record is the metadata-only on-disk representation. IDs are in yEnc part order.
type record struct {
	Name   string   `json:"name"`
	Size   int64    `json:"size"`
	Stride int64    `json:"stride,omitempty"`
	IDs    []string `json:"ids,omitempty"`
	Spans  []span   `json:"spans,omitempty"`
}

// A direct post is a single span containing the entire file. Persist spans
// only for archives so existing manifests keep their IDs and mount paths.
func (r record) mediaSpans() []span {
	if r.Spans != nil {
		return r.Spans
	}
	return []span{{Size: r.Size, Stride: r.Stride, IDs: r.IDs, Length: r.Size}}
}

type Library struct {
	identifyObfuscated bool

	dir         string
	archiveSeal cipher.AEAD
	locked      int64
	dirInfo     os.FileInfo
	source      Fetcher
	mu          sync.RWMutex
	releases    map[string]*Release
	manifests   manifestCache
	used        int64
	limit       int64
	invalid     int64
	unloaded    int64
	remnants    int64
	usageKnown  bool
	windowStore WindowStore
	windowSaves chan struct{}
	windowBytes atomic.Int64
	windowWarm  atomic.Pointer[windowWarmer]
}

func manifestID(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func validRecords(records []record) bool {
	return validManifestLayout(records, false)
}

func validManifestLayout(records []record, sealed bool) bool {
	if len(records) == 0 || len(records) > maxVideos {
		return false
	}
	seen := make(map[string]bool)
	segments := 0
	for i, r := range records {
		name, err := checkVideoName(r.Name)
		if err != nil || name == "" || name != r.Name || i > 0 && records[i-1].Name >= name {
			return false
		}
		if r.Spans != nil && (len(records) != 1 || len(r.Spans) < 2 || len(r.Spans) > maxVolumes ||
			r.Stride != 0 || r.IDs != nil) {
			return false
		}
		if sealed && r.Spans == nil {
			return false
		}
		remaining := r.Size
		if sealed {
			remaining = encryptedMemberSize(r.Size)
		}
		if remaining <= 0 {
			return false
		}
		for _, s := range r.mediaSpans() {
			segments += len(s.IDs)
			if segments > maxSegments || !s.validSize() || (r.Spans != nil && s.Offset == 0) || s.Length > remaining {
				return false
			}
			remaining -= s.Length
			for _, id := range s.IDs {
				if !validMessageID(id) || seen[id] {
					return false
				}
				seen[id] = true
			}
		}
		if remaining != 0 {
			return false
		}
	}
	return true
}

func mediaFiles(records []record, key *archiveKey) []*File {
	files := make([]*File, len(records))
	for i, r := range records {
		files[i] = &File{Name: r.Name, Size: r.Size, spans: r.mediaSpans()}
	}
	if key != nil {
		files[0].crypt = key
	}
	return files
}

// Both startup and admission validate the complete manifest before publishing.
// Drop the article lists and decrypted member key before sharing any pointer.
func (l *Library) publish(id string, files []*File, digest [sha256.Size]byte) *Release {
	rel := &Release{ID: id, Files: files, digest: digest}
	setWindowKeys(files, digest)
	for i, file := range files {
		file.release, file.ordinal = rel, i
		file.spans, file.crypt = nil, nil
	}
	l.releases[id] = rel
	return rel
}

func (l *Library) Get(id string) *Release {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.releases[id]
}

// Recheck verifies the published selection without fetching bodies, changing
// the catalog, or holding the library lock across provider calls.
func (l *Library) Recheck(ctx context.Context, id string) error {
	defer l.HoldWindowWarmup()()
	r := l.Get(id)
	if r == nil {
		return os.ErrNotExist
	}
	files, err := l.reopen(ctx, r, nil)
	if err != nil {
		return err
	}
	return l.checkAvailable(ctx, files)
}

func (l *Library) checkAvailable(ctx context.Context, files []*File) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var parts [][]string
	for _, file := range files {
		for _, s := range file.spans {
			parts = append(parts, s.IDs)
		}
	}
	if err := l.source.CheckAvailable(ctx, slices.Concat(parts...)); err != nil {
		return err
	}
	return ctx.Err()
}

func (l *Library) List() []*Release {
	l.mu.RLock()
	out := make([]*Release, 0, len(l.releases))
	for _, r := range l.releases {
		out = append(out, r)
	}
	l.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (l *Library) Add(ctx context.Context, nzb []byte) (*Release, error) {
	defer l.HoldWindowWarmup()()
	admission := nzbAdmission{identifyObfuscated: l.identifyObfuscated}
	defer admission.reset()
	records, err := admission.parse(nzb, l.ArchiveKeyReady())
	if err != nil {
		return nil, err
	}
	archive := archiveVolume.MatchString(records[0].Name)
	var capture *capturedWindows
	if l.windowStore != nil {
		count := len(records)
		if archive {
			count = 1
		}
		capture = &capturedWindows{library: l, files: make([]verifiedBoundaries, count)}
		defer func() {
			if capture != nil {
				capture.release()
			}
		}()
	}
	var key *archiveKey
	var shortVideo bool
	if archive {
		var retain func(int, verifiedBoundary)
		if capture != nil {
			retain = func(side int, b verifiedBoundary) { capture.retain(0, side, b) }
		}
		media, memberKey, err := l.probeArchive(ctx, records, admission, retain)
		admission.reset()
		if err != nil {
			return nil, err
		}
		records = []record{media}
		key = memberKey
	} else {
		for i := range records {
			first, last, err := l.probe(ctx, &records[i], admission)
			if err != nil {
				return nil, err
			}
			if !shortVideo && isMatroska(records[i].Name) {
				ends := verifiedBoundaries{{first.Begin, first.Data}, {last.Begin, last.Data}}
				shortVideo = mkvfilter.ShortMatroskaVideo(ends, records[i].Size)
			}
			if capture != nil {
				capture.retain(i, windowHead, verifiedBoundary{offset: first.Begin, data: first.Data})
				if len(records[i].IDs) > 1 {
					capture.retain(i, windowTail, verifiedBoundary{offset: last.Begin, data: last.Data})
				}
			}
		}
	}
	if !validManifestLayout(records, key != nil) {
		return nil, reject(reasonManifestLayout, ErrInvalidNZB)
	}
	// Only check playable content. Probe bodies may have come from cache,
	// so include the endpoints even when reimporting a known release.
	files := mediaFiles(records, key)
	if err := l.checkAvailable(ctx, files); err != nil {
		return nil, fmt.Errorf("check article availability: %w", err)
	}
	id, data, err := l.encodeManifest(records, key)
	if err != nil {
		return nil, err
	}
	release, committed, err := l.commit(ctx, id, data, files)
	if committed {
		if shortVideo {
			flog.Std.Warn("[Usenet] MKV metadata declares an unusually short primary video relative to audio or container duration")
		}
		if l.saveWindows(ctx, files, capture) {
			capture = nil // The cache worker releases any retained bytes.
		} else {
			l.enqueueWindows(files)
		}
	}
	return release, err
}

func (l *Library) commit(ctx context.Context, id string, data []byte, files []*File) (*Release, bool, error) {
	digest := sha256.Sum256(data)
	l.mu.Lock()
	if prev := l.releases[id]; prev != nil {
		l.mu.Unlock()
		// The catalog is append-only. Check the original envelope outside
		// the lock because a duplicate sealed import uses a fresh nonce.
		if _, err := l.reopen(ctx, prev, prev.Files); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, false, ErrManifestConflict
			}
			return nil, false, err
		}
		return prev, false, nil
	}
	defer l.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if !l.usageKnown || int64(len(data)) > l.limit-l.used {
		return nil, false, ErrCatalogFull
	}
	if err := l.writeManifest(id+".json", data); err != nil {
		return nil, false, fmt.Errorf("save manifest: %w", err)
	}
	l.used += int64(len(data))
	return l.publish(id, files, digest), true, nil
}
