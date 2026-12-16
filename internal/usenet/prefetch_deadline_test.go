package usenet

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"math/big"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/javi11/nntppool/v5"
)

func TestPrefetchDemandRetainsOwnDeadline(t *testing.T) {
	for _, expire := range []bool{false, true} {
		t.Run(fmt.Sprint(expire), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, body, release := pipePrefetchProvider(t)
				run, stopRun := context.WithCancel(t.Context())
				defer stopRun()
				start := time.Now()
				p.PrefetchContext(run, "ok@test")
				if got := awaitWarmEvent(t, body); got != "maintenance" {
					t.Fatalf("hint BODY used %s pool", got)
				}
				h := p.activePrefetch()
				if h == nil {
					t.Fatal("hint ended before playback arrived")
				}
				deadline, ok := h.ctx.Deadline()
				if !ok || deadline.Sub(start) != 3*time.Second {
					t.Fatalf("original speculative deadline: %s", deadline.Sub(start))
				}
				time.Sleep(time.Until(deadline) - 25*time.Millisecond)
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				done := make(chan error, 1)
				go func() {
					a, err := p.FetchPlayback(ctx, "ok@test")
					if err == nil && (string(a.Data) != "abcd" || a.Part != 2 || a.Begin != 4) {
						err = fmt.Errorf("incorrect decoded article")
					}
					done <- err
				}()
				synctest.Wait()
				p.mu.Lock()
				joined := p.hint == h && h.demand == 1
				p.mu.Unlock()
				if !joined {
					t.Fatal("mandatory read did not join the live hint")
				}
				if expire {
					time.Sleep(time.Until(deadline))
					if got := awaitWarmEvent(t, body); got != "playback" {
						t.Fatalf("mandatory retry used %s pool", got)
					}
					if h.ctx.Err() != context.DeadlineExceeded {
						t.Fatalf("hint did not reach its original deadline: %v", h.ctx.Err())
					}
				} else {
					close(release)
				}
				if err := awaitWarmEvent(t, done); err != nil {
					t.Fatal(err)
				}
				if ctx.Err() != nil {
					t.Fatalf("playback exceeded its own budget: %v", ctx.Err())
				}
				synctest.Wait()
				select {
				case lane := <-body:
					t.Fatalf("unexpected extra BODY on %s pool", lane)
				default:
				}
			})
		})
	}
}

// Use real TLS and nntppool over in-memory connections so the test clock can
// expire the normal speculative deadline without sleeping or dialing a socket.
func pipePrefetchProvider(t *testing.T) (*Provider, <-chan string, chan struct{}) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{"fixture.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	serverTLS := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	clientTLS := &tls.Config{ServerName: "fixture.test", RootCAs: roots}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	body, release := make(chan string, 4), make(chan struct{})
	newPool := func(lane string) *nntppool.Client {
		pool, err := nntppool.NewClient(ctx, []nntppool.Provider{{
			Name: lane, Connections: 1, SkipPing: true,
			Factory: func(context.Context) (net.Conn, error) {
				client, pipe := net.Pipe()
				server := tls.Server(pipe, serverTLS)
				go func() {
					defer func() { _ = server.Close() }()
					if _, err := fmt.Fprint(server, "200 ready\r\n"); err != nil {
						return
					}
					in := bufio.NewScanner(server)
					if !in.Scan() || in.Text() != "BODY <ok@test>" {
						return
					}
					if _, err := fmt.Fprint(server, "222 0 <ok@test>\r\n=ybegin part=2 total=2 line=128 size=8 name=fixture.mkv\r\n=ypart begin=5 end=8\r\n"); err != nil {
						return
					}
					body <- lane
					if lane == "maintenance" {
						select {
						case <-release:
						case <-ctx.Done():
							return
						}
					}
					_, _ = fmt.Fprint(server, "\x8b\x8c\x8d\x8e\r\n=yend size=4 pcrc32=ed82cd11\r\n.\r\n")
				}()
				return tls.Client(client, clientTLS), nil
			},
		}})
		if err != nil {
			t.Fatal(err)
		}
		return pool
	}
	p := &Provider{playback: newPool("playback"), maintenance: newPool("maintenance"),
		lifetime: ctx, stop: cancel, connections: 2, active: make(map[string]bool), changed: make(chan struct{})}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Error(err)
		}
	})
	return p, body, release
}
