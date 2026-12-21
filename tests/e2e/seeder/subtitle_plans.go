package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

const subtitleReleaseName = "Flodni.E2E.Subtitle.Plans.2026.1080p.WEB-DL"
const subtitlePrefixBytes = 128 << 10

func runSubtitlePlans(out, flodni string, peerPort, trackerPort int) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	dataDir, err := os.MkdirTemp("", "seeder-subtitle")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dataDir) }()

	raw := subtitleMKV()
	const original = "\x83\x81\x11\x86\x8bS_TEXT/UTF8"
	const hidden = "\x83\x81\x21\x86\x8bM_F\x00\x00\x00\x00\x00\x00\x00\x00"
	if len(raw) != subtitleFixtureSize || len(original) != len(hidden) || bytes.Count(raw, []byte(original)) != 1 {
		return fmt.Errorf("invalid subtitle fixture layout")
	}
	projected := bytes.Replace(raw, []byte(original), []byte(hidden), 1)
	path := filepath.Join(dataDir, subtitleReleaseName+".mkv")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		return err
	}
	mi, err := buildMetaInfo(path)
	if err != nil {
		return err
	}
	hash := mi.HashInfoBytes().HexString()
	ip, err := ownIPv4()
	if err != nil {
		return err
	}
	stopTracker := startTracker(trackerPort, announceHandler(ip, peerPort, nil))
	defer stopTracker()
	client, err := newClient(dataDir, peerPort)
	if err != nil {
		return err
	}
	defer client.Close()
	tr, err := client.AddTorrent(mi)
	if err != nil {
		return err
	}
	select {
	case <-tr.GotInfo():
	case <-ctx.Done():
		return ctx.Err()
	}
	tr.VerifyData()
	if err := waitComplete(ctx, tr, 30*time.Second); err != nil {
		return err
	}

	// A restart re-seeds the same identity without re-adding the library file
	// or warming its windows. run.sh removes seed_ready before restarting.
	fuseFile := filepath.Join(out, "fuse_path")
	if _, err := os.Stat(fuseFile); os.IsNotExist(err) {
		if err := waitHTTP(ctx, "http://"+flodni+":9080/api/live", 60*time.Second); err != nil {
			return err
		}
		var torrentFile bytes.Buffer
		if err := mi.Write(&torrentFile); err != nil {
			return err
		}
		fusePath, err := addAccepted(ctx, flodni, map[string]any{
			"type": "movie", "hash": hash, "torrent_file": torrentFile.Bytes(),
			"title": "Flodni E2E Subtitle Plans", "year": 2026,
			"release_title": subtitleReleaseName, "metadata_wait": 60,
		})
		if err != nil {
			return err
		}
		for name, value := range map[string]string{
			"raw.sha256":              fmt.Sprintf("%x", sha256.Sum256(raw)),
			"projected.sha256":        fmt.Sprintf("%x", sha256.Sum256(projected)),
			"projected-prefix.sha256": fmt.Sprintf("%x", sha256.Sum256(projected[:subtitlePrefixBytes])),
		} {
			if err := writeAtomic(filepath.Join(out, name), value); err != nil {
				return err
			}
		}
		if err := writeAtomic(fuseFile, fusePath); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(out, "seed_ready"), hash); err != nil {
		return err
	}
	log.Printf("subtitle fixture ready: %d bytes verified", tr.Length())
	<-ctx.Done()
	return nil
}

const subtitleFixtureSize = 24<<20 + 12345

func subtitleVINT(n int) []byte {
	for width := 1; width <= 5; width++ {
		if n < (1<<(width*7))-1 {
			b := make([]byte, width)
			v := n | (1 << (width * 7))
			for i := width - 1; i >= 0; i-- {
				b[i] = byte(v)
				v >>= 8
			}
			return b
		}
	}
	panic("excess fixture size")
}

func subtitleElement(id string, parts ...[]byte) []byte {
	b, err := hex.DecodeString(id)
	if err != nil {
		panic(err)
	}
	payload := bytes.Join(parts, nil)
	b = append(b, subtitleVINT(len(payload))...)
	return append(b, payload...)
}

func subtitleUint(id string, v byte) []byte { return subtitleElement(id, []byte{v}) }
func subtitleText(id, v string) []byte      { return subtitleElement(id, []byte(v)) }

// subtitleMKV has a real video and UTF-8 subtitle in the first piece, an
// unchanged video frame in the final piece, and a Void between the Clusters.
// Its size clears Flodni's stub floor and keeps the warmup windows disjoint.
func subtitleMKV() []byte {
	header := subtitleElement("1a45dfa3", subtitleUint("4286", 1), subtitleUint("42f7", 1), subtitleUint("42f2", 4), subtitleUint("42f3", 8),
		subtitleText("4282", "matroska"), subtitleUint("4287", 4), subtitleUint("4285", 2))
	info := subtitleElement("1549a966", subtitleElement("2ad7b1", []byte{0x0f, 0x42, 0x40}), subtitleText("4d80", "Flodni E2E"), subtitleText("5741", "Flodni E2E"))
	video := subtitleElement("ae", subtitleUint("d7", 1), subtitleUint("73c5", 1), subtitleUint("83", 1), subtitleText("86", "V_MJPEG"),
		subtitleElement("23e383", []byte{0x3b, 0x9a, 0xca, 0x00}), subtitleElement("e0", subtitleUint("b0", 16), subtitleUint("ba", 16)))
	sub := subtitleElement("ae", subtitleUint("d7", 2), subtitleUint("73c5", 2), subtitleUint("83", 17), subtitleText("86", "S_TEXT/UTF8"))
	tracks := subtitleElement("1654ae6b", video, sub)

	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.SetRGBA(x, y, color.RGBA{R: byte(x * 16), G: byte(y * 16), B: 80, A: 255})
		}
	}
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, img, &jpeg.Options{Quality: 75}); err != nil {
		panic(err)
	}
	videoBlock := subtitleElement("a3", []byte{0x81, 0, 0, 0x80}, frame.Bytes())
	subBlock := subtitleElement("a0", subtitleElement("a1", []byte{0x82, 0, 0, 0}, []byte("Synthetic caption")), subtitleElement("9b", []byte{0x03, 0xe8}))
	headCluster := subtitleElement("1f43b675", subtitleUint("e7", 0), videoBlock, subBlock)
	tailCluster := subtitleElement("1f43b675", subtitleElement("e7", []byte{0x03, 0xe8}), videoBlock)

	// Account for both four-byte VINTs. Keep real Cluster bytes in the last piece.
	pad := subtitleFixtureSize - len(header) - 8 - len(info) - len(tracks) - len(headCluster) - 5 - len(tailCluster)
	return append(header, subtitleElement("18538067", info, tracks, headCluster, subtitleElement("ec", make([]byte, pad)), tailCluster)...)
}
