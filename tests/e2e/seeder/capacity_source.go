package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

const (
	capacitySeek = 160 << 20
	capacitySize = 256<<20 + 12345
	capacitySeed = 61
)

// Only D uses this storage. The seeder verifies all four fixtures before
// arming it. Peer requests read storage outside the client's lock.
type capacityStorage struct {
	storage.ClientImpl
	gate *capacityGate
}

func (s capacityStorage) OpenTorrent(info *metainfo.Info, hash metainfo.Hash) (storage.TorrentImpl, error) {
	t, err := s.ClientImpl.OpenTorrent(info, hash)
	if err != nil {
		return t, err
	}
	piece := t.Piece
	t.Piece = func(p metainfo.Piece) storage.PieceImpl {
		target := int64(p.Index()) == capacitySeek/info.PieceLength
		if s.gate.mixed != nil {
			target = p.Offset()+p.Length() > capacitySize-capacityChunk
		}
		return capacityPiece{piece(p), s.gate, target, p.Offset()}
	}
	return t, nil
}

type capacityPiece struct {
	storage.PieceImpl
	gate   *capacityGate
	target bool
	start  int64
}

func (p capacityPiece) ReadAt(buf []byte, off int64) (int, error) {
	if !p.gate.armed.Load() {
		return p.PieceImpl.ReadAt(buf, off)
	}
	if err := p.gate.wait(p.target); err != nil {
		return 0, err
	}
	n, err := p.PieceImpl.ReadAt(buf, off)
	if p.gate.mixed != nil && p.target && n == len(buf) && p.start+off+int64(n) > capacitySize-capacityChunk && (err == nil || errors.Is(err, io.EOF)) {
		if p.start < capacitySize-capacityChunk {
			p.gate.mixed.pieces.Or(1)
		} else {
			p.gate.mixed.pieces.Or(2)
		}
	}
	return n, err
}

type capacityGate struct {
	mixed            *mixedSource
	ctx              context.Context
	cancel           context.CancelCauseFunc
	out              string
	armed, triggered atomic.Bool
	released         chan struct{}
}

func newCapacityGate(ctx context.Context, out string) *capacityGate {
	ctx, cancel := context.WithCancelCause(ctx)
	return &capacityGate{ctx: ctx, cancel: cancel, out: out, released: make(chan struct{})}
}

// The first request for any block of the seek piece owns the handshake.
// Once triggered, all new D reads wait for release or fail with the source.
func (g *capacityGate) wait(target bool) error {
	if g.mixed != nil && g.mixed.cut {
		if target && !g.mixed.restored.Load() {
			g.cancel(errors.New("D target requested before restoration"))
			return context.Cause(g.ctx)
		}
		return context.Cause(g.ctx)
	}
	if target && g.triggered.CompareAndSwap(false, true) {
		if err := g.hold(); err != nil {
			g.cancel(err)
			return err
		}
		close(g.released)
		if err := writeAtomic(filepath.Join(g.out, "source.resumed"), "1"); err != nil {
			g.cancel(err)
			return err
		}
	}
	if g.triggered.Load() {
		select {
		case <-g.ctx.Done():
			return context.Cause(g.ctx)
		case <-g.released:
		}
	}
	return nil
}

func (g *capacityGate) hold() error {
	ctx, cancel := context.WithTimeout(g.ctx, 12*time.Second)
	defer cancel()
	if _, err := os.Stat(filepath.Join(g.out, "viewer.seek")); err != nil {
		return fmt.Errorf("seek piece requested before viewer seek: %w", err)
	}
	release := filepath.Join(g.out, "viewer.release")
	if _, err := os.Stat(release); !errors.Is(err, os.ErrNotExist) {
		return errors.New("expected no release marker before hold")
	}
	if err := writeAtomic(filepath.Join(g.out, "source.held"), "1"); err != nil {
		return err
	}
	// Keep the baseline handshake short compared with the outage.
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for viewer release: %w", context.Cause(ctx))
		case <-tick.C:
			if _, err := os.Stat(release); err == nil {
				return context.Cause(ctx)
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
}

type capacitySourcePlan struct {
	mode           string
	files, viewers int
	lifetime       time.Duration
}

func capacitySourceConfig() (capacitySourcePlan, error) {
	cfg := capacitySourcePlan{mode: os.Getenv("CAPACITY_CASE"), files: 4, viewers: 4, lifetime: 3 * time.Minute}
	allowSoak := false
	if cfg.mode == "matrix" {
		viewers, layout, mbps, err := matrixConfig()
		if err != nil {
			return capacitySourcePlan{}, err
		}
		cfg.viewers, cfg.files = viewers, viewers
		if layout == "shared" {
			cfg.files = 1
		}
		allowSoak = viewers == 4 && layout == "separate" && mbps == 25
	}
	if flag, set := os.LookupEnv("CAPACITY_SOAK"); set {
		if flag != "1" || !allowSoak {
			return capacitySourcePlan{}, errors.New("invalid CAPACITY_SOAK workload or flag")
		}
		cfg.lifetime = 6*time.Hour + 30*time.Minute
	}
	return cfg, nil
}

func runCapacitySource(out, flodni string, peerPort, trackerPort int) error {
	cfg, err := capacitySourceConfig()
	if err != nil {
		return err
	}
	sig, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithTimeout(sig, cfg.lifetime)
	defer cancel()

	dataDir, err := os.MkdirTemp("", "capacity-data")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dataDir) }() // private scratch fixtures
	ip, err := ownIPv4()
	if err != nil {
		return err
	}
	stopTracker := startTracker(trackerPort, announceHandler(ip, peerPort, nil))
	defer stopTracker()
	base := storage.NewFileWithCompletion(dataDir, storage.NewMapPieceCompletion())
	defer func() { _ = base.Close() }()
	cl, err := newClient(dataDir, peerPort)
	if err != nil {
		return err
	}
	defer cl.Close()
	g := newCapacityGate(ctx, out)
	defer g.cancel(nil) // unblock storage before closing the client on every exit

	matrix := cfg.mode == "matrix"
	var d *torrent.Torrent
	var dSpec *torrent.TorrentSpec
	if mixedCase(cfg.mode) {
		g.mixed = &mixedSource{cut: cfg.mode == "mixed-cut"}
	}
	titles := make([]*metainfo.MetaInfo, cfg.files)
	for i := range titles {
		letter := matrixLabel(i, cfg.viewers)
		path := filepath.Join(dataDir, capacityRelease(letter)+".mkv")
		if err := writeRandom(path, byte(capacitySeed+i), matrixFileSize(cfg.viewers), nil); err != nil {
			return err
		}
		if letter == "D" && g.mixed != nil {
			if err := overlayMixed(path); err != nil {
				return err
			}
		}
		mi, err := buildMetaInfo(path)
		if err != nil {
			return err
		}
		titles[i] = mi
		spec, err := torrent.TorrentSpecFromMetaInfoErr(mi)
		if err != nil {
			return err
		}
		if !matrix && letter == "D" {
			spec.Storage = capacityStorage{base, g}
		}
		tt, _, err := cl.AddTorrentSpec(spec)
		if err != nil {
			return err
		}
		if letter == "D" && g.mixed != nil {
			d, dSpec = tt, spec
		}
		select {
		case <-tt.GotInfo():
		case <-ctx.Done():
			return ctx.Err()
		}
		tt.VerifyData()
		if err := waitComplete(ctx, tt, 2*time.Minute); err != nil {
			return err
		}
	}

	g.armed.Store(!matrix)
	for _, u := range []string{":8090/echo", ":9080/api/live"} {
		if err := waitHTTP(g.ctx, "http://"+flodni+u, 2*time.Minute); err != nil {
			return err
		}
	}
	for i, mi := range titles {
		letter := matrixLabel(i, cfg.viewers)
		if err := fileCapacityMovie(g.ctx, out, flodni, letter, mi); err != nil {
			return err
		}
	}
	if g.mixed != nil {
		err = g.serveMixed(cl, d, dSpec)
	} else {
		err = serveCapacitySource(g.ctx, out, matrix, cl.ConnStats)
	}
	if errors.Is(err, context.Canceled) && sig.Err() != nil {
		return nil
	}
	return err
}

func serveCapacitySource(ctx context.Context, out string, matrix bool, stats func() torrent.ConnStats) error {
	counter := filepath.Join(out, "source.bytes")
	last := int64(-1)
	sample := func() error {
		// Client-wide piece payload includes repeats and buffered writes.
		snapshot := stats()
		n := snapshot.BytesWrittenData.Int64()
		if n < 0 || n < last {
			return errors.New("invalid source payload count")
		}
		if n == last {
			return nil
		}
		last = n
		return writeAtomic(counter, strconv.FormatInt(n, 10))
	}
	if matrix {
		if err := sample(); err != nil {
			return err
		}
	}
	if err := writeAtomic(filepath.Join(out, "source.ready"), "1"); err != nil {
		return err
	}
	if !matrix {
		<-ctx.Done()
		return context.Cause(ctx)
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-tick.C:
			if err := sample(); err != nil {
				return err
			}
		}
	}
}

func capacityRelease(letter string) string {
	return "Flodni.E2E.Capacity." + letter + ".2026.1080p.WEB-DL"
}

func fileCapacityMovie(ctx context.Context, out, flodni, letter string, mi *metainfo.MetaInfo) error {
	var file bytes.Buffer
	if err := mi.Write(&file); err != nil {
		return err
	}
	hash := mi.HashInfoBytes().HexString()
	path, err := addAccepted(ctx, flodni, map[string]any{
		"type": "movie", "hash": hash, "torrent_file": file.Bytes(),
		"title": "Flodni E2E Capacity " + letter, "year": 2026,
		"release_title": capacityRelease(letter), "metadata_wait": 60,
	})
	if err != nil {
		return err
	}
	want := "movies/Flodni_E2E_Capacity_" + letter + "_2026_1080p_" + hash[len(hash)-8:] + ".mkv"
	if path != want {
		return fmt.Errorf("unexpected virtual path for fixture %s", letter)
	}
	return writeAtomic(filepath.Join(out, strings.ToLower(letter)+".path"), "/mnt/flodni-virtual/"+want)
}
