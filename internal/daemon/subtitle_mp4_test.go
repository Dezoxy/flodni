package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"flodni/internal/gostorm/torr"
	"flodni/internal/mkvfilter"
	"flodni/internal/warmup"
)

func subtitleMP4Box(kind string, content ...[]byte) []byte {
	payload := bytes.Join(content, nil)
	return append(append(binary.BigEndian.AppendUint32(nil, uint32(len(payload)+8)), kind...), payload...)
}

func subtitleUnsupportedMP4() []byte {
	return bytes.Join([][]byte{
		subtitleMP4Box("ftyp", []byte("isom\x00\x00\x02\x00isomiso2avc1mp41iso6mp42")),
		subtitleMP4Box("moof"),
	}, nil)
}

func TestSubtitleMP4UnsupportedForegroundPassesThroughAfterReadRecovery(t *testing.T) {
	engine := useEngineReadPath(t)
	data := subtitleUnsupportedMP4()
	dir := t.TempDir()
	disk, _ := openSubtitleDiskForTest(t, dir)
	mount := newSubtitleMount(true, nil)
	mount.disk = disk
	t.Cleanup(func() { mount.cancel() })
	h := engineHandle("/test/unsupported-mp4.mkv", int64(len(data)))
	h.subtitleView = newSubtitleView(mount)
	raCache.Put(h.path, 0, h.size-1, data)

	engine.blockFn = func(int, int64, []byte) (int, error) {
		return 0, io.ErrUnexpectedEOF
	}
	if result, errno := h.Read(t.Context(), make([]byte, len(data)), 0); result != nil || errno != syscall.EIO {
		t.Fatalf("read failure exposed unverified playback: %v, %v", result, errno)
	}
	useVerifiedSubtitleMetadata(t, engine, data)
	if got := readBytes(t, h, len(data), 0); !bytes.Equal(got, data) {
		t.Fatal("unsupported MP4 was altered")
	}
	cached := h.subtitleView.settled.Load()
	if cached == nil || !errors.Is(cached.err, mkvfilter.ErrUnsupportedMP4) {
		t.Fatal("view must retain an unsupported result separately from a successful no-op")
	}
	if !disk.drain(t.Context()) {
		t.Fatal("could not drain cache")
	}
	if _, hit, err := disk.lookupStored(t.Context(), h.subtitleTarget()); err != nil || hit {
		t.Fatalf("unsupported MP4 became a persisted result: hit=%v err=%v", hit, err)
	}
}

func TestSubtitleMP4UnsupportedLocalAndVerifiedPeerDoNotReturnSuccess(t *testing.T) {
	data := subtitleUnsupportedMP4()
	init := subtitleLocalReader{
		ctx: t.Context(), key: subtitleFileKey{hash: testHash, fileID: 1, size: int64(len(data))},
		resident: func(_ string, _ int, _, off int64, buf []byte) bool {
			return copy(buf, data[off:]) == len(buf)
		},
	}
	local := init
	if result, err := local.plan(); result != nil || !errors.Is(err, mkvfilter.ErrUnsupportedMP4) {
		t.Fatalf("local plan = %v, %v", result, err)
	}
	withPeers := subtitlePeerReader{local: init}
	if result, _, err := withPeers.plan(); result != nil || !errors.Is(err, mkvfilter.ErrUnsupportedMP4) {
		t.Fatalf("verified peer planner = %v, %v", result, err)
	}

	fx := setupSubtitleWarm(t, 1<<30)
	fx.slot.prepare = func(context.Context, subtitleFileKey, *warmup.DiskWarmupCache) (*mkvfilter.Projection, error) {
		return nil, mkvfilter.ErrUnsupportedMP4
	}
	if result := fx.slot.run(fx.mount, fx.key, fx.path, func() bool { return false }); result != subtitleWarmFailed {
		t.Fatalf("warm-on-add should report unsupported as a failure, got %v", result)
	}
	if _, hit, err := fx.mount.disk.lookupStored(t.Context(), fx.key); err != nil || hit {
		t.Fatalf("warm-on-add saved an unsupported plan: hit=%v err=%v", hit, err)
	}
}

func TestSubtitleMP4DiskPersistsNewPlanOverLegacyNoOp(t *testing.T) {
	for _, layout := range []string{"flat", "sharded"} {
		t.Run(layout, func(t *testing.T) {
			dir := t.TempDir()
			disk, closeDisk := openSubtitleDiskForTest(t, dir)
			key := subtitleFileKey{hash: testHash, fileID: 1, size: 100}
			digest, _ := subtitlePlanKeyDigest(key)
			path := filepath.Join(dir, subtitlePlanDiskDir, subtitlePlanSlotName(digest))
			sharded := subtitleDiskEntryPath(t, dir, key)
			if layout == "sharded" {
				path = sharded
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
			}
			body := append([]byte("FLODNI\x01"), digest[:]...)
			digestCheck := sha256.Sum256(body)
			if err := os.WriteFile(path, append(body, digestCheck[:]...), 0600); err != nil {
				t.Fatal(err)
			}
			edit := append(binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint64(nil, 12), 4), 4)
			projection, ok := mkvfilter.DecodeCachedProjection(edit, key.size)
			if !ok {
				t.Fatal("could not prepare cached MP4 edit")
			}
			if err := disk.persistVerified(t.Context(), key, projection); err != nil {
				t.Fatal(err)
			}
			record, err := os.ReadFile(sharded)
			if err != nil || !bytes.HasPrefix(record, []byte("FLODNI\x02")) {
				t.Fatalf("new record was not version two: %v", err)
			}
			closeDisk()
			reopened, _ := openSubtitleDiskForTest(t, dir)
			result, hit := reopened.load(t.Context(), key)
			if !hit || result == nil {
				t.Fatal("restart did not read the v2 MP4 edit")
			}
			got := bytes.Repeat([]byte{'x'}, int(key.size))
			result.Apply(got, 0)
			if string(got[11:17]) != "xfreex" {
				t.Fatal("persisted edit did not replace only the MP4 type")
			}
		})
	}
}

func subtitleSupportedMP4() []byte {
	ftyp := subtitleMP4Box("ftyp", []byte("isom\x00\x00\x02\x00isomiso2avc1mp41iso6mp42"))
	mvhd, tkhd, mdhd, hdlr := make([]byte, 100), make([]byte, 84), make([]byte, 24), make([]byte, 24)
	binary.BigEndian.PutUint32(mvhd[12:], 1000)
	binary.BigEndian.PutUint32(mdhd[12:], 1000)
	binary.BigEndian.PutUint32(tkhd[12:], 1)
	tkhd[3] = 3
	copy(hdlr[8:], "sbtl")
	entry := make([]byte, 38)
	entry[7] = 1
	font := subtitleMP4Box("ftab", []byte{0, 1, 0, 1, 3, 'S', 'a', 'n'})
	count := []byte{0, 0, 0, 0, 0, 0, 0, 1}
	dref := subtitleMP4Box("dref", count, subtitleMP4Box("url ", []byte{0, 0, 0, 1}))
	stbl := subtitleMP4Box("stbl",
		subtitleMP4Box("stsd", count, subtitleMP4Box("tx3g", entry, font)),
		subtitleMP4Box("stts", count, []byte{0, 0, 0, 1, 0, 0, 0, 1}),
		subtitleMP4Box("stsc", count, []byte{0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 1}),
		subtitleMP4Box("stsz", []byte{0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 1}),
		subtitleMP4Box("stco", count, binary.BigEndian.AppendUint32(nil, uint32(len(ftyp)+8))))
	minf := subtitleMP4Box("minf", subtitleMP4Box("nmhd", make([]byte, 4)), subtitleMP4Box("dinf", dref), stbl)
	mdia := subtitleMP4Box("mdia", subtitleMP4Box("mdhd", mdhd), subtitleMP4Box("hdlr", hdlr), minf)
	moov := subtitleMP4Box("moov", subtitleMP4Box("mvhd", mvhd), subtitleMP4Box("trak", subtitleMP4Box("tkhd", tkhd), mdia))
	return bytes.Join([][]byte{ftyp, subtitleMP4Box("mdat", []byte{1, 2, 3, 4}), moov}, nil)
}

func TestSubtitleMP4SupportedForegroundAndLocalVerifiedPaths(t *testing.T) {
	engine := useEngineReadPath(t)
	data := subtitleSupportedMP4()
	want := bytes.Clone(data)
	track := bytes.Index(want, []byte("trak"))
	copy(want[track:], "free")
	h := engineHandle("/test/mp4-under-virtual-suffix.mkv", int64(len(data)))
	useVerifiedSubtitleMetadata(t, engine, data)
	disk, _ := openSubtitleDiskForTest(t, t.TempDir())
	mount := newSubtitleMount(true, nil)
	mount.disk = disk
	t.Cleanup(func() { mount.cancel() })
	h.subtitleView = newSubtitleView(mount)
	raCache.Put(h.path, 0, h.size-1, data)
	if got := readBytes(t, h, len(data), 0); !bytes.Equal(got, want) {
		t.Fatal("foreground playback did not expose the expected MP4 projection")
	}
	if cached := raCache.Get(h.path, 0, h.size-1); !bytes.Equal(cached, data) {
		t.Fatal("foreground changed the original cached bytes")
	}
	if !disk.drain(t.Context()) {
		t.Fatal("could not drain cache")
	}
	if result, hit, err := disk.lookupStored(t.Context(), h.subtitleTarget()); err != nil || !hit || result == nil {
		t.Fatalf("foreground did not persist its positive plan: hit=%v err=%v", hit, err)
	}

	local := subtitleLocalReader{ctx: t.Context(), key: h.subtitleTarget(),
		resident: func(_ string, _ int, _, off int64, buf []byte) bool {
			return copy(buf, data[off:]) == len(buf)
		}}
	withPeers := subtitlePeerReader{local: local}
	for name, plan := range map[string]func() (*mkvfilter.Projection, error){
		"local": local.plan,
		"verified peer preparation": func() (*mkvfilter.Projection, error) {
			p, attempt, err := withPeers.plan()
			if attempt.Issued {
				t.Error("verified local ranges unexpectedly needed a peer grant")
			}
			return p, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := plan()
			if err != nil || p == nil {
				t.Fatalf("projection = %v, %v", p, err)
			}
			got := bytes.Clone(data)
			p.Apply(got, 0)
			if !bytes.Equal(got, want) {
				t.Fatal("preparation did not use the foreground projection")
			}
		})
	}
}

func TestSubtitleMP4UnsupportedMaintenanceRemainsUnprepared(t *testing.T) {
	f := subtitlePassFixture(t, 1, 0)
	f.deps.local = func(context.Context, subtitleFileKey, *warmup.DiskWarmupCache) (*mkvfilter.Projection, error) {
		return nil, mkvfilter.ErrUnsupportedMP4
	}
	f.deps.peers = func(context.Context, subtitleFileKey, *warmup.DiskWarmupCache, subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
		t.Error("unsupported MP4 retried through peers")
		return nil, subtitlePeerAttempt{}, mkvfilter.ErrUnsupportedMP4
	}
	f.deps.persist = func(context.Context, subtitleFileKey, *mkvfilter.Projection, func(context.Context) error) error {
		t.Error("unsupported MP4 was accepted for persistence")
		return nil
	}
	p := f.open(t)
	id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
	awaitPass(t, p, subtitlePassComplete)
	for _, action := range []subtitlePassRequest{
		{Action: subtitlePassLocal, ID: id},
		{Action: subtitlePassPeers, ID: id, Budget: 32 << 20},
	} {
		passCommand(t, p, action)
		status := awaitPass(t, p, subtitlePassComplete)
		if status.Ready != 0 || status.Checked != 1 || status.ByKind["movies"].Outcomes["error"] != 1 ||
			status.Tries != 0 || status.Charged != 0 {
			t.Fatalf("unsupported MP4 was not an unprepared outcome: %+v", status)
		}
	}
}

const subtitleMP4ColdPieceBytes = 1024

type subtitleMP4ColdLayout struct{ size int64 }

func (l subtitleMP4ColdLayout) PieceRange(off, n int64) (int64, int64, int64, bool) {
	if off < 0 || n <= 0 || n > l.size-off {
		return 0, 0, 0, false
	}
	first, last := off/subtitleMP4ColdPieceBytes, (off+n-1)/subtitleMP4ColdPieceBytes
	end := min(l.size, (last+1)*subtitleMP4ColdPieceBytes)
	return first, last, end - first*subtitleMP4ColdPieceBytes, true
}

func (l subtitleMP4ColdLayout) PieceSection(index int64) (int64, int64, bool) {
	start := index * subtitleMP4ColdPieceBytes
	return start, l.PieceBytes(index), index >= 0 && start < l.size
}

func (l subtitleMP4ColdLayout) PieceBytes(index int64) int64 {
	return min(subtitleMP4ColdPieceBytes, l.size-index*subtitleMP4ColdPieceBytes)
}

func (subtitleMP4ColdLayout) ReadAtVerified(context.Context, []byte, int64, func(context.Context, int, int64, int64, []byte) (int, error)) (int, error) {
	return 0, torr.ErrStoredPieceUnavailable
}

type subtitleMP4ColdSource struct {
	testSubtitlePeerSource
	reads [3]int
}

func (s *subtitleMP4ColdSource) ReadResident(dst []byte, off int64) bool {
	end := off + int64(len(dst))
	if off < 0 || end > int64(len(s.data)) || len(dst) == 0 {
		return false
	}
	first, last := off/subtitleMP4ColdPieceBytes, (end-1)/subtitleMP4ColdPieceBytes
	for piece := first; piece <= last; piece++ {
		if !s.resident[piece] {
			return false
		}
		s.reads[piece]++
	}
	copy(dst, s.data[off:end])
	return true
}

func TestSubtitleMP4ColdMaintenanceChargesEachMetadataPieceOnce(t *testing.T) {
	compact := subtitleSupportedMP4()
	media := bytes.Index(compact, []byte("mdat")) - 4
	movie := bytes.Index(compact, []byte("moov")) - 4
	// Separate the head and moov. The final box comes after the supported
	// track, so the unavailable case interrupts an already parsed track.
	mediaBody := make([]byte, subtitleMP4ColdPieceBytes-media-8)
	copy(mediaBody, compact[media+8:movie])
	movieBody := compact[movie+8:]
	padding := subtitleMP4ColdPieceBytes - len(movieBody) - 16
	data := bytes.Join([][]byte{
		compact[:media],
		subtitleMP4Box("mdat", mediaBody),
		subtitleMP4Box("moov", movieBody, subtitleMP4Box("free", make([]byte, padding)), subtitleMP4Box("free")),
	}, nil)
	want := bytes.Clone(data)
	track := bytes.Index(want, []byte("trak"))
	copy(want[track:], "free")

	for _, tc := range []struct {
		name      string
		available bool
	}{
		{name: "verified cold pieces", available: true},
		{name: "unavailable final metadata"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := subtitlePassFixture(t, 1, 0)
			f.items[0].key.size = int64(len(data))
			f.items[0].digest, _ = subtitlePlanKeyDigest(f.items[0].key)
			disk, _ := openSubtitleDiskForTest(t, t.TempDir())
			f.deps.lookup = disk.lookupStored
			f.deps.persist = disk.persistVerifiedIf

			layout := subtitleMP4ColdLayout{size: int64(len(data))}
			var trace []string
			source := &subtitleMP4ColdSource{testSubtitlePeerSource: testSubtitlePeerSource{
				data: string(data), resident: map[int64]bool{}, trace: &trace,
				meter: true, generation: make(chan struct{}),
			}}
			var grants, requested []int64
			var p *subtitlePass
			wakes := 0
			source.trigger = func(_ context.Context, index int64) (bool, error) {
				requested = append(requested, index)
				grants = append(grants, p.status().Charged)
				if !tc.available && index == 2 {
					return true, torr.ErrStoredPieceUnavailable
				}
				source.resident[index] = true
				source.rx += layout.PieceBytes(index)
				return true, nil
			}
			f.deps.peers = func(ctx context.Context, key subtitleFileKey, _ *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
				reader := &subtitlePeerReader{
					local:    subtitleLocalReader{ctx: ctx, key: key},
					layout:   layout,
					controls: controls,
					open: func() (subtitlePeerSource, error) {
						if wakes == 0 {
							return nil, torr.ErrStoredPeerNotLive
						}
						return source, nil
					},
					wake: func(context.Context) (<-chan struct{}, error) {
						wakes++
						if p.status().Charged != subtitleMP4ColdPieceBytes {
							t.Error("wake occurred before its full piece debit")
						}
						return source.Generation(), nil
					},
				}
				return reader.plan()
			}
			p = f.open(t)
			id := passCommand(t, p, subtitlePassRequest{Action: subtitlePassDry}).ID
			awaitPass(t, p, subtitlePassComplete)
			passCommand(t, p, subtitlePassRequest{Action: subtitlePassLocal, ID: id})
			awaitPass(t, p, subtitlePassComplete)
			passCommand(t, p, subtitlePassRequest{Action: subtitlePassPeers, ID: id, Budget: 1 << 20})
			status := awaitPass(t, p, subtitlePassComplete)
			wantGrants := []int64{subtitleMP4ColdPieceBytes, 2 * subtitleMP4ColdPieceBytes, layout.size}
			if wakes != 1 || !slices.Equal(requested, []int64{0, 1, 2}) || !slices.Equal(grants, wantGrants) ||
				source.reads[0] < 2 || source.reads[1] < 2 {
				t.Fatalf("repeated metadata reads changed the piece grants: wakes=%d requests=%v debits=%v reads=%v",
					wakes, requested, grants, source.reads)
			}
			wantObserved := layout.size
			if !tc.available {
				wantObserved = 2 * subtitleMP4ColdPieceBytes
			}
			if status.Tries != 1 || status.Charged != layout.size || status.Spent != layout.size ||
				status.Observed != wantObserved || status.Unknown != 0 || status.InFlight {
				t.Fatalf("unexpected durable ledger after cold preparation: %+v", status)
			}
			result, hit, err := disk.lookupStored(t.Context(), f.items[0].key)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.available {
				if hit || result != nil || status.Ready != 0 {
					t.Fatal("unavailable metadata left a partial cache result")
				}
				return
			}
			if !hit || result == nil || status.Ready != 1 {
				t.Fatal("verified metadata did not leave a ready MP4 plan")
			}
			got := bytes.Clone(data)
			result.Apply(got, 0)
			if !bytes.Equal(got, want) {
				t.Fatal("persisted cold plan differs from the intended overlay")
			}
		})
	}
}
