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
				for in.Scan() {
					requests.Add(1)
					header := "=ybegin part=2 total=2 line=128 size=8 name=fixture.mkv\r\n=ypart begin=5 end=8"
					checksum := fmt.Sprintf("pcrc32=%08x", crc32.ChecksumIEEE([]byte("abcd")))
					payload := "\x8b\x8c\x8d\x8e" // yEnc adds 42 to each byte of "abcd".
					switch in.Text() {
					case "BODY <head@test>":
						header = "=ybegin part=1 total=2 line=128 size=8 name=fixture.mkv\r\n=ypart begin=1 end=4"
						payload = "Do=I\xcd" // EBML signature, escaping the encoded tab.
						checksum = fmt.Sprintf("pcrc32=%08x", crc32.ChecksumIEEE([]byte("\x1a\x45\xdf\xa3")))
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
	p, err := newProvider(t.Context(), addr, "reader", "fixture", roots)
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
		p, err := newProvider(t.Context(), addr, "reader", "fixture", roots)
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
