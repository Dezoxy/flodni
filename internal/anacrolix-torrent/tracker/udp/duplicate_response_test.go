package udp

import (
	"context"
	"encoding/binary"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"
)

// dispatchingWriter stands in for the socket: on the first request written it dispatches several
// responses for that transaction, the way a tracker repeating itself would.
type dispatchingWriter struct {
	d         *Dispatcher
	repeats   int
	once      sync.Once
	dispatchd chan struct{}
}

func (w *dispatchingWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		defer close(w.dispatchd)
		// The request header is the connection id (8), the action (4), the transaction id (4).
		tid := TransactionId(binary.BigEndian.Uint32(p[12:16]))
		resp := make([]byte, 8)
		binary.BigEndian.PutUint32(resp[0:4], uint32(ActionConnect))
		binary.BigEndian.PutUint32(resp[4:8], uint32(tid))
		for i := 0; i < w.repeats; i++ {
			_ = w.d.Dispatch(resp, &net.UDPAddr{})
		}
	})
	return len(p), nil
}

// A tracker may answer a request more than once. Blocking the handler on the repeat would hold the
// dispatcher's read lock, and every other transaction behind it.
func TestDuplicateResponseDoesNotBlockDispatcher(t *testing.T) {
	// One P keeps the request goroutine from draining its channel while the dispatches run, which
	// is what makes a blocking handler hang here every time instead of only sometimes.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	d := &Dispatcher{}
	w := &dispatchingWriter{d: d, repeats: 5, dispatchd: make(chan struct{})}
	cl := &Client{Dispatcher: d, Writer: w}

	got := make(chan DispatchedResponse, 1)
	other := d.NewTransaction(func(dr DispatchedResponse) { got <- dr })
	// No deferred End: after a failure the blocked dispatch still holds the read lock it needs.

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reqDone := make(chan error, 1)
	go func() {
		_, _, err := cl.request(ctx, ActionConnect, nil)
		reqDone <- err
	}()

	select {
	case <-w.dispatchd:
	case <-time.After(2 * time.Second):
		t.Fatal("dispatching a repeated response blocked")
	}
	if err := <-reqDone; err != nil {
		t.Fatalf("request: %v", err)
	}

	resp := make([]byte, 8)
	binary.BigEndian.PutUint32(resp[4:8], uint32(other.Id()))
	done := make(chan error, 1)
	go func() { done <- d.Dispatch(resp, &net.UDPAddr{}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("dispatch to the other transaction: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("dispatch to an unrelated transaction blocked")
	}
	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("the unrelated transaction got no response")
	}
	other.End()
}
