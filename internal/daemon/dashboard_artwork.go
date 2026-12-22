package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sync/atomic"
	"time"

	"flodni/internal/apiauth"
	"flodni/internal/config"
)

const (
	artworkInputLimit  = 4 << 20
	artworkOutputLimit = 256 << 10
)

func dashboardArtworkEnabled() bool {
	return os.Getenv("FLODNI_DASHBOARD_PLEX_ARTWORK") == "1" && dashboardPlexEnabled() && app.authOn()
}

// A malformed optional artwork field must not discard the playback sample.
type dashboardArtworkField string

func (f *dashboardArtworkField) UnmarshalJSON(raw []byte) error {
	var value string
	if len(raw) <= 128 {
		_ = json.Unmarshal(raw, &value)
	}
	*f = dashboardArtworkField(value)
	return nil
}

var plexArtPath = regexp.MustCompile(`^/library/metadata/([1-9][0-9]{0,18})/art/[1-9][0-9]{0,18}$`)

func (v dashboardPlexVideo) artworkPath() string {
	if v.RatingKey == "" {
		return ""
	}
	if m := plexArtPath.FindStringSubmatch(string(v.Art)); m != nil &&
		(m[1] == string(v.RatingKey) || v.Type == "episode" && m[1] == string(v.GrandparentRatingKey)) {
		return m[0]
	}
	if v.Type == "episode" {
		if m := plexArtPath.FindStringSubmatch(string(v.GrandparentArt)); m != nil && m[1] == string(v.GrandparentRatingKey) {
			return m[0]
		}
	}
	return ""
}

// Reuse a result or retry budget only across uninterrupted samples of the
// same generation and artwork. Neither a Plex path nor an open ID leaves Core.
func (p *dashboardPlexPoller) artworkFor(cfg *config.Config, base *url.URL, reader dashboardPlexOpen, video dashboardPlexVideo) *dashboardArtwork {
	path := video.artworkPath()
	if path == "" {
		return nil
	}
	endpoint := base.JoinPath(path).String()
	prev := p.latest.Load()
	if prev != nil && prev.config == cfg && time.Since(prev.at) < 2*dashboardPlexInterval {
		if old := prev.rows[reader].artwork; old != nil && old.url == endpoint {
			return old
		}
	}
	return &dashboardArtwork{url: endpoint}
}

// Only the current Plex census owns work. There is no queue of past opens.
// At most 64 current opens can each hold one 256 KiB result.
// One worker writes attempts and retryAt and publishes an immutable JPEG.
type dashboardArtwork struct {
	url      string
	attempts int
	retryAt  time.Time
	ready    atomic.Pointer[dashboardJPEG]
}

type dashboardJPEG struct {
	key  string
	data []byte
}

func (p *dashboardPlexPoller) runArtwork(ctx context.Context) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
			p.loadArtwork(ctx, time.Now())
		}
	}
}

func (p *dashboardPlexPoller) loadArtwork(ctx context.Context, now time.Time) {
	if !dashboardArtworkEnabled() {
		return
	}
	cfg := gc()
	if cfg == nil || cfg.Plex.Token == "" {
		return
	}
	for reader, row := range p.snapshot() {
		art := row.artwork
		if art == nil || art.ready.Load() != nil || art.attempts >= 2 || now.Before(art.retryAt) {
			continue
		}
		if cfg != gc() || ctx.Err() != nil {
			return
		}
		art.attempts++
		art.retryAt = now.Add(30 * time.Second)
		data := p.fetchArtwork(ctx, art.url, cfg.Plex.Token)
		if data != nil && ctx.Err() == nil && dashboardArtworkEnabled() && p.snapshot()[reader].artwork == art {
			var key [16]byte
			_, _ = rand.Read(key[:])
			art.ready.Store(&dashboardJPEG{key: hex.EncodeToString(key[:]), data: data})
		}
		return
	}
}

func (p *dashboardPlexPoller) fetchArtwork(ctx context.Context, endpoint, token string) []byte {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "image/jpeg")
	req.Header.Set("X-Plex-Token", token)
	resp, err := p.client.Do(req)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > artworkInputLimit {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, artworkInputLimit+1))
	if err != nil || len(body) > artworkInputLimit || ctx.Err() != nil {
		return nil
	}
	return artworkJPEGBytes(body)
}

// Bound both compressed and decoded input. Never pass through Plex headers,
// comments, profiles or trailing data. Keep aspect ratio and never upscale.
func artworkJPEGBytes(body []byte) []byte {
	info, err := jpeg.DecodeConfig(bytes.NewReader(body))
	if err != nil || info.Width <= 0 || info.Height <= 0 || info.Width > 4096 || info.Height > 4096 || info.Width*info.Height > 4096*2160 {
		return nil
	}
	src, err := jpeg.Decode(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	w, h := info.Width, info.Height
	if w > 960 {
		h = max(1, h*960/w)
		w = 960
	}
	if h > 540 {
		w = max(1, w*540/h)
		h = 540
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			dst.Set(x, y, src.At(x*info.Width/w, y*info.Height/h))
		}
	}
	var out bytes.Buffer
	if jpeg.Encode(&out, dst, &jpeg.Options{Quality: 80}) != nil || out.Len() > artworkOutputLimit {
		return nil
	}
	return bytes.Clone(out.Bytes())
}

func handleDashboardArtwork(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id, ok := apiauth.IdentityFrom(r.Context())
	if !ok || !id.Scopes.Has(apiauth.ScopeRead) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	keys := r.Header.Values("X-Flodni-Artwork")
	p := processDashboardPlex.Load()
	if p != nil && dashboardArtworkEnabled() && r.RequestURI == "/api/dashboard/artwork" && len(keys) == 1 && len(keys[0]) == 32 {
		for _, row := range p.snapshot() {
			if row.ArtworkKey == keys[0] {
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = w.Write(row.artwork.ready.Load().data)
				return
			}
		}
	}
	w.WriteHeader(http.StatusNotFound)
}
