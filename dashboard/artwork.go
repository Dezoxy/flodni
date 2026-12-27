package main

import (
	"bytes"
	"image/jpeg"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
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
func (s *source) registerArtwork(mux *dashboardRoutes) {
	health := mux.monitor("artwork")
	slots := make(chan struct{}, 2)
	client := sourceHTTPClient(cap(slots))
	mux.HandleFunc("GET /api/artwork", func(w http.ResponseWriter, r *http.Request) {
		keys := r.Header.Values(artworkHeader)
		if len(keys) != 1 || !validArtworkKey(keys[0], s.secrets) {
			http.NotFound(w, r)
			return
		}
		start := time.Now()
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			health.finish(start, routeBusy)
			http.Error(w, "Artwork unavailable", http.StatusBadGateway)
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, s.origin+"/api/dashboard/artwork", nil)
		if err != nil {
			health.finish(start, requestFailure(err))
			http.Error(w, "Artwork unavailable", http.StatusBadGateway)
			return
		}
		req.Header.Set("Authorization", "Bearer "+s.token)
		req.Header.Set(artworkHeader, keys[0])
		resp, err := client.Do(req)
		if err != nil {
			health.finish(start, requestFailure(err))
			http.Error(w, "Artwork unavailable", http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode == http.StatusNotFound {
			health.finish(start, routeUpstream)
			http.NotFound(w, r)
			return
		}
		data, result := artworkBytes(resp)
		health.finish(start, result)
		if result != routeOK {
			http.Error(w, "Artwork unavailable", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(data)
	})
}

func artworkBytes(res *http.Response) ([]byte, routeResult) {
	if res.StatusCode != http.StatusOK {
		return nil, routeUpstream
	}
	if res.ContentLength > maxArtworkBytes {
		return nil, routeLarge
	}
	if len(res.Header.Values("Content-Type")) != 1 ||
		res.Header.Get("Content-Type") != "image/jpeg" || len(res.Header.Values("Content-Encoding")) != 0 {
		return nil, routeInvalid
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxArtworkBytes+1))
	if err != nil {
		return nil, requestFailure(err)
	}
	if len(data) > maxArtworkBytes {
		return nil, routeLarge
	}
	if !bytes.HasSuffix(data, []byte{0xff, 0xd9}) {
		return nil, routeInvalid
	}
	// Bound decoded pixels before attempting the full decode. A JPEG header
	// by itself cannot establish that the image is readable.
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 {
		return nil, routeInvalid
	}
	if cfg.Width > 960 || cfg.Height > 540 {
		return nil, routeLarge
	}
	if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
		return nil, routeInvalid
	}
	return data, routeOK
}
