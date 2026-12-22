package main

import (
	"bytes"
	"image/jpeg"
	"io"
	"net/http"
	"regexp"
	"strings"
)

const artworkHeader = "X-Flodni-Artwork"
const maxArtworkBytes = 256 << 10

var artworkKey = regexp.MustCompile(`^[0-9a-f]{32}$`)

func validArtworkKey(key string, secrets []string) bool {
	if !artworkKey.MatchString(key) {
		return false
	}
	for _, secret := range secrets {
		if strings.Contains(key, secret) {
			return false
		}
	}
	return true
}

// Artwork has its own admission and transport limits. A slow picture must
// never queue a monitoring request behind it.
func (s *source) registerArtwork(mux *http.ServeMux) {
	slots := make(chan struct{}, 2)
	client := sourceHTTPClient(cap(slots))
	mux.HandleFunc("GET /api/artwork", func(w http.ResponseWriter, r *http.Request) {
		keys := r.Header.Values(artworkHeader)
		if len(keys) != 1 || !validArtworkKey(keys[0], s.secrets) {
			http.NotFound(w, r)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			http.Error(w, "Artwork unavailable", http.StatusBadGateway)
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, s.origin+"/api/dashboard/artwork", nil)
		if err != nil {
			http.Error(w, "Artwork unavailable", http.StatusBadGateway)
			return
		}
		req.Header.Set("Authorization", "Bearer "+s.token)
		req.Header.Set(artworkHeader, keys[0])
		resp, err := client.Do(req)
		if err != nil {
			http.Error(w, "Artwork unavailable", http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode == http.StatusNotFound {
			http.NotFound(w, r)
			return
		}
		data := artworkBytes(resp)
		if data == nil {
			http.Error(w, "Artwork unavailable", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(data)
	})
}

func artworkBytes(res *http.Response) []byte {
	if res.StatusCode != http.StatusOK || len(res.Header.Values("Content-Type")) != 1 ||
		res.Header.Get("Content-Type") != "image/jpeg" || len(res.Header.Values("Content-Encoding")) != 0 ||
		res.ContentLength > maxArtworkBytes {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxArtworkBytes+1))
	if err != nil || len(data) > maxArtworkBytes || !bytes.HasSuffix(data, []byte{0xff, 0xd9}) {
		return nil
	}
	// Bound decoded pixels before attempting the full decode. A JPEG header
	// by itself cannot establish that the image is readable.
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Width > 960 || cfg.Height < 1 || cfg.Height > 540 {
		return nil
	}
	if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
		return nil
	}
	return data
}
