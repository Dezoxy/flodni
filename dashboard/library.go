package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	maxLibraryBody  = 32 << 20
	maxLibraryItems = 50000
	maxLibraryRow   = 64 << 10 // Bound the field map even for a single malformed record.
)

// The two fixed list routes share one slot, independent of summary traffic.
// They retain Core's transport, cancellation, deadline and credential checks.
func (s *source) registerLibrary(mux *dashboardRoutes) {
	slot := make(chan struct{}, 1)
	for _, kind := range []string{"movies", "tv"} {
		list := *s
		list.library, list.slots = kind, slot
		list.health = mux.monitor(kind)
		mux.Handle("GET /api/"+kind, &list)
	}
}

// Match the two stub formats in internal/library/naming.go. The identifying
// suffix is the end of the hash for movies and the beginning for episodes.
var (
	libraryHashPattern    = regexp.MustCompile(`(?i)^[0-9a-f]{40}$`)
	libraryMoviePattern   = regexp.MustCompile(`^(.+)_(?:1080p|2160p)(?:_(?:DV|HDR))?(?:_(?:Atmos|5\.1))?(?:_REMUX)?_([0-9a-fA-F]{8})\.mkv$`)
	libraryEpisodePattern = regexp.MustCompile(`^(.+_S[0-9]{2,4}E[0-9]{2,4})_([0-9a-fA-F]{8})\.mkv$`)
)

func libraryTitle(kind, file, hash string, secrets []string) string {
	const hidden = "Hidden title"
	name := path.Base(file)
	if strings.HasSuffix(file, "/") || len(name) > 255 || !libraryHashPattern.MatchString(hash) {
		return hidden
	}
	pattern, suffix := libraryMoviePattern, hash[32:]
	if kind == "tv" {
		pattern, suffix = libraryEpisodePattern, hash[:8]
	}
	match := pattern.FindStringSubmatch(name)
	if match == nil || !strings.EqualFold(match[2], suffix) {
		return hidden
	}
	for _, secret := range secrets {
		if strings.Contains(match[1], secret) {
			return hidden
		}
	}
	title := strings.Trim(strings.ReplaceAll(match[1], "_", " "), " ")
	if privateSession.MatchString(title) {
		return hidden
	}
	return safeTitle(title, secrets)
}

type libraryItem struct {
	Title      string `json:"title"`
	Size       int64  `json:"size_bytes"`
	Season     int64  `json:"season"`
	Episode    int64  `json:"episode"`
	Linked     *bool  `json:"linked"`
	WarmPolicy string `json:"warm_policy"`
}

func libraryRow(in fields, kind string, secrets []string) (libraryItem, bool) {
	var item libraryItem
	file, hasFile := read[string](in["path"])
	hash, hasHash := read[string](in["hash"])
	if !hasFile || !hasHash {
		return item, false
	}
	for key, dest := range map[string]*int64{"size": &item.Size, "season": &item.Season, "episode": &item.Episode} {
		if key != "size" && in[key] == nil {
			continue
		}
		n, ok := read[int64](in[key])
		if !ok || n < 0 || n > 1<<53-1 {
			return item, false
		}
		*dest = n
	}
	if string(in["linked"]) != "null" {
		linked, ok := read[bool](in["linked"])
		if !ok {
			return item, false
		}
		item.Linked = &linked
	}
	item.WarmPolicy = "unknown"
	if raw := in["warm_policy"]; raw != nil {
		policy, ok := read[string](raw)
		if !ok {
			return item, false
		}
		if oneOf(policy, "normal", "cold") {
			item.WarmPolicy = policy
		}
	}
	item.Title = libraryTitle(kind, file, hash, secrets)
	return item, true
}

// Read a bare Core list one item at a time. Even when the display cap is
// reached, require a complete, well-formed response before publishing it.
func projectLibrary(ctx context.Context, body io.Reader, kind string, secrets []string) ([]byte, bool) {
	data, result := loadLibrary(ctx, body, kind, secrets)
	return data, result == routeOK
}

// Preserve cancellation and transport errors at the streaming decoder boundary.
func libraryFailure(ctx context.Context, err error) routeResult {
	if ctx.Err() != nil {
		return requestFailure(ctx.Err())
	}
	var syntax *json.SyntaxError
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &syntax) {
		return routeInvalid
	}
	return requestFailure(err)
}

func loadLibrary(ctx context.Context, body io.Reader, kind string, secrets []string) ([]byte, routeResult) {
	dec := json.NewDecoder(body)
	if start, err := dec.Token(); err != nil || start != json.Delim('[') {
		return nil, libraryFailure(ctx, err)
	}
	items := []libraryItem{}
	truncated := false
	var raw json.RawMessage
	for dec.More() {
		if ctx.Err() != nil {
			return nil, requestFailure(ctx.Err())
		}
		if err := dec.Decode(&raw); err != nil {
			return nil, libraryFailure(ctx, err)
		}
		if len(raw) > maxLibraryRow {
			return nil, routeLarge
		}
		if !utf8.Valid(raw) {
			return nil, routeInvalid
		}
		row, ok := libraryRow(object(raw), kind, secrets)
		if !ok {
			return nil, routeInvalid
		}
		if len(items) == maxLibraryItems {
			truncated = true
			continue
		}
		items = append(items, row)
	}
	if end, err := dec.Token(); err != nil || end != json.Delim(']') {
		return nil, libraryFailure(ctx, err)
	}
	if _, err := dec.Token(); err != io.EOF || ctx.Err() != nil {
		return nil, libraryFailure(ctx, err)
	}
	data, err := json.Marshal(output{"items": items, "truncated": truncated})
	if err != nil {
		return nil, routeInvalid
	}
	return data, routeOK
}
