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

type reopenKey struct {
	key    [32]byte
	offset int64
}

// Capture keys from real admission so the full records can be staged within the
// Store's own save budget, independently of admission's optional save budget.
type reopenKeyRecorder chan reopenKey

func (reopenKeyRecorder) Load(context.Context, [32]byte) (int64, []byte, bool) {
	return 0, nil, false
}

func (r reopenKeyRecorder) Save(ctx context.Context, key [32]byte, offset int64, _ []byte) bool {
	select {
	case r <- reopenKey{key, offset}:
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
		window = 4 << 20
		probe  = 4 << 10
		quota  = 16 << 20
	)
	catalog, index := t.TempDir(), t.TempDir()
	head := bytes.Repeat([]byte("head"), window/4)
	tail := bytes.Repeat([]byte("tail"), window/4)
	copy(head, []byte{0x1a, 0x45, 0xdf, 0xa3})

	var nzb strings.Builder
	nzb.WriteString(`<nzb><file subject="fixture.mkv"><segments>`)
	ids := make([]string, parts)
	for i := range ids {
		ids[i] = fmt.Sprintf("part-%d@fixture.invalid", i+1)
		fmt.Fprintf(&nzb, `<segment number="%d">%s</segment>`, i+1, ids[i])
	}
	nzb.WriteString(`</segments></file></nzb>`)
	admission := &reopenProvider{ids: ids, articles: map[string]usenet.Article{
		ids[0]:       {Data: head[:stride], Size: size, Part: 1, Total: parts},
		ids[parts-1]: {Data: tail[window-stride:], Size: size, Begin: size - stride, Part: parts, Total: parts},
	}}
	library, err := usenet.Open(catalog, admission)
	if err != nil {
		t.Fatal(err)
	}
	keys := make(reopenKeyRecorder, 2)
	library.SetWindowStore(keys)
	release, err := library.Add(t.Context(), []byte(nzb.String()))
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || admission.bodies != 2 {
		t.Fatalf("admission recorded %d keys and fetched %d articles", len(keys), admission.bodies)
	}
	headKey, tailKey := <-keys, <-keys
	if headKey.offset != 0 || tailKey.offset != size-stride || headKey.key == tailKey.key {
		t.Fatalf("unexpected edge keys or offsets: head %d, tail %d", headKey.offset, tailKey.offset)
	}

	store := openTestStore(t, index, quota, testGuard{})
	requireSave(t, store, headKey.key, 0, head)
	requireSave(t, store, tailKey.key, size-window, tail)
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
	readEdge(size-probe, tail[window-probe:], 2)

	n, err := library.ReadAt(t.Context(), file, buf, window)
	if n != 0 || !errors.Is(err, errReopenArticle) || reject.bodies != 1 {
		t.Fatalf("uncached middle: n=%d err=%v BODY attempts=%d", n, err, reject.bodies)
	}
}
