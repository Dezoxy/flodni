package usenet

import (
	"bytes"
	"sync"
	"testing"
	"time"
)

func TestTrafficConcurrentReadsAndSockets(t *testing.T) {
	before := TrafficSnapshot()
	started, release := make(chan string, 1), make(chan struct{})
	addr, roots, requests := articleServerWithGate(t, started, release)
	p, err := newProvider(t.Context(), addr, "reader", "fixture", 2, roots)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		want := TrafficSnapshot()
		want.ConnectedSockets = before.ConnectedSockets
		want.ActiveTransfers = before.ActiveTransfers
		if err := p.Close(); err != nil {
			t.Error(err)
		}
		if got := TrafficSnapshot(); got != want {
			t.Errorf("after close: %+v, want %+v", got, want)
		}
	})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	if got := TrafficSnapshot(); got != before {
		t.Fatalf("lazy provider changed traffic: %+v, before: %+v", got, before)
	}
	if err := p.CheckAvailable(t.Context(), []string{"single@test"}); err != nil {
		t.Fatal(err)
	}
	want := before
	want.ConnectedSockets++
	if got := TrafficSnapshot(); got != want {
		t.Fatalf("idle maintenance socket after STAT: %+v, want %+v", got, want)
	}

	l := &Library{source: p}
	f := &File{Size: 4, spans: record{Size: 4, Stride: 4, IDs: []string{"single@test"}}.mediaSpans()}
	const readers = 8
	var wg sync.WaitGroup
	sources := make(chan ReadSources, readers)
	for range readers {
		wg.Go(func() {
			var buf [2]byte
			n, src, err := l.ReadAtWithSources(t.Context(), f, buf[:], 1)
			sources <- src
			if err != nil || n != 2 || string(buf[:]) != "bc" {
				t.Errorf("read %q: %d, %v", buf, n, err)
			}
			_ = TrafficSnapshot()
		})
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("playback did not start")
	}
	// All followers must have missed the cache before the reply arrives.
	deadline := time.Now().Add(5 * time.Second)
	for {
		p.mu.Lock()
		waiting := p.waiting.Len()
		p.mu.Unlock()
		if waiting == readers-1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d followers joined", waiting)
		}
		time.Sleep(time.Millisecond)
	}
	want.ConnectedSockets++
	want.ActiveTransfers++
	want.RAMMisses++
	if got := TrafficSnapshot(); got != want {
		t.Errorf("blocked BODY: %+v, want %+v", got, want)
	}
	unblock()
	wg.Wait()
	close(sources)
	var leaders int
	for src := range sources {
		switch src {
		case ReadSources{NetworkBytes: 2}:
			leaders++
		case ReadSources{UnknownBytes: 2}:
		default:
			t.Fatalf("unexpected shared read attribution: %+v", src)
		}
	}
	if leaders != 1 {
		t.Fatalf("%d network readers, want one", leaders)
	}
	want.ActiveTransfers--
	want.DownloadedBytes += 4
	want.DownloadedArticles++
	want.ServedBytes += 2 * readers
	want.ServedNetworkBytes += 2
	if got := TrafficSnapshot(); got != want || requests.Load() != 1 {
		t.Errorf("after %d BODY requests: %+v, want %+v", requests.Load(), got, want)
	}
}

func TestTrafficWarmupDiskAndFailedReads(t *testing.T) {
	addr, roots, requests := articleServer(t)
	p, err := newProvider(t.Context(), addr, "reader", "fixture", 2, roots)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	want := TrafficSnapshot()
	if _, fetched, err := p.fetchWindow(t.Context(), "ok@test", 4); err != nil || !fetched {
		t.Fatalf("warm transfer: fetched=%t err=%v", fetched, err)
	}
	if _, fetched, err := p.fetchWindow(t.Context(), "ok@test", 4); err != nil || fetched {
		t.Fatalf("warm cache: fetched=%t err=%v", fetched, err)
	}
	want.ConnectedSockets++
	want.RAMMisses++
	want.RAMHits++
	want.DownloadedBytes += 4
	want.DownloadedArticles++
	if got := TrafficSnapshot(); got != want {
		t.Fatalf("warmup: %+v, want %+v", got, want)
	}
	f := &File{Size: 8, spans: record{Size: 8, Stride: 4, IDs: []string{"head@test", "ok@test"}}.mediaSpans()}
	f.windowKeys[windowTail][0] = 1
	store := &memoryWindowStore{}
	store.Save(t.Context(), f.windowKeys[windowHead], 0, []byte("head"))
	l := &Library{source: p, windowStore: store}
	buf := make([]byte, 4)
	n, src, err := l.ReadAtWithSources(t.Context(), f, buf, 2)
	if err != nil || n != 4 || string(buf) != "adab" || src != (ReadSources{DiskBytes: 2, RAMBytes: 2}) {
		t.Fatalf("mixed read: %q, %d, %+v, %v", buf, n, src, err)
	}
	want.DiskHits++
	want.DiskMisses++
	want.RAMHits++
	want.ServedBytes += 4
	want.ServedDiskBytes += 2
	want.ServedRAMBytes += 2
	if got := TrafficSnapshot(); got != want || requests.Load() != 1 {
		t.Fatalf("mixed cache read: %+v, want %+v, requests=%d", got, want, requests.Load())
	}

	f.spans[0].IDs[1] = "invalid@test"
	if n, src, err := l.ReadAtWithSources(t.Context(), f, buf, 2); n != 2 || err == nil || src != (ReadSources{DiskBytes: 2}) {
		t.Fatalf("expected partial read before bad CRC, got %d, %+v, %v", n, src, err)
	}
	want.DiskHits++
	want.DiskMisses++
	want.RAMMisses++
	want.ServedBytes += 2
	want.ServedDiskBytes += 2
	got := TrafficSnapshot()
	// The pool may retire a socket after an invalid reply.
	want.ConnectedSockets = got.ConnectedSockets
	if got != want {
		t.Fatalf("partial read: %+v, want %+v", got, want)
	}
}

func TestTrafficEncryptedReadExcludesPadding(t *testing.T) {
	l, f, _, plain := testEncryptedRead(t, 37, 7, 9)
	want := TrafficSnapshot()
	buf := make([]byte, 6)
	n, src, err := l.ReadAtWithSources(t.Context(), f, buf, 31)
	if err != nil || n != 6 || !bytes.Equal(buf, plain[31:]) || src != (ReadSources{UnknownBytes: 6}) {
		t.Fatalf("decrypted slice: %d bytes, %+v, %v", n, src, err)
	}
	want.ServedBytes += 6
	if got := TrafficSnapshot(); got != want {
		t.Fatalf("decrypted slice: %+v, want %+v", got, want)
	}
}
