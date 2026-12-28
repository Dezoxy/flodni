package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	sets "flodni/internal/gostorm/settings"
	"flodni/internal/gostorm/torr"

	"github.com/anacrolix/torrent/metainfo"
)

func checkSaveHeader(t *testing.T, rec *httptest.ResponseRecorder, committed bool) {
	t.Helper()
	got := rec.Result().Header.Values("X-Flodni-Save")
	if committed {
		if len(got) != 1 || got[0] != "committed" {
			t.Error("missing or ambiguous save confirmation")
		}
	} else if len(got) != 0 {
		t.Error("unexpected save confirmation")
	}
}

func TestUploadRejectsInvalidWaitBeforeAdd(t *testing.T) {
	engine := stubEngine(t)
	r := uploadRouter()
	data, _ := smallTorrent(t)
	for _, tc := range []struct {
		name                string
		wait                []string
		noSave, file, query bool
	}{
		{name: "missing save", wait: []string{"true"}, noSave: true},
		{name: "empty", wait: []string{""}},
		{name: "numeric", wait: []string{"1"}},
		{name: "case", wait: []string{"TRUE"}},
		{name: "spaces", wait: []string{" true "}},
		{name: "repeated", wait: []string{"true", "true"}},
		{name: "contradictory", wait: []string{"false", "true"}},
		{name: "file part", file: true},
		{name: "file and text", wait: []string{"true"}, file: true},
		{name: "query", query: true},
		{name: "query and text", wait: []string{"false"}, query: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fields [][2]string
			if !tc.noSave {
				fields = append(fields, [2]string{"save", "true"})
			}
			for _, value := range tc.wait {
				fields = append(fields, [2]string{"wait_for_save", value})
			}
			body := uploadBody(t, data, 0, false, fields...)
			if tc.file {
				body = bytes.Replace(body, []byte(`name="pad"`), []byte(`name="wait_for_save"`), 1)
			}
			req := httptest.NewRequest(http.MethodPost, "/torrent/upload", bytes.NewReader(body))
			if tc.query {
				req.URL.RawQuery = "wait_for_save=true"
			}
			req.Header.Set("Content-Type", multipartType())
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			checkSaveHeader(t, rec, false)
			if rec.Code != http.StatusBadRequest || len(engine.hashes()) != 0 {
				t.Fatalf("status %d, want 400 with no engine add", rec.Code)
			}
		})
	}
}

func TestUploadWaitForSave(t *testing.T) {
	stubEngine(t)
	r := uploadRouter()
	data, hash := smallTorrent(t)
	prev := saveAdded
	t.Cleanup(func() { saveAdded = prev })
	save := [2]string{"save", "false"} // Existing clients request a save by presence.
	wait := [2]string{"wait_for_save", "true"}
	noWait := [2]string{"wait_for_save", "false"}
	for _, tc := range []struct {
		name    string
		fields  [][2]string
		err     error
		want    int
		message string
	}{
		{"legacy", [][2]string{save}, nil, 200, ""},
		{"explicit async", [][2]string{save, noWait}, nil, 200, ""},
		{"no save", [][2]string{noWait}, nil, 200, ""},
		{"saved", [][2]string{save, wait}, nil, 200, ""},
		{"timeout", [][2]string{save, wait}, fmt.Errorf("private: %w", torr.ErrNoMetadata), 504, torr.ErrNoMetadata.Error()},
		{"failed", [][2]string{save, wait}, errors.New("private failure"), 500, torr.ErrNotSaved.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			saveAdded = func(tr *torr.Torrent, displayName string, d time.Duration) error {
				calls++
				if tr.Hash().HexString() != hash || displayName != "upload-cap-sample.bin" || d != maxAddWait*time.Second {
					t.Error("wrong torrent, display name or metadata bound")
				}
				return tc.err
			}
			body := uploadBody(t, data, 0, false, tc.fields...)
			rec := postUpload(r, bytes.NewReader(body), multipartType())
			wantCalls := 0
			if tc.fields[len(tc.fields)-1] == wait {
				wantCalls = 1
			}
			checkSaveHeader(t, rec, wantCalls == 1 && tc.err == nil)
			if rec.Code != tc.want || calls != wantCalls {
				t.Fatalf("status %d, synchronous saves %d, want %d and %d", rec.Code, calls, tc.want, wantCalls)
			}
			if tc.message != "" {
				if rec.Body.String() != `{"error":"`+tc.message+`"}` {
					t.Error("wrong or unscreened save error")
				}
				return
			}
			var status struct{ Hash, Title string }
			if json.Unmarshal(rec.Body.Bytes(), &status) != nil || status.Hash != hash || status.Title != "Sample" {
				t.Fatal("upload did not return the existing status")
			}
		})
	}
}

// A subprocess owns the engine and settings singletons. No peer transport,
// trackers or address discovery are needed to save local metainfo.
func TestUploadCommitAndReopen(t *testing.T) {
	const child = "FLODNI_TEST_UPLOAD_COMMIT"
	if os.Getenv(child) != "1" {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUploadCommitAndReopen$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("upload child: %v\n%s", err, out)
		}
		return
	}
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("TS_MIGRATION_MODE", "")
	sets.Path, sets.Args, sets.PubIPv4 = dir, &sets.ExecArgs{}, "192.0.2.1"
	sets.InitSets(false, false)
	defer sets.CloseDB()
	sets.BTsets = &sets.BTSets{
		CacheSize: 1 << 20, ConnectionsLimit: 5, TorrentDisconnectTimeout: 60,
		DisableTCP: true, DisableUTP: true, DisableDHT: true, DisablePEX: true,
		DisableUPNP: true, DisableUpload: true, RetrackersMode: 2,
	}
	bt := torr.NewBTS()
	if err := bt.Connect(); err != nil {
		t.Fatal(err)
	}
	defer bt.Disconnect()
	data, hash := smallTorrent(t)
	mi, err := metainfo.Load(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	body := uploadBody(t, data, 0, false, [2]string{"save", ""}, [2]string{"wait_for_save", "true"})
	r := uploadRouter()
	// Both legacy forms acknowledge the upload despite a failed background
	// save. Observe that commit attempt before retrying the same torrent.
	legacy := [][2]string{{"save", "false"}, {"data", "sample"}}
	for _, fields := range [][][2]string{legacy, append(legacy, [2]string{"wait_for_save", "false"})} {
		attempt := make(chan struct{}, 1)
		restore := sets.InjectCommitFault(func() error {
			attempt <- struct{}{}
			return errors.New("injected commit failure")
		})
		async := uploadBody(t, data, 0, false, fields...)
		rec := postUpload(r, bytes.NewReader(async), multipartType())
		select {
		case <-attempt:
		case <-time.After(5 * time.Second):
			t.Fatal("no background commit attempt")
		}
		restore()
		checkSaveHeader(t, rec, false)
		if rec.Code != http.StatusOK || sets.GetTorrent(mi.HashInfoBytes()) != nil {
			t.Fatalf("legacy save returned %d or left a record", rec.Code)
		}
	}
	restore := sets.InjectCommitFault(func() error { return errors.New("injected commit failure") })
	rec := postUpload(r, bytes.NewReader(body), multipartType())
	restore()
	checkSaveHeader(t, rec, false)
	if rec.Code != http.StatusInternalServerError || sets.GetTorrent(mi.HashInfoBytes()) != nil {
		t.Fatalf("failed commit returned %d or left a record", rec.Code)
	}
	rec = postUpload(r, bytes.NewReader(body), multipartType())
	checkSaveHeader(t, rec, true)
	if rec.Code != http.StatusOK || sets.GetTorrent(mi.HashInfoBytes()) == nil {
		t.Fatalf("retry returned %d or no record", rec.Code)
	}
	sets.CloseDB()
	db, err := sets.OpenOffline(dir, time.Second, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.CloseDB()
	var saved sets.TorrentDB
	if err := json.Unmarshal(db.Get("Torrents", hash), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.TorrentSpec == nil || saved.InfoHash.HexString() != hash || !bytes.Equal(saved.InfoBytes, mi.InfoBytes) || saved.Title != "Sample" {
		t.Fatal("reopened record lost upload metadata")
	}
}
