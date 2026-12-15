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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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
						case <-release:
						case <-t.Context().Done():
							return
						}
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
						_, _ = fmt.Fprint(conn, "430 do not echo private details\r\n")
						continue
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
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := p.Fetch(ctx, "stall@test"); !errors.Is(err, context.DeadlineExceeded) {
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
	for _, connections := range []int{0, 1, 2, DefaultProviderConnections, 8, 9} {
		p, err := NewProviderWithConnections(t.Context(), "example.test:563", "reader", "fixture", connections)
		if connections < 2 || connections > 8 {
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
	for _, connections := range []int{2, DefaultProviderConnections} {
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
