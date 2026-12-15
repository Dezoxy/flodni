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
	"sort"
	"strings"
	"sync"

	"flodni/internal/atomicfile"
)

const maxCatalogBytes = 128 << 20

var ErrCatalogFull = errors.New("Usenet catalog full")

type Fetcher interface {
	Fetch(context.Context, string) (Article, error)
}

// Release and its files are immutable after publication. Only the names,
// decoded sizes and content identity are safe to expose through the API.
type Release struct {
	ID    string  `json:"id"`
	Files []*File `json:"files"`
}

type File struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	stride int64
	ids    []string
}

// record is the on-disk representation. IDs are in yEnc part order.
type record struct {
	Name   string   `json:"name"`
	Size   int64    `json:"size"`
	Stride int64    `json:"stride"`
	IDs    []string `json:"ids"`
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
		l.publish(id, records, len(data))
	}
	return l, nil
}

func validRecords(records []record) bool {
	if len(records) == 0 || len(records) > maxVideos {
		return false
	}
	segments := 0
	for i, r := range records {
		name, err := checkVideoName(r.Name)
		segments += len(r.IDs)
		if err != nil || name == "" || name != r.Name || i > 0 && records[i-1].Name >= name || segments > maxSegments || !r.validSize() {
			return false
		}
		for _, id := range r.IDs {
			if !validMessageID(id) {
				return false
			}
		}
	}
	return true
}

func (l *Library) publish(id string, records []record, n int) *Release {
	rel := &Release{ID: id}
	for _, r := range records {
		rel.Files = append(rel.Files, &File{Name: r.Name, Size: r.Size, stride: r.Stride, ids: r.IDs})
	}
	l.releases[id] = rel
	l.used += int64(n)
	return rel
}

func (l *Library) Get(id string) *Release {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.releases[id]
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
	for i := range records {
		if err := l.probe(ctx, &records[i]); err != nil {
			return nil, err
		}
	}
	if !validRecords(records) {
		return nil, ErrInvalidNZB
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
	return l.publish(id, records, len(data)), nil
}
