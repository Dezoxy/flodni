package usenet

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"hash/crc32"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/javi11/nntppool/v5"
)

// Serve synthetic articles over a real TLS connection with a test-only trust root.
func articleServer(t *testing.T) (string, *x509.CertPool, *atomic.Int32) {
	t.Helper()
	return articleServerWithGate(t, nil, nil)
}

func articleServerWithGate(t *testing.T, started chan<- string, release <-chan struct{}) (string, *x509.CertPool, *atomic.Int32) {
	t.Helper()
	return articleServerWithGates(t, started, release, nil, nil)
}

func articleServerWithGates(t *testing.T, started chan<- string, release <-chan struct{}, statStarted chan<- struct{}, statRelease <-chan struct{}) (string, *x509.CertPool, *atomic.Int32) {
	t.Helper()
	return articleServerWithBodyGate(t, started, func(string) <-chan struct{} { return release }, statStarted, statRelease)
}

func articleServerWithBodyGate(t *testing.T, started chan<- string, bodyGate func(string) <-chan struct{}, statStarted chan<- struct{}, statRelease <-chan struct{}) (string, *x509.CertPool, *atomic.Int32) {
	t.Helper()
	return articleServerWithReplies(t, started, bodyGate, statStarted, statRelease, nil)
}

func articleServerWithReplies(t *testing.T, started chan<- string, bodyGate func(string) <-chan struct{}, statStarted chan<- struct{}, statRelease <-chan struct{}, replies map[string]string) (string, *x509.CertPool, *atomic.Int32) {
	t.Helper()
	cert := httptest.NewTLSServer(nil)
	defer cert.Close()
	roots := x509.NewCertPool()
	roots.AddCert(cert.Certificate())
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: cert.TLS.Certificates, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				_, _ = fmt.Fprint(conn, "200 ready\r\n")
				in := bufio.NewScanner(conn)
				if !in.Scan() || in.Text() != "AUTHINFO USER reader" {
					return
				}
				_, _ = fmt.Fprint(conn, "381 password required\r\n")
				if !in.Scan() || in.Text() != "AUTHINFO PASS fixture" {
					return
				}
				_, _ = fmt.Fprint(conn, "281 ok\r\n")
				firstStat := true
				for in.Scan() {
					if id, ok := strings.CutPrefix(in.Text(), "STAT "); ok {
						if firstStat && statStarted != nil {
							firstStat = false
							select {
							case statStarted <- struct{}{}:
							case <-t.Context().Done():
								return
							}
							select {
							case <-statRelease:
							case <-t.Context().Done():
								return
							}
						}
						if id == "<missing@test>" {
							_, _ = fmt.Fprint(conn, "430 missing\r\n")
						} else {
							_, _ = fmt.Fprintf(conn, "223 0 %s\r\n", id)
						}
						continue
					}
					n := requests.Add(1)
					if started != nil {
						select {
						case started <- in.Text():
						case <-t.Context().Done():
							return
						}
						select {
						case <-bodyGate(in.Text()):
						case <-t.Context().Done():
							return
						}
					}
					if body, ok := replies[in.Text()]; ok {
						_, _ = fmt.Fprintf(conn, "222 0 %s\r\n%s\r\n.\r\n", strings.TrimPrefix(in.Text(), "BODY "), body)
						continue
					}
					header := "=ybegin part=2 total=2 line=128 size=8 name=fixture.mkv\r\n=ypart begin=5 end=8"
					checksum := fmt.Sprintf("pcrc32=%08x", crc32.ChecksumIEEE([]byte("abcd")))
					payload := "\x8b\x8c\x8d\x8e" // yEnc adds 42 to each byte of "abcd".
					switch in.Text() {
					case "BODY <head@test>":
						header = "=ybegin part=1 total=2 line=128 size=8 name=fixture.mkv\r\n=ypart begin=1 end=4"
						payload = "Do=I\xcd" // EBML signature, escaping the encoded tab.
						checksum = fmt.Sprintf("pcrc32=%08x", crc32.ChecksumIEEE([]byte("\x1a\x45\xdf\xa3")))
					case "BODY <retry@test>":
						if n == 1 {
							checksum = "pcrc32=deadbeef"
						}
					case "BODY <ok@test>":
					case "BODY <single@test>":
						header = "=ybegin line=128 size=4 name=fixture.mkv"
						checksum = strings.TrimPrefix(checksum, "p")
					case "BODY <invalid@test>":
						checksum = "pcrc32=deadbeef"
					case "BODY <nocrc@test>":
						checksum = ""
					case "BODY <size@test>":
						header = strings.Replace(header, "end=8", "end=7", 1)
					case "BODY <stall@test>":
						continue
					default:
						if !strings.HasPrefix(in.Text(), "BODY <viewer-") || !strings.HasSuffix(in.Text(), "@test>") {
							_, _ = fmt.Fprint(conn, "430 do not echo private details\r\n")
							continue
						}
						header = "=ybegin line=128 size=4 name=fixture.mkv"
						checksum = strings.TrimPrefix(checksum, "p")
					}
					_, _ = fmt.Fprintf(conn, "222 0 %s\r\n%s\r\n%s\r\n=yend size=4 %s\r\n.\r\n", strings.TrimPrefix(in.Text(), "BODY "), header, payload, checksum)
				}
			})
		}
	})
	t.Cleanup(func() { _ = ln.Close(); wg.Wait() })
	return ln.Addr().String(), roots, &requests
}

func TestProviderFetch(t *testing.T) {
	addr, roots, requests := articleServer(t)
	p, err := newProvider(t.Context(), addr, "reader", "fixture", DefaultProviderConnections, roots)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if requests.Load() != 0 {
		t.Fatal("unexpected startup request")
	}
	a, err := p.Fetch(t.Context(), "ok@test")
	if err != nil || string(a.Data) != "abcd" || a.Part != 2 || a.Total != 2 || a.Begin != 4 || a.Size != 8 {
		t.Fatalf("multipart: %+v, %v", a, err)
	}
	var readers sync.WaitGroup
	for range 16 {
		readers.Go(func() {
			if hit, err := p.Fetch(t.Context(), "ok@test"); err != nil || string(hit.Data) != "abcd" {
				t.Errorf("cached: %+v, %v", hit, err)
			}
		})
	}
	readers.Wait()
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want 1", requests.Load())
	}
	single, err := p.Fetch(t.Context(), "single@test")
	if err != nil || single.Part != 1 || single.Begin != 0 || single.Size != 4 || string(single.Data) != "abcd" {
		t.Fatalf("single: %+v, %v", single, err)
	}
	for _, id := range []string{"invalid@test", "nocrc@test", "size@test", "missing@test"} {
		if a, err := p.Fetch(t.Context(), id); err == nil || len(a.Data) != 0 || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), id) {
			t.Fatalf("bad article %s: %+v, %v", id, a, err)
		} else if errors.Is(err, ErrUnsupported) != (id == "missing@test") {
			t.Fatalf("unexpected missing-article classification for %s: %v", id, err)
		} else if errors.Is(err, ErrProviderTimeout) || (id == "missing@test" && errors.Is(err, ErrProviderOther)) ||
			(id == "nocrc@test" && !errors.Is(err, ErrProviderOther)) {
			t.Errorf("unexpected BODY evidence for %s: %v", id, err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := p.Fetch(ctx, "stall@test"); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrProviderTimeout) {
		t.Fatalf("stalled: %v", err)
	}
	if _, err := p.Fetch(ctx, "ok@test"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancelled cache hit: %v", err)
	}
}

func TestProviderValidation(t *testing.T) {
	for _, tc := range [][3]string{{"host", "user", "pass"}, {":563", "user", "pass"}, {"host:65536", "user", "pass"}, {"host:0", "user", "pass"}, {"host:563", "", "pass"}, {"host:563", "user", " "}, {"host:563", "user\n", "pass"}, {"host:563", "user", "pass\r"}} {
		if p, err := NewProvider(t.Context(), tc[0], tc[1], tc[2]); err == nil {
			_ = p.Close()
			t.Errorf("accepted invalid provider configuration")
		}
	}
	addr, _, requests := articleServer(t)
	p, err := NewProvider(t.Context(), addr, "reader", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, id := range []string{"", "<ok@test>", "a\r\nb@test", "@test", "a@", "a@b@c", "a b@test", "a\x00@test", strings.Repeat("x", 247) + "@t"} {
		if _, err := p.Fetch(t.Context(), id); err == nil {
			t.Errorf("accepted invalid ID %q", id)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := p.Fetch(ctx, "ok@test"); err == nil || errors.Is(err, ErrUnsupported) || requests.Load() != 0 {
		t.Fatal("untrusted TLS certificate accepted or classified as a missing article")
	}
}

func TestProviderConnectionLimits(t *testing.T) {
	for _, connections := range []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 100} {
		p, err := NewProviderWithConnections(t.Context(), "example.test:563", "reader", "fixture", connections)
		if connections < 2 || (connections > 8 && connections != 12) {
			if err == nil {
				t.Errorf("accepted %d connections", connections)
				_ = p.Close()
			}
			continue
		}
		if err != nil {
			t.Fatalf("rejected %d connections: %v", connections, err)
		}
		if p.connections != connections {
			t.Errorf("connections = %d, want %d", p.connections, connections)
		}
		playback, maintenance := (connections+1)/2, connections/2
		entries := 8
		if connections == 12 {
			playback, maintenance, entries = 10, 2, 48
		}
		if p.cacheEntries() != entries {
			t.Errorf("%d connections: FIFO capacity = %d, want %d", connections, p.cacheEntries(), entries)
		}
		if p.playbackSlots() != playback || p.maintenanceSlots() != maintenance {
			t.Errorf("%d connections: playback = %d, maintenance = %d, want %d and %d",
				connections, p.playbackSlots(), p.maintenanceSlots(), playback, maintenance)
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProviderPlaybackRetainsSlotDuringSlowAdmission(t *testing.T) {
	started := make(chan string, 8)
	replies := make(chan struct{})
	release := sync.OnceFunc(func() { close(replies) })
	addr, roots, requests := articleServerWithGate(t, started, replies)
	p, err := newProvider(t.Context(), addr, "reader", "fixture", 2, roots)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	wantBody := func(want string) {
		t.Helper()
		select {
		case got := <-started:
			if got != "BODY <"+want+">" {
				t.Fatalf("got %q, want BODY for %s", got, want)
			}
		case <-ctx.Done():
			t.Fatal("body did not start:", ctx.Err())
		}
	}
	imported := make(chan error, 1)
	go func() {
		_, err := p.Fetch(ctx, "head@test")
		imported <- err
	}()
	wantBody("head@test")

	wait, cancelWait := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancelWait()
	if _, err := p.Fetch(wait, "queued@test"); !errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrProviderTimeout) || errors.Is(err, ErrProviderOther) {
		t.Fatalf("local maintenance slot deadline: %v", err)
	}

	admit, stopAdmission := context.WithCancel(ctx)
	defer stopAdmission()
	queued := make(chan error, 1)
	go func() {
		_, err := p.Fetch(admit, "ok@test")
		queued <- err
	}()
	library := &Library{source: p}
	file := &File{Size: 4, spans: []span{{Size: 4, Stride: 4, Length: 4, IDs: []string{"single@test"}}}}
	read := func() <-chan error {
		done := make(chan error, 1)
		go func() {
			var data [4]byte
			n, err := library.ReadAt(ctx, file, data[:], 0)
			if err == nil && (n != len(data) || string(data[:]) != "abcd") {
				err = fmt.Errorf("read %d bytes: %q", n, data)
			}
			done <- err
		}()
		return done
	}
	first, second := read(), read()
	wantBody("single@test")
	stopAdmission()
	if err := <-queued; !errors.Is(err, context.Canceled) {
		t.Fatalf("queued admission: %v", err)
	}
	release()
	for _, done := range []<-chan error{first, second, imported} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if requests.Load() != 2 {
		t.Fatalf("sent %d BODY requests, want one admission and one shared playback article", requests.Load())
	}
}

func TestProviderPlaybackDuringSlowSTATOnAllMaintenanceConnections(t *testing.T) {
	for _, connections := range []int{2, DefaultProviderConnections, 12} {
		t.Run(fmt.Sprint(connections), func(t *testing.T) {
			started := make(chan struct{}, connections)
			replies := make(chan struct{})
			release := sync.OnceFunc(func() { close(replies) })
			addr, roots, requests := articleServerWithGates(t, nil, nil, started, replies)
			p, err := newProvider(t.Context(), addr, "reader", "fixture", connections, roots)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = p.Close() })
			defer release()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ids := make([]string, p.maintenanceSlots()*statPipelineDepth)
			for i := range ids {
				ids[i] = fmt.Sprintf("status-%d@test", i)
			}
			checked := make(chan error, 1)
			go func() { checked <- p.CheckAvailable(ctx, ids) }()
			for range p.maintenanceSlots() {
				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal("STAT did not occupy each maintenance connection:", ctx.Err())
				}
			}
			select {
			case err := <-checked:
				t.Fatal("STAT finished before replies were released:", err)
			default:
			}
			article, err := p.FetchPlayback(ctx, "single@test")
			if err != nil || string(article.Data) != "abcd" || requests.Load() != 1 {
				t.Fatalf("playback stalled behind STATs: %q, %v", article.Data, err)
			}
			release()
			if err := <-checked; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestProviderBoundedWriter(t *testing.T) {
	var b articleBuffer
	if n, err := b.Write(make([]byte, MaxArticleBytes)); err != nil || n != MaxArticleBytes {
		t.Fatal(n, err)
	}
	if n, err := b.Write([]byte{1}); n != 0 || err == nil {
		t.Fatal("article limit was ignored")
	}
}

func TestProviderNZBRoundTrip(t *testing.T) {
	const nzb = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE nzb PUBLIC "-//newzBin//DTD NZB 1.1//EN" "http://www.newzbin.com/DTD/nzb/nzb-1.1.dtd">
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
  <file poster="fixture" date="1700000000" subject='[1/1] "fixture.mkv" yEnc (1/2)'>
    <groups><group>example</group></groups>
    <segments>
      <segment bytes="135" number="1">head@test</segment>
      <segment bytes="134" number="2">ok@test</segment>
    </segments>
  </file>
</nzb>`
	addr, roots, requests := articleServer(t)
	dir := t.TempDir()
	play := func(id string) string {
		t.Helper()
		p, err := newProvider(t.Context(), addr, "reader", "fixture", DefaultProviderConnections, roots)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		l, err := Open(dir, p)
		if err != nil {
			t.Fatal(err)
		}
		if id == "" {
			release, err := l.Add(t.Context(), []byte(nzb))
			if err != nil {
				t.Fatal(err)
			}
			id = release.ID
		}
		releases := l.List()
		if len(releases) != 1 || releases[0].ID != id || len(releases[0].Files) != 1 || releases[0].Files[0].Name != "fixture.mkv" {
			t.Fatal("expected one persisted release with fixture.mkv")
		}
		buf := make([]byte, 6)
		if n, err := l.ReadAt(t.Context(), releases[0].Files[0], buf, 2); err != nil || n != len(buf) || string(buf) != "\xdf\xa3abcd" {
			t.Fatalf("cross-part read: %x, %v", buf[:n], err)
		}
		return id
	}
	id := play("")
	play(id) // Reopen with a fresh NNTP pool and cold cache.
	if requests.Load() != 4 {
		t.Fatalf("expected two probes and two cold reads, got %d requests", requests.Load())
	}
}

func TestProviderPrefetch(t *testing.T) {
	for _, id := range []string{"ok@test", "retry@test"} {
		t.Run(id, func(t *testing.T) {
			started := make(chan string, 16)
			release := make(chan struct{})
			addr, roots, requests := articleServerWithGate(t, started, release)
			p, err := newProvider(t.Context(), addr, "reader", "fixture", DefaultProviderConnections, roots)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			p.Prefetch("bad id")
			p.Prefetch(id)
			select {
			case cmd := <-started:
				if cmd != "BODY <"+id+">" {
					t.Fatal(cmd)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no prefetch")
			}
			for range 20 {
				p.Prefetch(id)
				p.Prefetch("single@test")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			if _, err := p.Fetch(ctx, id); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("waiting reader: %v", err)
			}
			if n := requests.Load(); n != 1 {
				t.Fatalf("expected one in flight, got %d", n)
			}
			close(release)
			want := int32(1)
			if id == "retry@test" {
				want++
			}
			for range 2 {
				a, err := p.Fetch(t.Context(), id)
				if err != nil || string(a.Data) != "abcd" {
					t.Fatalf("foreground: %x %v", a.Data, err)
				}
				p.Prefetch(id)
			}
			if requests.Load() != want {
				t.Fatalf("requests=%d, want %d", requests.Load(), want)
			}
		})
	}
}

func TestProviderPrefetchClose(t *testing.T) {
	started := make(chan string, 8)
	release := make(chan struct{})
	defer close(release)
	addr, roots, requests := articleServerWithGate(t, started, release)
	p, err := newProvider(t.Context(), addr, "reader", "fixture", DefaultProviderConnections, roots)
	if err != nil {
		t.Fatal(err)
	}
	p.Prefetch("ok@test")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no prefetch")
	}
	closed := make(chan error, 1)
	go func() { closed <- p.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown stalled on speculative transfer")
	}
	p.Prefetch("single@test")
	if _, err := p.Fetch(t.Context(), "single@test"); !errors.Is(err, context.Canceled) || requests.Load() != 1 {
		t.Fatalf("fetch after close: %v", err)
	}
}

func TestProviderPrefetchDropsWhenBusy(t *testing.T) {
	started := make(chan string, 8)
	release := make(chan struct{})
	addr, roots, requests := articleServerWithGate(t, started, release)
	p, err := newProvider(t.Context(), addr, "reader", "fixture", DefaultProviderConnections, roots)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var readers sync.WaitGroup
	for i, id := range []string{"head@test", "ok@test", "single@test", "retry@test"} {
		readers.Go(func() {
			fetch := p.Fetch
			if i < p.playbackSlots() {
				fetch = p.FetchPlayback
			}
			if _, err := fetch(t.Context(), id); err != nil && id != "retry@test" {
				t.Error(err)
			}
		})
	}
	for range DefaultProviderConnections {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			close(release)
			readers.Wait()
			t.Fatal("foreground slots did not fill")
		}
	}
	p.Prefetch("missing@test")
	close(release)
	readers.Wait()
	p.background.Wait()
	if requests.Load() != DefaultProviderConnections {
		t.Fatalf("queued prefetch while busy, got %d requests", requests.Load())
	}
}

func TestProviderTenViewerSaturation(t *testing.T) {
	started := make(chan string, 16)
	firstGate, restGate := make(chan struct{}), make(chan struct{})
	releaseFirst := sync.OnceFunc(func() { close(firstGate) })
	releaseRest := sync.OnceFunc(func() { close(restGate) })
	addr, roots, requests := articleServerWithBodyGate(t, started, func(command string) <-chan struct{} {
		if command == "BODY <viewer-0@test>" {
			return firstGate
		}
		return restGate
	}, nil, nil)
	p, err := newProvider(t.Context(), addr, "reader", "fixture", 12, roots)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	defer releaseFirst()
	defer releaseRest()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	fetch := func(ctx context.Context, id string, playback bool) <-chan error {
		done := make(chan error, 1)
		go func() {
			read := p.Fetch
			if playback {
				read = p.FetchPlayback
			}
			article, err := read(ctx, id)
			if err == nil && string(article.Data) != "abcd" {
				err = fmt.Errorf("%s returned %q", id, article.Data)
			}
			done <- err
		}()
		return done
	}
	wait := func(done <-chan error) error {
		t.Helper()
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			t.Fatal("fetch did not finish:", ctx.Err())
			return ctx.Err()
		}
	}
	body := func() string {
		t.Helper()
		select {
		case command := <-started:
			return command
		case <-ctx.Done():
			t.Fatal("BODY did not start:", ctx.Err())
			return ""
		}
	}
	queued := func(id string, wantActive, wantMaintenance int) {
		t.Helper()
		for ctx.Err() == nil {
			p.mu.Lock()
			for e := p.waiting.Front(); e != nil; e = e.Next() {
				if e.Value.(articleWaiter).id == id {
					active, maintenance := len(p.active), p.nonPlayback
					p.mu.Unlock()
					if active != wantActive || maintenance != wantMaintenance {
						t.Fatalf("active = %d (%d maintenance), want %d (%d maintenance)",
							active, maintenance, wantActive, wantMaintenance)
					}
					return
				}
			}
			p.mu.Unlock()
			runtime.Gosched()
		}
		t.Fatalf("%s did not queue: %v", id, ctx.Err())
	}

	var pending []<-chan error
	want := make(map[string]bool)
	for i := range 12 {
		id := fmt.Sprintf("viewer-%d@test", i)
		want["BODY <"+id+">"] = true
		pending = append(pending, fetch(ctx, id, i < 10))
	}
	for range 12 {
		command := body()
		if !want[command] {
			t.Fatalf("unexpected BODY command %q", command)
		}
		delete(want, command)
	}
	cancelledCtx, cancelWaiter := context.WithCancel(ctx)
	defer cancelWaiter()
	cancelled := fetch(cancelledCtx, "viewer-cancelled@test", true)
	queued("viewer-cancelled@test", 12, 2)
	next := fetch(ctx, "viewer-next@test", true)
	queued("viewer-next@test", 12, 2)
	duplicate := fetch(ctx, "viewer-0@test", true)
	queued("viewer-0@test", 12, 2)
	if got := requests.Load(); got != 12 {
		t.Fatalf("BODY requests while saturated = %d, want 12", got)
	}
	cancelWaiter()
	if err := wait(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled fetch: %v", err)
	}
	releaseFirst()
	if got := body(); got != "BODY <viewer-next@test>" {
		t.Fatalf("next BODY command = %q", got)
	}
	if err := wait(duplicate); err != nil {
		t.Fatal(err)
	}
	releaseRest()
	for _, done := range append(pending, next) {
		if err := wait(done); err != nil {
			t.Fatal(err)
		}
	}
	if got := requests.Load(); got != 13 {
		t.Fatalf("BODY requests after drain = %d, want 13", got)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.active) != 0 || p.nonPlayback != 0 || p.waiting.Len() != 0 {
		t.Fatalf("scheduler leaked work: %d active, %d maintenance, %d waiting",
			len(p.active), p.nonPlayback, p.waiting.Len())
	}
}

func TestProviderArticleCacheFIFO(t *testing.T) {
	for _, tc := range []struct {
		connections, entries int
	}{{4, 8}, {12, 48}} {
		t.Run(fmt.Sprint(tc.connections), func(t *testing.T) {
			addr, roots, requests := articleServer(t)
			p, err := newProvider(t.Context(), addr, "reader", "fixture", tc.connections, roots)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = p.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			library := &Library{source: p}
			read := func(viewer int, offset int64, want string) {
				t.Helper()
				id := fmt.Sprintf("viewer-%d@test", viewer)
				file := &File{Size: 4, spans: []span{{Size: 4, Stride: 4, Length: 4, IDs: []string{id}}}}
				var data [2]byte
				n, err := library.ReadAt(ctx, file, data[:], offset)
				if err != nil || n != len(data) || string(data[:]) != want {
					t.Fatalf("read %s at %d: %d bytes %q, err = %v", id, offset, n, data, err)
				}
			}
			viewers := min(20, tc.entries)
			p.Prefetch("viewer-0@test")
			p.background.Wait()
			if got := requests.Load(); got != 1 {
				t.Fatalf("prefetch issued %d BODY requests, want 1", got)
			}
			for i := range viewers {
				read(i, 0, "ab")
			}
			for i := range viewers {
				read(i, 2, "cd")
			}
			if got := requests.Load(); got != int32(viewers) {
				t.Fatalf("adjacent reads issued %d BODY requests, want %d", got, viewers)
			}
			for i := viewers; i < tc.entries; i++ {
				read(i, 0, "ab")
			}
			read(0, 0, "ab") // A hit does not refresh FIFO order.
			read(tc.entries, 0, "ab")
			read(1, 2, "cd")
			if got := requests.Load(); got != int32(tc.entries+1) {
				t.Fatalf("after first wrap: %d BODY requests, want %d", got, tc.entries+1)
			}
			read(0, 2, "cd")
			read(1, 0, "ab")
			if got := requests.Load(); got != int32(tc.entries+3) {
				t.Fatalf("after two evictions: %d BODY requests, want %d", got, tc.entries+3)
			}
		})
	}
}

func TestProviderArticleCacheBackingBudget(t *testing.T) {
	const budget = 120
	p := &Provider{connections: 12}
	put := func(id string, capacity int) Article {
		t.Helper()
		article := Article{Data: make([]byte, 1, capacity)}
		p.remember(id, article, budget)
		return article
	}
	check := func(count, total int) {
		t.Helper()
		var actual int
		for i, entry := range p.cache {
			if i >= count && (entry.id != "" || entry.article.Data != nil) {
				t.Fatalf("unused entry %d retains a reference", i)
			}
			actual += cap(entry.article.Data)
		}
		if p.cacheCount != count || p.cacheBytes != total || actual != total {
			t.Fatalf("cache count = %d, bytes = %d (sum %d), want %d and %d",
				p.cacheCount, p.cacheBytes, actual, count, total)
		}
	}
	reader := put("first@test", 40)
	reader.Data[0] = 7
	put("second@test", 40)
	third := put("third@test", 20)
	put("third@test", 1) // Duplicate insertion must not change size, data or order.
	check(3, 100)
	put("oversized@test", budget+1)
	check(3, 100)
	replacement := put("replacement@test", 100)
	check(2, 120)
	gotThird, gotReplacement := p.cached("third@test").Data, p.cached("replacement@test").Data
	if p.cached("first@test").Data != nil || p.cached("second@test").Data != nil ||
		len(gotThird) != 1 || &gotThird[0] != &third.Data[0] ||
		len(gotReplacement) != 1 || &gotReplacement[0] != &replacement.Data[0] || reader.Data[0] != 7 {
		t.Fatal("eviction order, shared backing data, or reader lifetime changed")
	}
	put("full@test", budget)
	check(1, budget)

	const entries = 48
	for i := range entries * 3 {
		put(fmt.Sprintf("wrap-%d@test", i), 1)
		check(min(i+1, entries), min(i+1, entries))
	}
	for i := range entries * 3 {
		id := fmt.Sprintf("wrap-%d@test", i)
		if got, want := p.cached(id).Data != nil, i >= entries*2; got != want {
			t.Fatalf("after wrap, cached(%q) = %t, want %t", id, got, want)
		}
	}
	put("last@test", budget)
	check(1, budget)
}

func TestPlaybackFailure(t *testing.T) {
	addr, roots, requests := articleServer(t)
	p, err := newProvider(t.Context(), addr, "reader", "fixture", DefaultProviderConnections, roots)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, tc := range []struct {
		id, want string
	}{
		{"missing@test", "article_missing"},
		{"invalid@test", "provider_other"},
		{"invalid id", "local"},
	} {
		_, err := p.FetchPlayback(t.Context(), tc.id)
		if err == nil || PlaybackFailure(fmt.Errorf("read article: %w", err)) != tc.want {
			t.Errorf("%s: got %v, want %s", tc.id, err, tc.want)
		}
	}
	before := requests.Load()
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	_, err = p.FetchPlayback(ctx, "stall@test")
	if requests.Load() <= before || !errors.Is(err, context.DeadlineExceeded) || PlaybackFailure(err) != "provider_timeout" {
		t.Fatalf("in-flight deadline: %v", err)
	}
	_, err = p.FetchPlayback(ctx, "ok@test")
	if !errors.Is(err, context.DeadlineExceeded) || PlaybackFailure(err) != "local" {
		t.Fatalf("deadline before transfer: %v", err)
	}
}

func TestProviderProbeFailureEvidence(t *testing.T) {
	for _, tc := range []struct {
		raw  error
		want error
	}{
		{&nntppool.AttemptTimeoutError{Provider: "private", Phase: nntppool.PhaseResponse}, ErrProviderTimeout},
		{&nntppool.AttemptTimeoutError{Provider: "private", Phase: nntppool.PhaseDispatch, Cause: os.ErrDeadlineExceeded}, nil},
		{os.ErrDeadlineExceeded, ErrProviderTimeout},
		{nntppool.ErrCRCMismatch, ErrProviderOther},
		{&nntppool.Error{Code: 400, Message: "private"}, ErrProviderOther},
		{nntppool.ErrAuthRequired, nil},
		{nntppool.ErrAuthRejected, nil},
		{context.DeadlineExceeded, nil},
		{context.Canceled, nil},
		{errors.New("private provider_timeout"), nil},
	} {
		for _, cause := range []error{errStatUnconfirmed, errors.New("NNTP article fetch failed")} {
			safe := reject(reasonArticleUnconfirmed, cause)
			err := probeError(fmt.Errorf("private: %w", tc.raw), safe)
			if !errors.Is(err, cause) || errors.Is(err, tc.raw) || err.Error() != safe.Error() || RejectionReason(err) != reasonArticleUnconfirmed {
				t.Errorf("lost safe cause or retained provider detail: %v", err)
			}
			if errors.Is(err, ErrProviderTimeout) != (tc.want == ErrProviderTimeout) ||
				errors.Is(err, ErrProviderOther) != (tc.want == ErrProviderOther) {
				t.Errorf("probe evidence for %T = %v, want %v", tc.raw, err, tc.want)
			}
		}
	}
}

func TestProviderProbeTimeoutOnWire(t *testing.T) {
	for _, command := range []string{"BODY", "STAT"} {
		t.Run(command, func(t *testing.T) {
			started := make(chan struct{}, 10)
			release := make(chan struct{})
			defer close(release)
			addr, roots, requests := articleServerWithGates(t, nil, nil, started, release)
			client, err := nntppool.NewClient(t.Context(), []nntppool.Provider{{
				Name: "private", Host: addr, Connections: 2, SkipPing: true,
				Auth:           nntppool.Auth{Username: "reader", Password: "fixture"},
				TLSConfig:      &tls.Config{ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12, RootCAs: roots},
				AttemptTimeout: 200 * time.Millisecond,
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = client.Close() }()
			p := &Provider{maintenance: client, lifetime: t.Context(), connections: 4, active: make(map[string]bool), changed: make(chan struct{})}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if command == "BODY" {
				_, err = p.Fetch(ctx, "stall@test")
			} else {
				err = p.CheckAvailable(ctx, []string{"stall@test"})
			}
			if !errors.Is(err, ErrProviderTimeout) || RejectionReason(err) != reasonArticleUnconfirmed ||
				ctx.Err() != nil || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "@") ||
				(command == "BODY" && requests.Load() == 0) || (command == "STAT" && len(started) == 0) {
				t.Fatalf("expected sanitized on-wire timeout, got %v", err)
			}
		})
	}
}
