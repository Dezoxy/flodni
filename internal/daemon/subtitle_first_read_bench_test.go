package daemon

import (
	"bytes"
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"flodni/internal/mkvfilter"
)

const (
	subtitleFirstReadFiles = 200
	subtitleFirstReadBytes = 128 << 10
	subtitleBenchPlansEnv  = "FLODNI_TEST_SUBTITLE_BENCH_PLANS"
	subtitleBenchWarmEnv   = "FLODNI_TEST_SUBTITLE_BENCH_WARM"
)

func subtitleBenchKey(dir string, index int) subtitleFileKey {
	return subtitleFileKey{
		hash:   fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("%s/%d", dir, index)))),
		fileID: 1,
		size:   subtitleFirstReadBytes,
	}
}

func subtitleBenchFixture(t testing.TB, index int) (raw, expected []byte) {
	t.Helper()
	header, trackType := subtitleViewFixture(t)
	raw = make([]byte, subtitleFirstReadBytes)
	copy(raw, header)
	// Pad the known header to a full warm range with a valid EBML Void.
	padding := len(raw) - len(header) - 4
	copy(raw[len(header):], []byte{0xec, 0x20 | byte(padding>>16), byte(padding >> 8), byte(padding)})
	binary.BigEndian.PutUint32(raw[len(raw)-4:], uint32(index))

	const codec = "S_TEXT/ASS"
	const hidden = "M_F\x00\x00\x00\x00\x00\x00\x00"
	at := bytes.Index(header, []byte(codec))
	if at < 0 || len(codec) != len(hidden) {
		t.Fatal("unexpected subtitle fixture codec")
	}
	expected = bytes.Clone(raw)
	expected[trackType] = 0x21
	copy(expected[at:], hidden)
	if index%2 != 0 {
		copy(raw, expected) // the metadata-only track already needs no edits
	}
	return raw, expected
}

// TestSeedSubtitleFirstReadBenchmark runs only in the benchmark's fixture
// subprocess. That process exits before any timed reads open their plan cache.
func TestSeedSubtitleFirstReadBenchmark(t *testing.T) {
	dir := os.Getenv(subtitleBenchPlansEnv)
	warm := os.Getenv(subtitleBenchWarmEnv)
	if dir == "" || warm == "" {
		t.Skip("fixture subprocess for BenchmarkSubtitleFirstReadDiskBatch")
	}
	disk, _ := openSubtitleDiskForTest(t, dir)
	for i := range subtitleFirstReadFiles {
		key := subtitleBenchKey(dir, i)
		raw, expected := subtitleBenchFixture(t, i)
		plan, err := mkvfilter.Plan(bytes.NewReader(raw), key.size)
		if err != nil || (plan == nil) != (i%2 != 0) {
			t.Fatalf("fixture %d: unexpected plan %v, error %v", i, plan, err)
		}
		check := bytes.Clone(raw)
		if plan != nil {
			plan.Apply(check, 0)
		}
		if !bytes.Equal(check, expected) {
			t.Fatalf("fixture %d: generated projection differs from expected", i)
		}
		if err := disk.persistVerified(t.Context(), key, plan); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(warm, key.hash+"-1.warmup"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// BenchmarkSubtitleFirstReadDiskBatch measures one batch of 200 first Reads
// through the actual handle and SSD cache in-process. Use -benchtime=1x for
// one fresh batch per sample. It excludes fixture work, mount setup and
// validation, and issues no kernel FUSE or Plex requests.
func BenchmarkSubtitleFirstReadDiskBatch(b *testing.B) {
	useFreshReadPath(b) // A metadata or media fetch would reach a nil engine.
	_ = useDiskWarmup(b)
	dir := b.TempDir()
	exe, err := os.Executable()
	if err != nil {
		b.Fatal(err)
	}
	seed := exec.CommandContext(b.Context(), exe, "-test.run=^TestSeedSubtitleFirstReadBenchmark$")
	seed.Env = append(os.Environ(), subtitleBenchPlansEnv+"="+dir, subtitleBenchWarmEnv+"="+warmDir)
	if out, err := seed.CombinedOutput(); err != nil {
		b.Fatalf("fixture process: %v\n%s", err, out)
	}
	keys := make([]subtitleFileKey, subtitleFirstReadFiles)
	expected := make([][]byte, subtitleFirstReadFiles)
	unique := make(map[subtitleFileKey]bool, subtitleFirstReadFiles)
	for i := range keys {
		keys[i] = subtitleBenchKey(dir, i)
		if unique[keys[i]] {
			b.Fatalf("duplicate file identity %v", keys[i])
		}
		unique[keys[i]] = true
		_, expected[i] = subtitleBenchFixture(b, i)
	}
	outputs := make([][]byte, subtitleFirstReadFiles)
	for i := range outputs {
		outputs[i] = make([]byte, subtitleFirstReadBytes)
	}
	b.ReportAllocs()
	b.SetBytes(subtitleFirstReadFiles * subtitleFirstReadBytes)
	for b.Loop() {
		b.StopTimer()
		mount := newSubtitleMount(true, nil)
		mount.disk = newSubtitlePlanDisk(mount.ctx, dir)
		if mount.disk == nil {
			stopSubtitleMount(mount)
			b.Fatal("could not reopen disk plans")
		}
		if !mount.disk.drain(b.Context()) {
			stopSubtitleMount(mount)
			b.Fatal("could not wait for disk plan inventory")
		}
		if stats := mount.disk.storageStats(); !stats.ready || stats.sharded != subtitleFirstReadFiles {
			stopSubtitleMount(mount)
			b.Fatalf("inventory ready=%v, sharded plans=%d, want %d", stats.ready, stats.sharded, subtitleFirstReadFiles)
		}
		handles := make([]*MkvHandle, subtitleFirstReadFiles)
		for i, key := range keys {
			h := readHandle(key.hash+".mkv", key.size)
			h.hash, h.fileID, h.usesWarmup = key.hash, key.fileID, true
			h.state.Store(stateWarmup)
			h.subtitleView = newSubtitleView(mount)
			handles[i] = h
		}
		hits := subtitleMetrics.cache[subtitleDisk][subtitleCacheHit].Load()
		fetched := subtitleMetrics.verifiedBytes.Load()
		warmRead := ttffStats.readBytes[srcWarmupHead].Load()
		b.StartTimer()
		for i, h := range handles {
			result, errno := h.Read(b.Context(), outputs[i], 0)
			if errno != 0 || result == nil || result.Size() != subtitleFirstReadBytes {
				b.Fatalf("sample %d: first read returned %v, %v", i, result, errno)
			}
		}
		b.StopTimer()
		stopSubtitleMount(mount)
		if got := subtitleMetrics.cache[subtitleDisk][subtitleCacheHit].Load() - hits; got != subtitleFirstReadFiles {
			b.Fatalf("disk hits = %d, want %d", got, subtitleFirstReadFiles)
		}
		if got := subtitleMetrics.verifiedBytes.Load() - fetched; got != 0 {
			b.Fatalf("fetched %d metadata bytes on the disk-hit path", got)
		}
		if got := ttffStats.readBytes[srcWarmupHead].Load() - warmRead; got != subtitleFirstReadFiles*subtitleFirstReadBytes {
			b.Fatalf("warm head delivered %d bytes, want %d", got, subtitleFirstReadFiles*subtitleFirstReadBytes)
		}
		for i, got := range outputs {
			if !bytes.Equal(got, expected[i]) {
				b.Fatalf("sample %d: incorrect projected bytes", i)
			}
		}
		b.StartTimer()
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*subtitleFirstReadFiles), "ns/read")
}
