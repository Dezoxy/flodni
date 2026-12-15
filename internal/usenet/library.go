package usenet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"flodni/internal/atomicfile"
)

const maxCatalogBytes = 128 << 20

var ErrCatalogFull = errors.New("Usenet catalog full")

type Fetcher interface {
	Fetch(context.Context, string) (Article, error)
	// CheckAvailable verifies the entire selection without downloading the
	// bodies. A confirmed missing article returns ErrUnsupported.
	CheckAvailable(ctx context.Context, ids []string) error
}

// Release and its files are immutable after publication. Only the names,
// decoded sizes and content identity are safe to expose through the API.
type Release struct {
	ID    string  `json:"id"`
	Files []*File `json:"files"`
}

type File struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	spans []span
}

// record is the on-disk representation. IDs are in yEnc part order.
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
	dir      string
	source   Fetcher
	mu       sync.RWMutex
	releases map[string]*Release
	used     int64
}

func manifestID(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func Open(dir string, source Fetcher) (*Library, error) {
	if source == nil {
		return nil, errors.New("missing Usenet source")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create manifest directory: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("list manifests: %w", err)
	}
	l := &Library{dir: dir, source: source, releases: make(map[string]*Release)}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			continue
		}
		st, err := entry.Info()
		if err != nil {
			return nil, fmt.Errorf("stat manifest: %w", err)
		}
		if !st.Mode().IsRegular() || st.Size() > MaxNZBBytes || st.Size() > maxCatalogBytes-l.used {
			return nil, errors.New("invalid or oversized manifest")
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("read manifest: %w", err)
		}
		var records []record
		if manifestID(data) != id || json.Unmarshal(data, &records) != nil || !validRecords(records) {
			return nil, errors.New("invalid Usenet manifest")
		}
		l.publish(id, mediaFiles(records), len(data))
	}
	return l, nil
}

func validRecords(records []record) bool {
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
		remaining := r.Size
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

func mediaFiles(records []record) []*File {
	files := make([]*File, len(records))
	for i, r := range records {
		files[i] = &File{Name: r.Name, Size: r.Size, spans: r.mediaSpans()}
	}
	return files
}

func (l *Library) publish(id string, files []*File, n int) *Release {
	rel := &Release{ID: id, Files: files}
	l.releases[id] = rel
	l.used += int64(n)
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
	r := l.Get(id)
	if r == nil {
		return os.ErrNotExist
	}
	return l.checkAvailable(ctx, r.Files)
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
	records, err := parseNZB(nzb)
	if err != nil {
		return nil, err
	}
	if archiveVolume.MatchString(records[0].Name) {
		media, err := l.probeArchive(ctx, records)
		if err != nil {
			return nil, err
		}
		records = []record{media}
	} else {
		for i := range records {
			if _, _, err := l.probe(ctx, &records[i]); err != nil {
				return nil, err
			}
		}
	}
	if !validRecords(records) {
		return nil, ErrInvalidNZB
	}
	// Only check playable content. Probe bodies may have come from cache,
	// so include the endpoints even when reimporting a known release.
	files := mediaFiles(records)
	if err := l.checkAvailable(ctx, files); err != nil {
		return nil, fmt.Errorf("check article availability: %w", err)
	}
	data, err := json.Marshal(records)
	if err != nil {
		return nil, fmt.Errorf("encode manifest: %w", err)
	}
	if len(data) > MaxNZBBytes {
		return nil, ErrInvalidNZB
	}
	id := manifestID(data)
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if prev := l.releases[id]; prev != nil {
		return prev, nil
	}
	if int64(len(data)) > maxCatalogBytes-l.used {
		return nil, ErrCatalogFull
	}
	if err := atomicfile.WriteFile(filepath.Join(l.dir, id+".json"), data, 0600); err != nil {
		return nil, fmt.Errorf("save manifest: %w", err)
	}
	return l.publish(id, files, len(data)), nil
}
