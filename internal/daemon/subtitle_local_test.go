package daemon

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"

	"flodni/internal/gostorm/settings"
	"flodni/internal/gostorm/torr"
	"flodni/internal/gostorm/torr/state"
	"flodni/internal/warmup"
)

func TestLocalSubtitlePreparationUsesResidentBeforeSSD(t *testing.T) {
	data, trackType := subtitleViewFixture(t)
	size := int64(len(data))
	key := subtitleFileKey{hash: testHash, fileID: 1, size: size}
	reader := subtitleLocalReader{
		ctx: t.Context(), key: key,
		resident: func(hash string, id int, size, offset int64, dst []byte) bool {
			if hash != key.hash || id != key.fileID || size != key.size {
				t.Fatalf("resident read used wrong identity: %s %d %d", hash, id, size)
			}
			return copy(dst, data[offset:]) == len(dst)
		},
		candidate: func(context.Context, int, int64, int64, []byte) (int, error) {
			t.Fatal("SSD asked for bytes already verified in RAM")
			return 0, nil
		},
	}
	projection, err := reader.plan()
	if err != nil || projection == nil {
		t.Fatalf("resident preparation: projection=%v err=%v", projection, err)
	}
	output := bytes.Clone(data)
	projection.Apply(output, 0)
	if output[trackType] != 0x21 {
		t.Fatalf("projected track type = %#x", output[trackType])
	}
}

func TestLocalSubtitlePreparationUsesChecksumVerifiedSSD(t *testing.T) {
	// Opening the daemon's settings database changes engine globals. Run this
	// integration fixture against a new process and its own temporary state.
	const envName = "FLODNI_TEST_SUBTITLE_LOCAL_DB"
	if os.Getenv(envName) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLocalSubtitlePreparationUsesChecksumVerifiedSSD$")
		cmd.Env = append(cmd.Environ(), envName+"=1", "TS_MIGRATION_MODE=")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("local verification fixture failed: %v\n%s", err, out)
		}
		return
	}
	settings.Path = t.TempDir()
	settings.InitSets(false, false)
	t.Cleanup(settings.CloseDB)
	cacheDir := t.TempDir()
	warmup.InitDiskWarmup(warmup.Options{Dir: cacheDir, QuotaGB: 1, HeadMB: 4, TailMB: 4})
	data, trackType := subtitleViewFixture(t)
	neighbor := bytes.Repeat([]byte{0x71}, 48)

	for _, name := range []string{"edits", "no edits", "tampered head", "missing adjacent span"} {
		t.Run(name, func(t *testing.T) {
			contents := bytes.Clone(data)
			if name == "no edits" {
				contents[trackType] = 0x21
			}
			// The requested episode straddles the last piece with a sibling
			// file. Its head alone cannot establish the piece checksum.
			piece := sha1.Sum(append(bytes.Clone(neighbor), contents...))
			info := metainfo.Info{
				Name: "fixtures", PieceLength: 256, Pieces: piece[:],
				Files: []metainfo.FileInfo{
					{Path: []string{"neighbor"}, Length: int64(len(neighbor))},
					{Path: []string{"episode.mkv"}, Length: int64(len(contents))},
				},
			}
			rawInfo, err := bencode.Marshal(info)
			if err != nil {
				t.Fatal(err)
			}
			hash := metainfo.Hash(sha1.Sum(rawInfo))
			size := int64(len(contents))
			files, err := json.Marshal(map[string]any{"GoStorm": map[string]any{
				"Files": []state.TorrentFileStat{
					{Id: 1, Path: "fixtures/episode.mkv", Length: size},
					{Id: 2, Path: "fixtures/neighbor", Length: int64(len(neighbor))},
				},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err := settings.AddTorrent(&settings.TorrentDB{
				TorrentSpec: &torrent.TorrentSpec{InfoHash: hash, InfoBytes: rawInfo},
				Data:        string(files),
			}); err != nil {
				t.Fatal(err)
			}
			head := func(id int) string {
				return filepath.Join(cacheDir, hash.HexString()+"-"+strconv.Itoa(id)+".warmup")
			}
			if name != "missing adjacent span" {
				if err := os.WriteFile(head(2), neighbor, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if name == "tampered head" {
				clear(contents[:4]) // without checksum verification this would create a false no-edit plan
			}
			if err := os.WriteFile(head(1), contents, 0600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = os.Remove(head(1))
				_ = os.Remove(head(2))
			})
			key := subtitleFileKey{hash: hash.HexString(), fileID: 1, size: size}
			projection, err := prepareSubtitleLocally(t.Context(), key, warmup.DiskWarmup)
			switch name {
			case "edits":
				if err != nil || projection == nil {
					t.Fatalf("verified preparation: projection=%v err=%v", projection, err)
				}
				output := bytes.Clone(contents)
				projection.Apply(output, 0)
				if output[trackType] != 0x21 {
					t.Fatalf("projected track type = %#x", output[trackType])
				}
			case "no edits":
				if err != nil || projection != nil {
					t.Fatalf("verified no-op: projection=%v err=%v", projection, err)
				}
			default:
				if projection != nil || !errors.Is(err, torr.ErrStoredPieceUnavailable) {
					t.Fatalf("unverified local evidence: projection=%v err=%v", projection, err)
				}
			}
		})
	}
}

type budgetSubtitleStoredFile struct {
	requested int
}

func (f *budgetSubtitleStoredFile) PieceRange(int64, int64) (int64, int64, int64, bool) {
	return 0, 0, subtitleLocalPieceBytes + 1, true
}

func (f *budgetSubtitleStoredFile) PieceBytes(int64) int64 {
	return subtitleLocalPieceBytes + 1
}

func (f *budgetSubtitleStoredFile) ReadAtVerified(context.Context, []byte, int64, func(context.Context, int, int64, int64, []byte) (int, error)) (int, error) {
	f.requested++
	return 0, nil
}

func TestLocalSubtitlePreparationRejectsPieceBudgetBeforeReading(t *testing.T) {
	input := &budgetSubtitleStoredFile{}
	reader := subtitleLocalReader{
		ctx: t.Context(), key: subtitleFileKey{hash: testHash, fileID: 1, size: 128},
		stored: input,
		candidate: func(context.Context, int, int64, int64, []byte) (int, error) {
			t.Fatal("SSD asked for a piece larger than the preparation limit")
			return 0, nil
		},
	}
	if projection, err := reader.plan(); projection != nil || !errors.Is(err, errSubtitleLocalBudget) || input.requested != 0 {
		t.Fatalf("out-of-budget metadata: projection=%v err=%v reads=%d", projection, err, input.requested)
	}
}
