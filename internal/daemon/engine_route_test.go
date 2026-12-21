package daemon

import (
	"context"
	"io"
	"syscall"
	"testing"

	"flodni/internal/gostorm/native"
)

func checkEngineRoute(t *testing.T, wantDemand, wantVerified, wantUnknown, wantAhead uint64) func() {
	t.Helper()
	d, v, u, a := engineRouteTotals()
	return func() {
		t.Helper()
		dd, vv, uu, aa := engineRouteTotals()
		if dd-d != wantDemand || vv-v != wantVerified || uu-u != wantUnknown || aa-a != wantAhead {
			t.Errorf("demand/verified/unobserved/read-ahead = %d/%d/%d/%d, want %d/%d/%d/%d",
				dd-d, vv-v, uu-u, aa-a, wantDemand, wantVerified, wantUnknown, wantAhead)
		}
	}
}

func TestEngineRoutePartialDemand(t *testing.T) {
	fe := useEngineReadPath(t)
	src := subtitleFileKey{testHash, 3, 100}
	previous := demandFilePieces
	t.Cleanup(func() { demandFilePieces = previous })
	observed := false
	demandFilePieces = func(hash string, id int, from, limit int64, maxPieces int) *native.FilePieceMap {
		if hash != src.hash || id != src.fileID || from != 7 || limit != 23 || maxPieces <= 0 || maxPieces > 1024 {
			t.Fatal("wrong piece snapshot request")
		}
		observed = true
		return &native.FilePieceMap{PieceLen: 4, FileOffset: 3, First: 2, Complete: []bool{true, false, true, false, true}}
	}
	fe.blockFn = func(int, int64, []byte) (int, error) {
		if !observed {
			t.Error("demand started before piece snapshot")
		}
		observed = false
		return 9, io.ErrUnexpectedEOF
	}
	// The returned prefix overlaps complete pieces by two and three bytes.
	for _, tail := range []bool{false, true} {
		check := checkEngineRoute(t, 9, 5, 0, 0)
		var n int
		var err error
		if tail {
			n, err = fetchTailDemand(t.Context(), src, 7, make([]byte, 16))
		} else {
			n, err = fetchDemand(t.Context(), demandDirect, 0, src, 7, make([]byte, 16))
		}
		if n != 9 || err != io.ErrUnexpectedEOF {
			t.Fatalf("changed partial read: %d, %v", n, err)
		}
		check()
	}
}

func TestEngineRouteProgressive(t *testing.T) {
	fe := useEngineReadPath(t)
	h := engineHandle("/test/route.mkv", 100*mb)
	const off, size = 50 * mb, 256 << 10
	fe.aheadFn = func(_ int, off int64, buf, dest []byte, fill func(int, bool, error)) (int, error) {
		fillPattern(buf[:size+300], off)
		copy(dest, buf)
		progress := checkEngineRoute(t, 0, 0, 0, 100)
		fill(size+100, false, nil)
		progress()
		fill(size+100, false, nil)
		fill(size+300, true, io.ErrUnexpectedEOF)
		return len(dest), nil
	}
	check := checkEngineRoute(t, size, 0, size, 300)
	readBytes(t, h, size, off)
	readBytes(t, h, size, off) // a RAM hit
	check()
}

func TestEngineRouteColdDemand(t *testing.T) {
	node, _ := useColdScan(t, true, 1)
	h := openColdScan(t, node)
	check := checkEngineRoute(t, 4096, 0, 4096, 0)
	readColdScan(t, h, 0, 4096)
	check()
}

func TestEngineRouteCancelledHead(t *testing.T) {
	fe := useEngineReadPath(t)
	h := engineHandle("/test/route-cancel.mkv", 100*mb)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fe.aheadFn = func(_ int, _ int64, _, dst []byte, fill func(int, bool, error)) (int, error) {
		cancel()
		fill(len(dst)/2, true, context.Canceled)
		return 0, context.Canceled
	}
	check := checkEngineRoute(t, 0, 0, 0, 0)
	if res, errno := h.Read(ctx, make([]byte, 256<<10), 50*mb); res != nil || errno != syscall.EINTR {
		t.Fatalf("cancelled read = %v, %v", res, errno)
	}
	if len(fe.aheadCalls()) != 1 {
		t.Fatal("expected one cancelled FetchAhead")
	}
	check()
}

func TestEngineRouteReadAhead(t *testing.T) {
	fe := useEngineReadPath(t)
	h := engineHandle("/test/route-pump.mkv", gb)
	check := checkEngineRoute(t, 0, 0, 0, 123+456)
	rd := &fakeReader{readFn: func(int, []byte, int64) (int, error) { return 123, io.ErrUnexpectedEOF }}
	h.nativePumpChunk(rd, 100*mb, 4*mb, 100*mb)
	r, ok := h.reserveChunk(104*mb, 4*mb, true)
	if !ok {
		t.Fatal("failed to reserve speculative chunk")
	}
	defer r.release()
	fe.blockFn = func(int, int64, []byte) (int, error) { return 456, nil }
	if r.fetch(t.Context(), func() bool { return true }) {
		t.Fatal("published short read")
	}
	check()
}
