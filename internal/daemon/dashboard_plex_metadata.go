package daemon

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"time"

	"flodni/internal/config"
)

const (
	dashboardPlexMetadataTTL    = 30 * time.Second
	dashboardPlexMetadataBudget = 2 * time.Second
	dashboardPlexMetadataLimit  = 8
)

type dashboardPlexID string

// Plex sends decimal IDs both quoted and unquoted. An invalid ID disables
// lookup for this entry without discarding unrelated direct paths.
func (id *dashboardPlexID) UnmarshalJSON(data []byte) error {
	*id = ""
	var number json.Number
	if json.Unmarshal(data, &number) == nil {
		if n, err := strconv.ParseUint(number.String(), 10, 64); err == nil && n > 0 {
			*id = dashboardPlexID(number)
		}
	}
	return nil
}

type dashboardPlexIDs struct {
	ratingKey, media, part dashboardPlexID
}

type dashboardPlexCachedPath struct {
	file    string
	expires time.Time
}

type dashboardPlexMetadata struct {
	config *config.Config
	paths  map[dashboardPlexIDs]dashboardPlexCachedPath
}

// Only fill the missing file in this poll's private session response. Keep
// raw Plex paths for at most one session census and recheck mappings, links
// and live handles on every poll. Even an ambiguous session can identify
// a duplicate part, so count complete IDs before checking lookup eligibility.
func (p *dashboardPlexPoller) resolveMissingFiles(ctx context.Context, base *url.URL, cfg *config.Config, videos []dashboardPlexVideo) map[dashboardPlexIDs]int {
	now := time.Now()
	counts := make(map[dashboardPlexIDs]int)
	paths := make(map[dashboardPlexIDs]dashboardPlexCachedPath)
	pending := make(map[dashboardPlexID][]dashboardPlexIDs)
	for _, v := range videos {
		for _, media := range v.Media {
			for _, part := range media.Part {
				if v.RatingKey != "" && media.ID != "" && part.ID != "" {
					counts[dashboardPlexIDs{v.RatingKey, media.ID, part.ID}]++
				}
			}
		}
		if len(v.Media) != 1 || len(v.Media[0].Part) != 1 {
			continue
		}
		ids := dashboardPlexIDs{v.RatingKey, v.Media[0].ID, v.Media[0].Part[0].ID}
		if counts[ids] == 0 || v.Media[0].Part[0].File != "" {
			continue
		}
		if cached := p.metadata.paths[ids]; p.metadata.config == cfg && now.Before(cached.expires) {
			paths[ids] = cached
		} else {
			pending[v.RatingKey] = append(pending[v.RatingKey], ids)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, dashboardPlexMetadataBudget)
	defer cancel()
	remaining := dashboardPlexMetadataLimit
	for key, requests := range pending {
		if remaining == 0 || ctx.Err() != nil {
			break
		}
		remaining--
		items := p.fetchVideos(ctx, base.JoinPath("library/metadata", string(key)), cfg.Plex.Token)
		if len(items) != 1 || items[0].RatingKey != key {
			continue
		}
		for _, ids := range requests {
			if file := items[0].metadataFile(ids); file != "" && len(file) <= 4096 {
				paths[ids] = dashboardPlexCachedPath{file: file, expires: now.Add(dashboardPlexMetadataTTL)}
			}
		}
	}
	p.metadata = dashboardPlexMetadata{config: cfg, paths: paths}
	for _, v := range videos {
		if len(v.Media) == 1 && len(v.Media[0].Part) == 1 && v.Media[0].Part[0].File == "" {
			ids := dashboardPlexIDs{v.RatingKey, v.Media[0].ID, v.Media[0].Part[0].ID}
			v.Media[0].Part[0].File = paths[ids].file
		}
	}
	return counts
}

// Library metadata can include other versions of the same item. Both
// identifiers must select a unique entry at their respective level.
func (v dashboardPlexVideo) metadataFile(ids dashboardPlexIDs) string {
	var file string
	var foundMedia, foundPart bool
	for _, media := range v.Media {
		if media.ID != ids.media {
			continue
		}
		if foundMedia {
			return ""
		}
		foundMedia = true
		for _, part := range media.Part {
			if part.ID != ids.part {
				continue
			}
			if foundPart {
				return ""
			}
			foundPart = true
			file = part.File
		}
	}
	return file
}
