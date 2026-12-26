package usenet

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func statProvider(t *testing.T, pipeline bool, reply func(string) string) *Provider {
	t.Helper()
	threshold := 0
	if pipeline {
		threshold = DefaultProviderConnections + 1
	}
	return statProviderWithGate(t, DefaultProviderConnections, threshold, reply)
}

// Deferring replies until the threshold is reached tests pipelining on a cold pool.
func statProviderWithGate(t *testing.T, connections, threshold int, reply func(string) string) *Provider {
	t.Helper()
	cert := httptest.NewTLSServer(nil)
	defer cert.Close()
	roots := x509.NewCertPool()
	roots.AddCert(cert.Certificate())
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: cert.TLS.Certificates, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	if threshold == 0 {
		close(gate)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	count := 0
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
				responses := make(chan string, 64)
				defer close(responses)
				wg.Go(func() {
					select {
					case <-gate:
					case <-t.Context().Done():
						return
					}
					for response := range responses {
						_, _ = fmt.Fprint(conn, response+"\r\n")
					}
				})
				for in.Scan() {
					if !strings.HasPrefix(in.Text(), "STAT <") || !strings.HasSuffix(in.Text(), ">") {
						t.Error("expected only STAT commands")
						return
					}
					mu.Lock()
					count++
					if count == threshold {
						close(gate)
					}
					response := reply(in.Text()[6 : len(in.Text())-1])
					mu.Unlock()
					if response != "" {
						responses <- response
					}
				}
			})
		}
	})
	t.Cleanup(func() { _ = ln.Close(); wg.Wait() })
	p, err := newProvider(t.Context(), ln.Addr().String(), "reader", "fixture", connections, roots)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestAvailabilityPipelinesAllArticles(t *testing.T) {
	seen := make(chan string, 512)
	p := statProvider(t, true, func(id string) string {
		seen <- id
		return "223 0 <" + id + "> exists"
	})
	ids := make([]string, 137)
	for i := range ids {
		ids[i] = fmt.Sprintf("article%d@test", i)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := p.CheckAvailable(ctx, ids); err != nil {
		t.Fatal(err)
	}
	if len(seen) != len(ids) {
		t.Fatalf("checked %d of %d", len(seen), len(ids))
	}
	got := make(map[string]bool)
	for range ids {
		got[<-seen] = true
	}
	for _, id := range ids {
		if !got[id] {
			t.Fatal("omitted article")
		}
	}
}

func TestAvailabilityTenViewerPipelineDepth(t *testing.T) {
	const pending = 32 // Two maintenance connections with sixteen pending STATs apiece.
	p := statProviderWithGate(t, 12, pending, func(id string) string {
		return "223 0 <" + id + ">"
	})
	ids := make([]string, pending+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("article%d@test", i)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := p.CheckAvailable(ctx, ids); err != nil {
		t.Fatal(err)
	}
}

func TestAvailabilityCancelsOutstandingAfterMiss(t *testing.T) {
	var count atomic.Int32
	p := statProvider(t, true, func(id string) string {
		n := count.Add(1)
		switch {
		case n <= 64:
			return "223 0 <" + id + ">"
		case n == 65:
			return "430 private"
		default:
			return "" // all outstanding replies stall
		}
	})
	ids := make([]string, 256)
	for i := range ids {
		ids[i] = fmt.Sprintf("article%d@test", i)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := p.CheckAvailable(ctx, ids); !errors.Is(err, ErrUnsupported) || ctx.Err() != nil {
		t.Fatalf("later miss must cancel the sweep: %v", err)
	}
	if count.Load() > 128 {
		t.Fatal("sent more than 64 outstanding requests")
	}
}

func TestAvailabilityRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, response    string
		missing, provider bool
	}{
		{"missing", "430 private", true, false},
		{"number missing", "423 private", true, false},
		{"wrong id", "223 0 <other@test>", false, true},
		{"no id", "223 0", false, true},
		{"bad number", "223 ? <private@test>", false, true},
		{"unexpected status", "201 0 <private@test>", false, true},
		{"temporarily unavailable", "400 private", false, true},
		{"authentication required", "480 private", false, false},
		{"authentication rejected", "481 private", false, false},
		{"permission denied", "502 private", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := statProvider(t, false, func(string) string { return tc.response })
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			err := p.CheckAvailable(ctx, []string{"private@test"})
			wantReason := reasonArticleUnconfirmed
			if tc.missing {
				wantReason = reasonArticleMissing
			}
			if errors.Is(err, ErrProviderOther) != tc.provider || errors.Is(err, ErrProviderTimeout) {
				t.Errorf("STAT provider evidence = %v, want other %v", err, tc.provider)
			}
			if got := RejectionReason(err); got != wantReason {
				t.Fatalf("reason = %q, want %q", got, wantReason)
			}
			if err == nil || errors.Is(err, ErrUnsupported) != tc.missing || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "@") || ctx.Err() != nil {
				t.Fatalf("unexpected or unsanitized result: %v", err)
			}
		})
	}
}

func TestAvailabilityCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := statProvider(t, false, func(id string) string {
		if id == "cancel@test" {
			cancel()
		}
		return ""
	})
	if err := p.CheckAvailable(ctx, []string{"cancel@test", "stall@test"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	if err := p.CheckAvailable(ctx, []string{"timeout@test"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout: %v", err)
	}
}

func TestAvailabilityRejectsBeforeSending(t *testing.T) {
	p := statProvider(t, false, func(string) string {
		t.Error("invalid sweep reached provider")
		return "430 private"
	})
	for _, ids := range [][]string{nil, {"valid@test", "bad@test\r\n"}, make([]string, maxSegments+1)} {
		if err := p.CheckAvailable(t.Context(), ids); !errors.Is(err, ErrInvalidNZB) {
			t.Fatalf("invalid sweep: %v", err)
		}
	}
}
