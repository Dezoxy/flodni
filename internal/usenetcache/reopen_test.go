package usenetcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flodni/internal/usenet"
)

var errReopenArticle = errors.New("synthetic article unavailable")

type reopenProvider struct {
	ids      []string
	articles map[string]usenet.Article
	bodies   int
}

func (p *reopenProvider) Fetch(_ context.Context, id string) (usenet.Article, error) {
	p.bodies++
	if article, ok := p.articles[id]; ok {
		return article, nil
	}
	return usenet.Article{}, errReopenArticle
}

func (p *reopenProvider) CheckAvailable(_ context.Context, ids []string) error {
	if len(p.ids) == 0 || !slices.Equal(ids, p.ids) {
		return errReopenArticle
	}
	return nil
}

type reopenEdge struct {
	key    [32]byte
	offset int64
	data   []byte
}

// Capture the admitted records so they can be staged within the Store's
// own save budget, independently of admission's optional save budget.
type reopenRecorder chan reopenEdge

func (reopenRecorder) Load(context.Context, [32]byte) (int64, []byte, bool) {
	return 0, nil, false
}

func (r reopenRecorder) Save(ctx context.Context, key [32]byte, offset int64, data []byte) bool {
	select {
	case r <- reopenEdge{key, offset, data}:
		return true
	case <-ctx.Done():
		return false
	}
}

func TestFirstEdgeReadsAfterStoreAndCatalogReopen(t *testing.T) {
	const (
		stride = 1 << 20
		parts  = 9
		size   = parts * stride
		middle = 4 << 20
		probe  = 4 << 10
		quota  = 16 << 20
	)
	catalog, index := t.TempDir(), t.TempDir()
	head := bytes.Repeat([]byte("head"), stride/4)
	tail := bytes.Repeat([]byte("tail"), stride/4)
	copy(head, []byte{0x1a, 0x45, 0xdf, 0xa3})
	copy(tail[stride-4:], "last")

	var nzb strings.Builder
	nzb.WriteString(`<nzb><file subject="fixture.mkv"><segments>`)
	ids := make([]string, parts)
	for i := range ids {
		ids[i] = fmt.Sprintf("part-%d@fixture.invalid", i+1)
		fmt.Fprintf(&nzb, `<segment number="%d">%s</segment>`, i+1, ids[i])
	}
	nzb.WriteString(`</segments></file></nzb>`)
	admission := &reopenProvider{ids: ids, articles: map[string]usenet.Article{
		ids[0]:       {Data: head, Size: size, Part: 1, Total: parts},
		ids[parts-1]: {Data: tail, Size: size, Begin: size - stride, Part: parts, Total: parts},
	}}
	library, err := usenet.Open(catalog, admission)
	if err != nil {
		t.Fatal(err)
	}
	edges := make(reopenRecorder, 2)
	library.SetWindowStore(edges)
	release, err := library.Add(t.Context(), []byte(nzb.String()))
	if err != nil {
		t.Fatal(err)
	}
	if len(edges) != 2 || admission.bodies != 2 {
		t.Fatalf("admission recorded %d edges and fetched %d articles", len(edges), admission.bodies)
	}
	first, last := <-edges, <-edges
	if first.offset != 0 || last.offset != size-stride || first.key == last.key {
		t.Fatalf("unexpected edge keys or offsets: head %d, tail %d", first.offset, last.offset)
	}

	if !bytes.Equal(first.data, head) || !bytes.Equal(last.data, tail) {
		t.Fatal("admission did not retain both complete boundary articles")
	}

	// The production lookup budget includes checksumming a whole cold
	// record. Exercise it with exactly the two admitted 1 MiB articles.
	store := openTestStore(t, index, quota, testGuard{})
	requireSave(t, store, first.key, first.offset, first.data)
	requireSave(t, store, last.key, last.offset, last.data)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openTestStore(t, index, quota, testGuard{})
	reject := &reopenProvider{}
	library, err = usenet.Open(catalog, reject)
	if err != nil {
		t.Fatal(err)
	}
	library.SetWindowStore(store)
	loaded := library.Get(release.ID)
	if loaded == nil || len(loaded.Files) != 1 {
		t.Fatal("accepted fixture missing from reopened catalog")
	}
	file := loaded.Files[0]
	buf := make([]byte, probe)
	readEdge := func(off int64, want []byte, hits uint64) {
		t.Helper()
		start := time.Now()
		n, err := library.ReadAt(t.Context(), file, buf, off)
		stats := store.Stats()
		if err != nil || n != len(buf) || !bytes.Equal(buf, want) || stats.Hits != hits || stats.Misses != 0 || reject.bodies != 0 {
			t.Fatalf("offset %d after %v: n=%d err=%v hits=%d want=%d misses=%d BODY attempts=%d", off, time.Since(start), n, err, stats.Hits, hits, stats.Misses, reject.bodies)
		}
		t.Logf("first cold record read at %d took %v", off, time.Since(start))
	}
	readEdge(0, head[:probe], 1)
	readEdge(size-probe, tail[stride-probe:], 2)

	// Check the reopened inventory only after both cold reads.
	for _, edge := range []reopenEdge{first, last} {
		saved, ok := store.disk.entries[edge.key]
		if !ok || saved.offset != edge.offset || saved.length != stride {
			t.Fatalf("admission record at %d: stored offset=%d length=%d", edge.offset, saved.offset, saved.length)
		}
	}

	n, err := library.ReadAt(t.Context(), file, buf, middle)
	if n != 0 || !errors.Is(err, errReopenArticle) || reject.bodies != 1 {
		t.Fatalf("uncached middle: n=%d err=%v BODY attempts=%d", n, err, reject.bodies)
	}
}

// A full cold window can legitimately exceed the playback lookup budget.
// Check its persisted contents and geometry directly, below Store.Load.
func TestFullEdgeRecordsAfterStoreReopen(t *testing.T) {
	const (
		window = 4 << 20
		size   = 9 << 20
		quota  = 16 << 20
	)
	edges := []reopenEdge{
		{cacheKey(1), 0, bytes.Repeat([]byte("head"), window/4)},
		{cacheKey(2), size - window, bytes.Repeat([]byte("tail"), window/4)},
	}
	index := t.TempDir()
	store := openTestStore(t, index, quota, testGuard{})
	for _, edge := range edges {
		requireSave(t, store, edge.key, edge.offset, edge.data)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	disk, err := openDisk(index, quota, testGuard{}, &Store{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := disk.close(); err != nil {
			t.Error(err)
		}
	}()
	for _, edge := range edges {
		got, ok := disk.load(edge.key)
		if !ok || got.offset != edge.offset || !bytes.Equal(got.data, edge.data) {
			t.Fatalf("full record at %d: loaded=%v offset=%d length=%d", edge.offset, ok, got.offset, len(got.data))
		}
	}
}
