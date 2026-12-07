package mediaserver

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"flodni/internal/catalog"
)

const (
	PlexMovie   = 1
	PlexEpisode = 4
	plexXMLMax  = 8 << 20
)

// PlexAnalyzer reads Plex library leaves and requests analysis of an individual leaf.
// This client accepts the local PMS URL and only sends its token in a header on that
// server. Redirects and retries are disabled so the caller controls pacing.
type PlexAnalyzer struct {
	base  *url.URL
	token string
	http  *http.Client
}

func NewPlexAnalyzer(base, token string) (*PlexAnalyzer, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || token == "" {
		return nil, errors.New("invalid Plex analysis configuration")
	}
	client := catalog.NewClient(15 * time.Second)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &PlexAnalyzer{base: u, token: token, http: client}, nil
}

type PlexLeaf struct {
	RatingKey int64       `xml:"ratingKey,attr"`
	Type      string      `xml:"type,attr"`
	SectionID int         `xml:"librarySectionID,attr"`
	Media     []PlexMedia `xml:"Media"`
}

type PlexMedia struct {
	Container string     `xml:"container,attr"`
	Parts     []PlexPart `xml:"Part"`
}

type PlexPart struct {
	File      string       `xml:"file,attr"`
	Container string       `xml:"container,attr"`
	Streams   []PlexStream `xml:"Stream"`
}

type PlexStream struct {
	Type int    `xml:"streamType,attr"`
	Key  string `xml:"key,attr"`
}

// EmbeddedSubtitleCount counts Plex subtitle streams with no separate file URL.
// Plex supplies key on external subtitle streams.
func (l PlexLeaf) EmbeddedSubtitleCount() int {
	count := 0
	for _, media := range l.Media {
		for _, part := range media.Parts {
			for _, stream := range part.Streams {
				if stream.Type == 3 && stream.Key == "" {
					count++
				}
			}
		}
	}
	return count
}

// HasStreamDetails distinguishes the absence of an embedded subtitle from a
// response where Plex did not include any stream data for a part.
func (l PlexLeaf) HasStreamDetails() bool {
	if len(l.Media) == 0 {
		return false
	}
	for _, media := range l.Media {
		if len(media.Parts) == 0 {
			return false
		}
		for _, part := range media.Parts {
			hasAV := false
			for _, stream := range part.Streams {
				if stream.Type == 1 || stream.Type == 2 {
					hasAV = true
					break
				}
			}
			if !hasAV {
				return false
			}
		}
	}
	return true
}

type plexContainer struct {
	XMLName   xml.Name   `xml:"MediaContainer"`
	Size      *int       `xml:"size,attr"`
	Offset    *int       `xml:"offset,attr"`
	TotalSize *int       `xml:"totalSize,attr"`
	SectionID int        `xml:"librarySectionID,attr"`
	MachineID string     `xml:"machineIdentifier,attr"`
	Leaves    []PlexLeaf `xml:"Video"`
}

// Identity returns Plex's machine identifier. Rating keys are local to it.
func (c *PlexAnalyzer) Identity(ctx context.Context) (string, error) {
	var media plexContainer
	if err := c.request(ctx, http.MethodGet, "identity", nil, &media); err != nil {
		return "", err
	}
	if media.MachineID == "" || len(media.MachineID) > 256 {
		return "", errors.New("Plex identity missing")
	}
	return media.MachineID, nil
}

// Busy reports whether Plex has published any active server work. Some Plex
// builds do not publish an activity for individual Analyze requests, so this
// is an extra brake and does not by itself prove analysis has finished.
func (c *PlexAnalyzer) Busy(ctx context.Context) (bool, error) {
	var activities plexContainer
	if err := c.request(ctx, http.MethodGet, "activities", nil, &activities); err != nil {
		return false, err
	}
	if activities.Size == nil || *activities.Size < 0 {
		return false, errors.New("unexpected Plex activity response")
	}
	return *activities.Size > 0, nil
}

// ListLeaves requests a single bounded page. Numeric type 4 asks a TV section
// for episodes directly, bypassing its parent show records.
func (c *PlexAnalyzer) ListLeaves(ctx context.Context, sectionID, kind, start, size int) ([]PlexLeaf, bool, error) {
	if sectionID <= 0 || (kind != PlexMovie && kind != PlexEpisode) || start < 0 || size <= 0 || size > 200 {
		return nil, false, errors.New("invalid Plex library page request")
	}
	values := url.Values{
		"type":                   {strconv.Itoa(kind)},
		"sort":                   {"addedAt:asc"},
		"X-Plex-Container-Start": {strconv.Itoa(start)},
		"X-Plex-Container-Size":  {strconv.Itoa(size)},
	}
	var page plexContainer
	path := fmt.Sprintf("library/sections/%d/all", sectionID)
	if err := c.request(ctx, http.MethodGet, path, values, &page); err != nil {
		return nil, false, err
	}
	n := len(page.Leaves)
	if page.Size == nil || *page.Size != n || n > size || (page.Offset != nil && *page.Offset != start) ||
		(start > 0 && n > 0 && page.Offset == nil) ||
		(page.SectionID != 0 && page.SectionID != sectionID) {
		return nil, false, errors.New("unexpected Plex library page")
	}
	if page.TotalSize != nil {
		if *page.TotalSize < 0 || (n == 0 && start < *page.TotalSize) {
			return nil, false, errors.New("inconsistent Plex library page size")
		}
		return page.Leaves, start+n < *page.TotalSize, nil
	}
	return page.Leaves, n == size, nil
}

// GetLeaf refreshes the parts and streams of one movie or episode before it is analyzed.
func (c *PlexAnalyzer) GetLeaf(ctx context.Context, ratingKey int64) (PlexLeaf, error) {
	if ratingKey <= 0 {
		return PlexLeaf{}, errors.New("invalid Plex rating key")
	}
	var media plexContainer
	path := fmt.Sprintf("library/metadata/%d", ratingKey)
	if err := c.request(ctx, http.MethodGet, path, nil, &media); err != nil {
		return PlexLeaf{}, err
	}
	if len(media.Leaves) != 1 || media.Leaves[0].RatingKey != ratingKey {
		return PlexLeaf{}, errors.New("unexpected Plex item details")
	}
	leaf := media.Leaves[0]
	if leaf.SectionID == 0 {
		leaf.SectionID = media.SectionID
	}
	return leaf, nil
}

// Analyze starts analysis. A successful response only acknowledges the request.
func (c *PlexAnalyzer) Analyze(ctx context.Context, ratingKey int64) error {
	if ratingKey <= 0 {
		return errors.New("invalid Plex rating key")
	}
	path := fmt.Sprintf("library/metadata/%d/analyze", ratingKey)
	return c.request(ctx, http.MethodPut, path, nil, nil)
}

type plexStatusError int

func (e plexStatusError) Error() string { return fmt.Sprintf("Plex HTTP status %d", e) }

// PlexStatus extracts the HTTP status from this client, or returns zero for a
// transport, cancellation or protocol error. No error contains a URL or body.
func PlexStatus(err error) int {
	var status plexStatusError
	if errors.As(err, &status) {
		return int(status)
	}
	return 0
}

func (c *PlexAnalyzer) request(ctx context.Context, method, path string, values url.Values, dst *plexContainer) error {
	u := c.base.JoinPath(path)
	u.RawQuery = values.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return errors.New("cannot build Plex request")
	}
	req.Header.Set("X-Plex-Token", c.token)
	req.Header.Set("Accept", "application/xml")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Plex request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return plexStatusError(resp.StatusCode)
	}
	if dst == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, plexXMLMax+1))
	if err != nil || len(body) > plexXMLMax || xml.Unmarshal(body, dst) != nil {
		return errors.New("cannot decode Plex response")
	}
	if dst.Offset == nil {
		if n, err := strconv.Atoi(resp.Header.Get("X-Plex-Container-Start")); err == nil {
			dst.Offset = &n
		}
	}
	if dst.TotalSize == nil {
		if n, err := strconv.Atoi(resp.Header.Get("X-Plex-Container-Total-Size")); err == nil {
			dst.TotalSize = &n
		}
	}
	return nil
}
