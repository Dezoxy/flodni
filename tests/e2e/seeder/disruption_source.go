package main

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent"
)

// Build only the small frame and framing bytes. The deterministic pseudorandom
// middle is the payload of a Void, so no 256 MiB in-memory copy is necessary.
func mixedPrefix() (prefix []byte, clusterPos byte) {
	info := subtitleElement("1549a966", subtitleText("4d80", "Flodni E2E"), subtitleText("5741", "Flodni E2E"))
	track := subtitleElement("ae", subtitleUint("d7", 1), subtitleUint("73c5", 1), subtitleUint("83", 1), subtitleText("86", "V_MJPEG"), subtitleElement("e0", subtitleUint("b0", 16), subtitleUint("ba", 16)))
	tracks := subtitleElement("1654ae6b", track)
	return append(info, tracks...), byte(len(info) + len(tracks))
}

func mixedHeader() []byte {
	ebml := subtitleElement("1a45dfa3", subtitleUint("4286", 1), subtitleUint("42f7", 1), subtitleUint("42f2", 4), subtitleUint("42f3", 8), subtitleText("4282", "matroska"), subtitleUint("4287", 4), subtitleUint("4285", 2))
	header := append(ebml, 0x18, 0x53, 0x80, 0x67)
	// Segment size uses a five-byte VINT. The Void size fits in four.
	header = append(header, subtitleVINT(capacitySize-len(header)-5)...)
	prefix, _ := mixedPrefix()
	header = append(header, prefix...)
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewGray(image.Rect(0, 0, 16, 16)), nil); err != nil {
		panic(err)
	}
	block := subtitleElement("a3", []byte{0x81, 0, 0, 0x80}, frame.Bytes())
	header = append(header, subtitleElement("1f43b675", subtitleUint("e7", 0), block)...)
	header = append(header, 0xec)
	return append(header, subtitleVINT(capacitySize-capacityChunk-len(header)-4)...)
}

func mixedTail() []byte {
	_, clusterPos := mixedPrefix()
	position := subtitleElement("b7", subtitleUint("f7", 1), subtitleUint("f1", clusterPos))
	cues := subtitleElement("1c53bb6b", subtitleElement("bb", subtitleUint("b3", 0), position))
	// The trailing Void has a one-byte ID and a three-byte size.
	return append(cues, subtitleElement("ec", make([]byte, capacityChunk-len(cues)-4))...)
}

func overlayMixed(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if _, err = f.WriteAt(mixedHeader(), 0); err == nil {
		_, err = f.WriteAt(mixedTail(), capacitySize-capacityChunk)
	}
	return errors.Join(err, f.Close())
}

type mixedSource struct {
	cut      bool
	restored atomic.Bool
	pieces   atomic.Uint32 // Both pieces overlap the unaligned final 128 KiB.
}

func (g *capacityGate) serveMixed(cl *torrent.Client, d *torrent.Torrent, spec *torrent.TorrentSpec) error {
	if err := writeAtomic(filepath.Join(g.out, "source.ready"), "1"); err != nil {
		return err
	}
	if g.mixed.cut {
		if err := waitForFile(g.ctx, filepath.Join(g.out, "viewer.seek")); err != nil {
			return err
		}
		var err error
		d, err = g.cutAndRestore(cl, d, spec)
		if err != nil {
			return err
		}
	}
	// A successful storage read alone doesn't prove delivery. Require the
	// viewer's digest acknowledgment and upload stats on the current handle.
	if err := waitForFile(g.ctx, filepath.Join(g.out, "viewer.received")); err != nil {
		return err
	}
	stats := d.Stats()
	if g.mixed.pieces.Load() != 3 || stats.BytesWrittenData.Int64() < capacityChunk {
		return errors.New("missing D tail delivery evidence")
	}
	if err := writeAtomic(filepath.Join(g.out, "source.served"), "1"); err != nil {
		return err
	}
	<-g.ctx.Done()
	return context.Cause(g.ctx)
}

func (g *capacityGate) cutAndRestore(cl *torrent.Client, old *torrent.Torrent, spec *torrent.TorrentSpec) (*torrent.Torrent, error) {
	stats := old.Stats()
	if stats.ActivePeers == 0 || stats.BytesWrittenData.Int64() == 0 || g.mixed.pieces.Load() != 0 {
		return nil, errors.New("missing active D peer or tail already served")
	}
	old.Drop()
	if _, ok := cl.Torrent(spec.InfoHash); ok {
		return nil, errors.New("D still registered")
	}
	// Drop closes peer sockets asynchronously. Require the old connection
	// to leave D's peer set before starting the measured outage.
	ctx, cancel := context.WithTimeout(g.ctx, 3*time.Second)
	defer cancel()
	for len(old.PeerConns()) != 0 {
		select {
		case <-ctx.Done():
			return nil, errors.New("D peer withdrawal timeout")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err := g.hold(); err != nil {
		return nil, err
	}
	// The same file store retains the verified piece completions. A second
	// VerifyData would itself read the target pieces and spoil the evidence.
	g.mixed.restored.Store(true)
	restored, fresh, err := cl.AddTorrentSpec(spec)
	if err != nil {
		return nil, err
	}
	if !fresh || restored == old || restored.BytesCompleted() != capacitySize || !restored.Seeding() {
		return nil, errors.New("D seed restoration failed")
	}
	if err := writeAtomic(filepath.Join(g.out, "source.resumed"), "1"); err != nil {
		return nil, err
	}
	return restored, nil
}
