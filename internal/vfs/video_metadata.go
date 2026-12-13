package vfs

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Short episodes are allowed only at paths produced by the TV filing code.
const MinEpisodeFileSize = 5 << 20

var episodeStubName = regexp.MustCompile(`^(.+)_S([0-9]{2,})E([0-9]{2,})_([0-9a-f]{8})\.mkv$`)
var episodeShowYear = regexp.MustCompile(` \([0-9]{4}\)$`)
var episodeStreamHash = regexp.MustCompile(`(?i)^[0-9a-f]{40}$`)

func episodeStubPath(path, tvRoot string) (rel, hashPrefix string) {
	if tvRoot == "" {
		return "", ""
	}
	rel, err := filepath.Rel(tvRoot, path)
	if err != nil || !filepath.IsLocal(rel) {
		return "", ""
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 3 {
		return "", ""
	}
	match := episodeStubName.FindStringSubmatch(parts[2])
	if match == nil {
		return "", ""
	}
	season, seasonErr := strconv.Atoi(match[2])
	episode, episodeErr := strconv.Atoi(match[3])
	if seasonErr != nil || episodeErr != nil || episode <= 0 ||
		match[2] != fmt.Sprintf("%02d", season) || match[3] != fmt.Sprintf("%02d", episode) ||
		parts[1] != "Season."+match[2] {
		return "", ""
	}
	if parts[0] != match[1] && episodeShowYear.ReplaceAllString(parts[0], "") != match[1] {
		return "", ""
	}
	return rel, match[4]
}

// ParseVideoMetadata applies the episode size floor only to a caller-verified
// regular stub under tvRoot. The caller must confine the read to the given
// root and reject aliases in the path. Use ReadVideoMetadata for a host path.
func ParseVideoMetadata(data []byte, info os.FileInfo, path, tvRoot string) (*FileMetadata, error) {
	meta, err := ParseMetadata(data, info, path, VideoSizeLimits)
	if !errors.Is(err, ErrInvalidSize) || !info.Mode().IsRegular() {
		return meta, err
	}
	_, prefix := episodeStubPath(path, tvRoot)
	if prefix == "" {
		return nil, err
	}
	return parseShortEpisode(data, info, path, prefix, err)
}

func parseShortEpisode(data []byte, info os.FileInfo, path, prefix string, sizeErr error) (*FileMetadata, error) {
	meta, err := ParseMetadata(data, info, path, SizeLimits{Min: MinEpisodeFileSize, Max: MaxFileSize})
	if err != nil {
		return nil, err
	}
	stream, err := url.Parse(meta.URL)
	if err != nil || stream.Host == "" || filepath.Base(stream.Path) != "stream" {
		return nil, sizeErr
	}
	query, err := url.ParseQuery(stream.RawQuery)
	if err != nil || len(query["link"]) != 1 || len(query["index"]) != 1 {
		return nil, sizeErr
	}
	hash := query.Get("link")
	index, err := strconv.Atoi(query.Get("index"))
	if err != nil || index <= 0 || !episodeStreamHash.MatchString(hash) || !strings.HasPrefix(strings.ToLower(hash), prefix) {
		return nil, sizeErr
	}
	// The mount's resolver must recover the same identity from the URL.
	if streamHash, streamIndex := ExtractHashAndIndex(meta.URL); streamHash != strings.ToLower(hash) || streamIndex != index {
		return nil, sizeErr
	}
	return meta, nil
}

// ReadVideoMetadata reads a regular video stub and applies the same size
// policy as ParseVideoMetadata. Short episodes require a confined reread
// under the actual TV root, whose leaf and relative parents cannot be aliases.
func ReadVideoMetadata(path, tvRoot string) (*FileMetadata, error) {
	data, info, err := ReadStubBytes(path)
	if err != nil {
		return nil, err
	}
	meta, err := ParseMetadata(data, info, path, VideoSizeLimits)
	if !errors.Is(err, ErrInvalidSize) {
		return meta, err
	}
	rel, prefix := episodeStubPath(path, tvRoot)
	if prefix == "" {
		return nil, err
	}
	tvInfo, rootErr := os.Lstat(tvRoot)
	if rootErr != nil || !tvInfo.IsDir() {
		return nil, err
	}
	root, rootErr := os.OpenRoot(tvRoot)
	if rootErr != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	openedTV, rootErr := root.Stat(".")
	if rootErr != nil || !os.SameFile(openedTV, tvInfo) {
		return nil, err
	}
	for parent := filepath.Dir(rel); parent != "."; parent = filepath.Dir(parent) {
		if info, e := root.Lstat(parent); e != nil || !info.IsDir() {
			return nil, err
		}
	}
	data, info, readErr := ReadStubBytesAt(root, rel)
	if readErr != nil {
		return nil, err
	}
	return parseShortEpisode(data, info, path, prefix, err)
}
