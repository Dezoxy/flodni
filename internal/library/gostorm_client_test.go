package library

import (
	"context"
	"encoding/base32"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	apiutils "flodni/internal/gostorm/web/api/utils"
)

// authRecorder answers every route with just enough for the client to succeed
// and records the Authorization header per path.
func authRecorder(t *testing.T) (*httptest.Server, func() map[string]string) {
	t.Helper()
	var mu sync.Mutex
	seen := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path] = r.Header.Get("Authorization")
		mu.Unlock()
		switch r.URL.Path {
		case "/torrents":
			_, _ = w.Write([]byte(`{"hash":"` + testHash + `"}`))
		case "/torrent/upload":
			_, _ = w.Write([]byte(`{"hash":"` + testHash + `"}`))
		case "/stream":
			_, _ = w.Write([]byte("x"))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() map[string]string {
		mu.Lock()
		defer mu.Unlock()
		out := map[string]string{}
		for k, v := range seen {
			out[k] = v
		}
		return out
	}
}

const testHash = "0123456789abcdef0123456789abcdef01234567"

func callAll(t *testing.T, c *GoStormClient) {
	t.Helper()
	ctx := context.Background()
	if _, err := c.AddTorrent(ctx, "magnet:?xt=urn:btih:"+testHash, "t"); err != nil {
		t.Fatalf("AddTorrent: %v", err)
	}
	if _, err := c.UploadTorrent(ctx, []byte("d4:infod4:name1:xee"), "t"); err != nil {
		t.Fatalf("UploadTorrent: %v", err)
	}
	if err := c.RemoveTorrent(ctx, testHash); err != nil {
		t.Fatalf("RemoveTorrent: %v", err)
	}
	if err := c.ReadFileHead(ctx, testHash, 1, 1); err != nil {
		t.Fatalf("ReadFileHead: %v", err)
	}
}

func TestGoStormClientSendsToken(t *testing.T) {
	srv, seen := authRecorder(t)
	callAll(t, NewGoStormClient(srv.URL, "s3cret"))
	got := seen()
	for _, path := range []string{"/torrents", "/torrent/upload", "/stream"} {
		if got[path] != "Bearer s3cret" {
			t.Errorf("%s: Authorization = %q, want %q", path, got[path], "Bearer s3cret")
		}
	}
}

func TestGoStormClientNoTokenNoHeader(t *testing.T) {
	srv, seen := authRecorder(t)
	callAll(t, NewGoStormClient(srv.URL, ""))
	got := seen()
	if len(got) != 3 {
		t.Fatalf("paths seen = %v, want /torrents, /torrent/upload, /stream", got)
	}
	for path, h := range got {
		if h != "" {
			t.Errorf("%s: Authorization = %q, want none", path, h)
		}
	}
}

// A magnet add must ask the engine to store the record: the handler reads
// save_to_db, so any other key leaves the torrent unsaved until its first idle
// close or mount open.
func TestAddTorrentAsksTheEngineToSave(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		_, _ = w.Write([]byte(`{"hash":"` + testHash + `"}`))
	}))
	defer srv.Close()

	c := NewGoStormClient(srv.URL, "")
	if _, err := c.AddTorrent(context.Background(), "magnet:?xt=urn:btih:"+testHash, "t"); err != nil {
		t.Fatalf("AddTorrent: %v", err)
	}
	if body["action"] != "add" || body["link"] != "magnet:?xt=urn:btih:"+testHash {
		t.Errorf("body = %v, want action add and the magnet", body)
	}
	if body["save_to_db"] != true {
		t.Errorf("save_to_db = %v, want true (body %v)", body["save_to_db"], body)
	}
	if _, stale := body["save"]; stale {
		t.Errorf("body carries the unread key \"save\": %v", body)
	}
}

// The engine's add now answers once the record is saved, which can take the whole metadata
// wait: the client's general 30 s limit must not cut that short.
func TestAddTorrentWaitsLongerThanTheGeneralTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		_, _ = w.Write([]byte(`{"hash":"` + testHash + `"}`))
	}))
	defer srv.Close()
	c := NewGoStormClient(srv.URL, "")
	c.httpClient.Timeout = 100 * time.Millisecond // the general limit, shrunk
	c.addTimeout = 5 * time.Second
	if _, confirmed, err := c.AddTorrentConfirmed(context.Background(), "magnet:?xt=urn:btih:"+testHash, "t"); err != nil || !confirmed {
		t.Fatalf("confirmed %v, err %v", confirmed, err)
	}
	c.addTimeout = 100 * time.Millisecond
	if _, _, err := c.AddTorrentConfirmed(context.Background(), "magnet:?xt=urn:btih:"+testHash, "t"); err == nil {
		t.Fatal("an add that outlasts its own limit succeeded")
	}
}

// Exercise both the library HTTP client and the engine's actual magnet parser.
// No torrent is started. Only the identity may change on the wire.
func TestBase32MagnetAddThroughGoStorm(t *testing.T) {
	const params = "&dn=Movie+Title&tr=https%3a%2f%2ft.example%2Fann%3Fk%3DA%252Bb%26x%3D2&tr=udp://t.example:80/a"
	encoded := base32.StdEncoding.EncodeToString(mustHex(t, hex40))
	for _, tc := range []struct{ name, btih, extra, wantExtra string }{
		{"equivalent duplicates", strings.ToLower(encoded), "&amp;xt=urn:btih:" + strings.ToUpper(hex40), "&amp;xt=urn:btih:" + hex40},
		{"hex hybrid", hex40, "&" + hybridV2, "&" + hybridV2},
		{"Base32 hybrid", strings.ToLower(encoded), "&" + hybridV2, "&" + hybridV2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			magnet := "magnet:?xt=urn:btih:" + tc.btih + tc.extra + params
			want := "magnet:?xt=urn:btih:" + hex40 + tc.wantExtra + params
			checkGoStormMagnetAdd(t, magnet, want, encoded)
		})
	}
}

func checkGoStormMagnetAdd(t *testing.T, magnet, want, encoded string) {
	t.Helper()
	var calls []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var req struct {
			Action, Link, Hash string
			Save               bool `json:"save_to_db"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		calls = append(calls, req.Action)
		switch req.Action {
		case "add":
			if !req.Save || req.Link != want {
				t.Errorf("add changed tracker parameters or failed to canonicalize the identity: %+v", req)
			}
			spec, err := apiutils.ParseLink(strings.ReplaceAll(req.Link, "&amp;", "&"))
			if err != nil || spec.InfoHash.HexString() != hex40 || len(spec.Trackers) != 1 || len(spec.Trackers[0]) != 2 {
				t.Errorf("engine parsed %+v, %v", spec, err)
				w.WriteHeader(400)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"hash": spec.InfoHash.HexString()})
		case "get":
			if req.Hash != hex40 {
				t.Errorf("get hash = %q", req.Hash)
			}
			_ = json.NewEncoder(w).Encode(TorrentStats{Hash: hex40, FileStats: movieTorrent})
		default:
			t.Errorf("unexpected action %q", req.Action)
		}
	}))
	defer srv.Close()
	m := New(Config{MoviesDir: t.TempDir(), GoStormURL: srv.URL, GoStorm: NewGoStormClient(srv.URL, "")})
	req := AddRequest{Title: "Movie", Year: 2020, Hash: hex40, Magnet: magnet, MetadataWait: 1}
	resp, err := m.Add(t.Context(), req)
	if err != nil || resp.Hash != hex40 || len(resp.Files) != 1 {
		t.Fatalf("add = %+v, %v", resp, err)
	}
	stub := readFile(t, resp.Files[0].Path)
	if !strings.Contains(stub, `"magnet":"magnet:?xt=urn:btih:`+hex40+`"`) || strings.Contains(stub, "t.example") {
		t.Errorf("stub = %s", stub)
	}
	req.Hash, req.Magnet = encoded, "magnet:?xt=urn:btih:"+hex40
	retry, err := m.Add(t.Context(), req)
	if err != nil || !retry.AlreadyPresent || retry.Hash != hex40 {
		t.Fatalf("retry = %+v, %v", retry, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(calls, ",") != "add,get" {
		t.Fatalf("engine calls = %v", calls)
	}
}

func TestBase32MagnetConfirmation(t *testing.T) {
	encoded := base32.StdEncoding.EncodeToString(mustHex(t, hex40))
	for _, tc := range []struct {
		reply   string
		invalid bool
	}{
		{"", false}, {encoded, false}, {" " + strings.ToUpper(hex40) + " ", false},
		{"wrong", true}, {strings.Repeat("b", 40), true},
		{strings.Replace(encoded, "K", "\u212a", 1), true},
		{strings.Replace(encoded, "I", "\u0130", 1), true},
	} {
		reply := tc.reply
		t.Run(reply, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]string{"hash": reply})
			}))
			defer srv.Close()
			client := NewGoStormClient(srv.URL, "")
			got, confirmed, err := client.AddTorrentConfirmed(t.Context(), "magnet:?xt=urn:btih:"+encoded, "")
			if tc.invalid {
				if err == nil || confirmed {
					t.Fatalf("confirmed invalid reply: %q, %v, %v", got, confirmed, err)
				}
			} else if err != nil || got != hex40 || confirmed != (reply != "") {
				t.Fatalf("confirmation = %q, %v, %v", got, confirmed, err)
			}
		})
	}
}
