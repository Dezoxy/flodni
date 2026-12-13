package torr

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	sets "flodni/internal/gostorm/settings"
	"flodni/internal/gostorm/torr/state"
	"flodni/internal/gostorm/torr/storage/torrstor"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

func TestStreamVerifiedDemandIsInternalAndPerRequest(t *testing.T) {
	old := sets.BTsets
	t.Cleanup(func() { sets.BTsets = old })
	sets.BTsets = &sets.BTSets{ResponsiveMode: true, TorrentDisconnectTimeout: 15}
	if !torrstor.IsResponsive() {
		t.Fatal("test requires responsive mode")
	}

	const name = "fixture.mkv"
	const pieceSize = 16 << 10
	data := []byte("verified range from the test torrent")
	storage := torrstor.NewStorage(4 * pieceSize)
	defer storage.Close()
	cfg := torrent.NewDefaultClientConfig()
	cfg.DefaultStorage = storage
	cfg.ListenPort = 0
	cfg.DisableTrackers, cfg.NoDHT, cfg.NoDefaultPortForwarding, cfg.DisableUTP = true, true, true, true
	client, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	digest := sha1.Sum(data)
	info, err := bencode.Marshal(metainfo.Info{Name: name, Length: int64(len(data)), Pieces: digest[:], PieceLength: pieceSize, Private: ptr(true)})
	if err != nil {
		t.Fatal(err)
	}
	live, err := client.AddTorrent(&metainfo.MetaInfo{InfoBytes: info})
	if err != nil {
		t.Fatal(err)
	}
	cache := storage.GetCache(live.InfoHash())
	if cache == nil {
		t.Fatal("no RAM cache")
	}
	cache.SetTorrent(live)
	if n, err := live.Piece(0).Storage().WriteAt(data, 0); n != len(data) || err != nil {
		t.Fatalf("seed RAM piece: n=%d err=%v", n, err)
	}
	live.VerifyData()
	deadline := time.Now().Add(2 * time.Second)
	for !live.PieceState(0).Complete {
		if time.Now().After(deadline) {
			t.Fatal("RAM piece was not verified")
		}
		time.Sleep(time.Millisecond)
	}
	tr := &Torrent{Torrent: live, Stat: state.TorrentWorking, cache: cache}
	// This separate wrapper sees the same live reader but has no matching
	// RAM proof. Ordinary requests must still be able to read it.
	emptyCache := torrstor.NewCache(4*pieceSize, nil)
	emptyCache.Init(live.Info(), live.InfoHash())
	defer emptyCache.Close()
	noProof := &Torrent{Torrent: live, Stat: state.TorrentWorking, cache: emptyCache}

	for _, tc := range []struct {
		name        string
		demand      bool
		marked      bool
		header      bool
		noProof     bool
		wantTimeout string
	}{
		{name: "ordinary demand", demand: true, wantTimeout: "15"},
		{name: "marked demand", demand: true, marked: true, wantTimeout: "30"},
		{name: "ordinary demand without RAM proof", demand: true, noProof: true, wantTimeout: "15"},
		{name: "marked demand without RAM proof", demand: true, marked: true, noProof: true, wantTimeout: "30"},
		{name: "HTTP header cannot enable verification", header: true, wantTimeout: "15"},
		{name: "header alone on demand has no effect", demand: true, header: true, wantTimeout: "15"},
		{name: "context marker outside demand has no effect", marked: true, wantTimeout: "15"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if tc.marked {
				ctx = WithVerifiedDemand(ctx)
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/stream", nil)
			req.Header.Set("Range", "bytes=3-9")
			if tc.header {
				req.Header.Set("X-Verified-Demand", "true")
			}
			rec := httptest.NewRecorder()
			target := tr
			if tc.noProof {
				target = noProof
			}
			var err error
			if tc.demand {
				err = target.StreamDemand(1, int64(len(data)), req, rec)
			} else {
				err = target.Stream(1, req, rec)
			}
			want := data[3:10]
			if tc.noProof && tc.marked {
				want = nil
			}
			if err != nil || rec.Code != http.StatusPartialContent || !bytes.Equal(rec.Body.Bytes(), want) {
				t.Fatalf("read got HTTP %d, %q, %v", rec.Code, rec.Body.Bytes(), err)
			}
			if got := rec.Header().Get("X-Stream-Timeout"); got != tc.wantTimeout {
				t.Errorf("stream timeout = %q, want %q", got, tc.wantTimeout)
			}
			if !torrstor.IsResponsive() || sets.Snapshot().TorrentDisconnectTimeout != 15 {
				t.Error("stream changed global settings")
			}
		})
	}

	t.Run("canceled before setup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/stream", nil)
		req.Header.Set("Range", "bytes=3-9")
		rec := httptest.NewRecorder()
		if err := tr.StreamDemand(1, int64(len(data)), req, rec); !errors.Is(err, context.Canceled) || len(rec.Header()) != 0 || rec.Body.Len() != 0 {
			t.Fatalf("canceled demand returned %v with headers %v and body %q", err, rec.Header(), rec.Body.String())
		}
	})
	t.Run("canceled during lookup", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/stream", nil)
		req.Header.Set("Range", "bytes=3-9")
		rec := httptest.NewRecorder()
		result := make(chan error, 1)
		before := atomic.LoadInt32(&activeStreams)
		tr.muTorrent.Lock() // Hold the metadata lookup until the demand has begun.
		go func() { result <- tr.StreamDemand(1, int64(len(data)), req, rec) }()
		for atomic.LoadInt32(&activeStreams) == before && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
		began := atomic.LoadInt32(&activeStreams) > before
		cancel()
		tr.muTorrent.Unlock()
		if err := <-result; !began || !errors.Is(err, context.Canceled) || len(rec.Header()) != 0 || rec.Body.Len() != 0 {
			t.Fatalf("demand began=%t, returned %v with headers %v and body %q", began, err, rec.Header(), rec.Body.String())
		}
	})
}

func TestDemandReaderSkipsTheEngineAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, verified := range []bool{false, true} {
		// There is no engine reader to call after the request ended.
		reader := &ctxReader{ctx: ctx, demand: true, verified: verified}
		if n, err := reader.Read(make([]byte, 1)); n != 0 || !errors.Is(err, context.Canceled) {
			t.Fatalf("verified=%t: canceled demand got n=%d err=%v", verified, n, err)
		}
	}
}
