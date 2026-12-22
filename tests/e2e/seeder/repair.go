package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// Corrupt only the outgoing block containing byte zero, after local verification.
// Every retry from this peer stays bad. Only the second peer can repair it.
type repairStorage struct {
	storage.ClientImpl
	armed atomic.Bool
}

func (s *repairStorage) OpenTorrent(info *metainfo.Info, hash metainfo.Hash) (storage.TorrentImpl, error) {
	tr, err := s.ClientImpl.OpenTorrent(info, hash)
	if err != nil {
		return tr, err
	}
	piece := tr.Piece
	tr.Piece = func(p metainfo.Piece) storage.PieceImpl {
		if p.Index() == 0 {
			return repairPiece{piece(p), &s.armed}
		}
		return piece(p)
	}
	return tr, nil
}

type repairPiece struct {
	storage.PieceImpl
	armed *atomic.Bool
}

func (p repairPiece) ReadAt(buf []byte, off int64) (int, error) {
	n, err := p.PieceImpl.ReadAt(buf, off)
	if n > 0 && off == 0 && p.armed.Load() {
		buf[0] ^= 1
	}
	return n, err
}

// Only Core and the second seeder announce. The latter starts after Core
// rejects piece zero. Give it Core's announced listen port so it can dial
// immediately, without shortening the private tracker reannounce interval.
func repairTracker(core, bad net.IP, port int, hash metainfo.Hash) http.Handler {
	known := map[string]bool{hash.HexString(): true}
	first := announceHandler(bad, port, known)
	empty := announceHandler(bad, port, map[string]bool{})
	var listen atomic.Int32
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		q := r.URL.Query()
		if err != nil || q.Get("info_hash") != string(hash[:]) || r.URL.Path != "/announce" {
			empty.ServeHTTP(w, r)
			return
		}
		if core.Equal(net.ParseIP(host)) {
			n, err := strconv.ParseUint(q.Get("port"), 10, 16)
			if err != nil || n == 0 {
				empty.ServeHTTP(w, r)
				return
			}
			listen.Store(int32(n))
			first.ServeHTTP(w, r)
			return
		}
		if n := listen.Load(); n != 0 {
			announceHandler(core.To4(), int(n), known).ServeHTTP(w, r)
			return
		}
		empty.ServeHTTP(w, r)
	})
}

func repairReferences(out, path string, hash metainfo.Hash) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, 4<<20)
	if _, err := io.ReadFull(f, head); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, "original"), head, 0o600); err != nil {
		return err
	}
	// The separate same-size disk observation changes a different byte.
	head[4096] ^= 1
	if err := os.WriteFile(filepath.Join(out, "modified"), head, 0o600); err != nil {
		return err
	}
	return writeAtomic(filepath.Join(out, "hash"), hash.HexString())
}

// A restart must use the already filed torrent. Announce only a verified
// copy of that fixture and never call Core's filing API from this source.
func reseedTracker(out string, ip net.IP, port int, hash metainfo.Hash) (http.Handler, error) {
	raw, err := os.ReadFile(filepath.Join(out, "hash"))
	if err != nil || string(raw) != hash.HexString() {
		return nil, errors.New("recovery fixture changed")
	}
	return announceHandler(ip, port, map[string]bool{hash.HexString(): true}), nil
}

func runRepairSource(out, flodni string, peerPort, trackerPort int, mode string) error {
	sig, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithTimeout(sig, 4*time.Minute)
	defer cancel()
	dir, err := os.MkdirTemp("", "repair-data")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }() // private scratch fixture
	path := filepath.Join(dir, capacityRelease("R")+".mkv")
	if err := writeRandom(path, 93, 32<<20+12345, nil); err != nil {
		return err
	}
	mi, err := buildMetaInfo(path)
	if err != nil {
		return err
	}
	spec, err := torrent.TorrentSpecFromMetaInfoErr(mi)
	if err != nil {
		return err
	}
	spec.Trackers = nil // neither seeder may meet Core until verified
	base := storage.NewFileWithCompletion(dir, storage.NewMapPieceCompletion())
	defer func() { _ = base.Close() }()
	s := &repairStorage{ClientImpl: base}
	spec.Storage = s
	cl, err := newClient(dir, peerPort)
	if err != nil {
		return err
	}
	defer cl.Close()
	tt, _, err := cl.AddTorrentSpec(spec)
	if err != nil {
		return err
	}
	tt.VerifyData()
	if err := waitComplete(ctx, tt, time.Minute); err != nil {
		return err
	}
	if mode == "repair-bad" {
		ip, err := ownIPv4()
		if err != nil {
			return err
		}
		core, err := net.ResolveIPAddr("ip4", flodni)
		if err != nil {
			return err
		}
		s.armed.Store(true)
		stopTracker := startTracker(trackerPort, repairTracker(core.IP, ip, peerPort, mi.HashInfoBytes()))
		defer stopTracker()
		for _, u := range []string{":8090/echo", ":9080/api/live"} {
			if err := waitHTTP(ctx, "http://"+flodni+u, time.Minute); err != nil {
				return err
			}
		}
		if err := repairReferences(out, path, mi.HashInfoBytes()); err != nil {
			return err
		}
		if err := fileCapacityMovie(ctx, out, flodni, "R", mi); err != nil {
			return err
		}
	} else {
		if mode == "repair-reseed" {
			ip, err := ownIPv4()
			if err != nil {
				return err
			}
			tracker, err := reseedTracker(out, ip, peerPort, mi.HashInfoBytes())
			if err != nil {
				return err
			}
			stopTracker := startTracker(trackerPort, tracker)
			defer stopTracker()
			out = os.TempDir() // fresh container-local upload evidence
		} else {
			tt.AddTrackers(mi.UpvertedAnnounceList())
		}
		for {
			stats := cl.ConnStats()
			if stats.BytesWrittenData.Int64() >= pieceSize {
				if err := writeAtomic(filepath.Join(out, "good.sent"), "1"); err != nil {
					return err
				}
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	<-ctx.Done()
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil
	}
	return ctx.Err()
}
