package main

import (
	"context"
	"encoding/json"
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
	Title       string `json:"title"`
	Size        int64  `json:"size_bytes"`
	Season      int64  `json:"season"`
	Episode     int64  `json:"episode"`
	Linked      *bool  `json:"linked"`
	WarmPolicy  string `json:"warm_policy"`
	Windows     string `json:"windows,omitempty"`
	Readability string `json:"readability,omitempty"`
	ReadAge     string `json:"read_age,omitempty"`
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
	// Optional evidence can be missing on older Core versions. Never forward a
	// fallback identifier or associate a record with an implicit file selection.
	if index, ok := read[int64](in["file_index"]); ok && index > 0 && index <= 1<<53-1 && item.Size > 0 && libraryHashPattern.MatchString(hash) {
		if windows, _ := read[string](in["windows"]); oneOf(windows, "complete", "partial", "size_mismatch") {
			item.Windows = windows
		}
		if result, _ := read[string](in["readability"]); item.Windows != "size_mismatch" && oneOf(result, "warmed", "present", "failed") {
			item.Readability = result
			if age, _ := read[string](in["read_age"]); result != "present" && oneOf(age, "under_day", "older") {
				item.ReadAge = age
			}
		}
	}
	return item, true
}

// Read a bare Core list one item at a time. Even when the display cap is
// reached, require a complete, well-formed response before publishing it.
func projectLibrary(ctx context.Context, body io.Reader, kind string, secrets []string) ([]byte, bool) {
	data, result := loadLibrary(ctx, body, kind, secrets)
	return data, result == routeOK
}

// A short HTTP body and malformed JSON can both return io.ErrUnexpectedEOF.
// Capture the underlying read outcome before the decoder can obscure it.
type libraryBody struct {
	io.Reader
	failure routeResult
}

func (b *libraryBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err != nil && err != io.EOF && b.failure == routeOK {
		b.failure = requestFailure(err)
	}
	return n, err
}

func (b *libraryBody) decodeFailure(ctx context.Context) routeResult {
	if ctx.Err() != nil {
		return requestFailure(ctx.Err())
	}
	if b.failure != routeOK {
		return b.failure
	}
	return routeInvalid
}

func loadLibrary(ctx context.Context, body io.Reader, kind string, secrets []string) ([]byte, routeResult) {
	stream := &libraryBody{Reader: body}
	dec := json.NewDecoder(stream)
	if start, err := dec.Token(); err != nil || start != json.Delim('[') {
		return nil, stream.decodeFailure(ctx)
	}
	items := []libraryItem{}
	truncated := false
	var raw json.RawMessage
	for dec.More() {
		if ctx.Err() != nil {
			return nil, requestFailure(ctx.Err())
		}
		if err := dec.Decode(&raw); err != nil {
			return nil, stream.decodeFailure(ctx)
		}
		if len(raw) > maxLibraryRow {
			return nil, routeLarge
		}
		if !utf8.Valid(raw) {
			return nil, stream.decodeFailure(ctx)
		}
		row, ok := libraryRow(object(raw), kind, secrets)
		if !ok {
			return nil, stream.decodeFailure(ctx)
		}
		if len(items) == maxLibraryItems {
			truncated = true
			continue
		}
		items = append(items, row)
	}
	if end, err := dec.Token(); err != nil || end != json.Delim(']') {
		return nil, stream.decodeFailure(ctx)
	}
	if _, err := dec.Token(); err != io.EOF || ctx.Err() != nil {
		return nil, stream.decodeFailure(ctx)
	}
	data, err := json.Marshal(output{"items": items, "truncated": truncated})
	if err != nil {
		return nil, routeInvalid
	}
	return data, routeOK
}
