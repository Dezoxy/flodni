package main

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const sampleArtworkKey = "abcdef0123456789abcdef0123456789"

func TestArtworkProjection(t *testing.T) {
	valid := withFields(plexDTO, `"artwork_key":"`+sampleArtworkKey+`"`)
	checkSessionProjection(t, activitySession, valid, valid)
	checkSessionProjection(t, strings.Replace(activitySession, "torrent", "usenet", 1), valid, valid)
	checkSessionProjection(t, strings.Replace(activitySession, "true", "false", 1), valid, "")
	for _, key := range []string{"", strings.ToUpper(sampleArtworkKey), sampleArtworkKey[:31], sampleArtworkKey + "0", "https://example.invalid"} {
		checkSessionProjection(t, activitySession, strings.Replace(valid, sampleArtworkKey, key, 1), plexDTO)
	}
	if p := plexProjection(object([]byte(strings.TrimPrefix(valid, `"plex":`))), true, []string{sampleArtworkKey}); p == nil || p["artwork_key"] != nil {
		t.Fatal("configured credential projected as artwork")
	}
}

func jpegSample(t *testing.T, width, height int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, width, height)), nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func artRequest(ctx context.Context, key string) *http.Request {
	r := httptest.NewRequestWithContext(ctx, "GET", "/api/artwork", nil)
	r.SetBasicAuth("viewer", sample)
	r.Header.Set("X-Flodni-Artwork", key)
	return r
}

func TestArtworkBoundary(t *testing.T) {
	resetSources(t)
	var calls atomic.Int32
	token := "fl_" + strings.Repeat("x", 43)
	photo := jpegSample(t, 960, 540)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "GET" || r.RequestURI != "/api/dashboard/artwork" || r.Header.Get("Authorization") != "Bearer "+token ||
			r.Header.Get("X-Flodni-Artwork") != sampleArtworkKey || r.Header.Get("Cookie") != "" || r.Header.Get("Range") != "" {
			t.Error("unexpected Core request")
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Set-Cookie", "private")
		_, _ = w.Write(photo)
	}))
	defer server.Close()
	configure(t, "CORE", server.URL, token)
	h := configured(t)
	for _, change := range []func(*http.Request){
		func(r *http.Request) { r.Header.Del("Authorization") },
		func(r *http.Request) { r.Method = "POST" },
		func(r *http.Request) { r.URL.RawQuery = "url=private" },
		func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
		func(r *http.Request) { r.Header.Del("X-Flodni-Artwork") },
		func(r *http.Request) { r.Header.Add("X-Flodni-Artwork", sampleArtworkKey) },
		func(r *http.Request) { r.Header.Set("X-Flodni-Artwork", "https://example.invalid/") },
	} {
		r := artRequest(t.Context(), sampleArtworkKey)
		change(r)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code < 400 || calls.Load() != 0 || strings.Contains(w.Body.String(), sampleArtworkKey) {
			t.Fatal("unsafe request reached Core or leaked input")
		}
	}
	r := artRequest(t.Context(), sampleArtworkKey)
	r.Header.Set("Cookie", "private")
	r.Header.Set("Range", "bytes=0-5")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || calls.Load() != 1 || !bytes.Equal(w.Body.Bytes(), photo) || w.Header().Get("Content-Type") != "image/jpeg" ||
		w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Set-Cookie") != "" ||
		!strings.Contains(w.Header().Get("Content-Security-Policy"), "img-src blob:;") {
		t.Fatal("missing or unsafe artwork response")
	}
}

func TestArtworkRefusesInvalidContent(t *testing.T) {
	resetSources(t)
	photo := jpegSample(t, 16, 9)
	for _, tc := range []struct {
		name, mime, encoding string
		status               int
		data                 []byte
	}{
		{"redirect", "image/jpeg", "", 302, photo},
		{"missing", "image/jpeg", "", 404, photo},
		{"wrong type", "image/svg+xml", "", 200, photo},
		{"wrong encoding", "image/jpeg", "gzip", 200, photo},
		{"not an image", "image/jpeg", "", 200, []byte("private")},
		{"truncated", "image/jpeg", "", 200, photo[:len(photo)-5]},
		{"too wide", "image/jpeg", "", 200, jpegSample(t, 961, 1)},
		{"too tall", "image/jpeg", "", 200, jpegSample(t, 1, 541)},
		{"too large", "image/jpeg", "", 200, append(photo, make([]byte, 256<<10)...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/dashboard/artwork" {
					t.Error("redirect followed")
				}
				w.Header().Set("Location", "/private")
				w.Header().Set("Content-Type", tc.mime)
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write(tc.data)
			}))
			defer server.Close()
			configure(t, "CORE", server.URL, "fl_"+strings.Repeat("z", 43))
			w := httptest.NewRecorder()
			configured(t).ServeHTTP(w, artRequest(t.Context(), sampleArtworkKey))
			if w.Code < 400 || w.Header().Get("Location") != "" || bytes.Contains(w.Body.Bytes(), []byte("private")) || bytes.Contains(w.Body.Bytes(), photo) {
				t.Error("returned unvalidated artwork")
			}
		})
	}
}

func TestArtworkLimitDoesNotBlockCore(t *testing.T) {
	resetSources(t)
	entered := make(chan struct{}, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/dashboard/v1" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(coreJSON))
			return
		}
		entered <- struct{}{}
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	configure(t, "CORE", server.URL, "fl_"+strings.Repeat("a", 43))
	handler := configured(t)
	done := make(chan int, 3)
	request := func() {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, artRequest(ctx, sampleArtworkKey))
		done <- w.Code
	}
	for range 2 {
		go request()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("artwork request did not start")
		}
	}
	go request()
	select {
	case code := <-done:
		if code != 502 {
			t.Fatal("saturated artwork should fail closed")
		}
	case <-time.After(time.Second):
		t.Fatal("saturated artwork queued")
	}
	if viewer(ctx, handler, "/api/core").Code != 200 {
		t.Fatal("artwork blocked monitoring")
	}
	cancel()
	for range 2 {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("cancellation did not release slot")
		}
	}
}
