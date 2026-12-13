package torr

import (
	"bytes"
	"context"
	"encoding/json"

	"flodni/internal/gostorm/torr/state"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

// Read list entries one at a time so the count is enforced before allocating
// decoded file stats. The settings record already bounds the JSON size.
func decodeStoredPieceIDs(ctx context.Context, data string) ([]*state.TorrentFileStat, error) {
	var record struct {
		GoStorm struct {
			Files json.RawMessage
		}
	}
	if err := json.Unmarshal([]byte(data), &record); err != nil {
		return nil, ErrStoredPieceUnavailable
	}
	d := json.NewDecoder(bytes.NewReader(record.GoStorm.Files))
	if token, err := d.Token(); err != nil || token != json.Delim('[') {
		return nil, ErrStoredPieceUnavailable
	}
	var files []*state.TorrentFileStat
	for d.More() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(files) >= storedMaxFiles {
			return nil, ErrStoredPieceUnavailable
		}
		var file *state.TorrentFileStat
		if err := d.Decode(&file); err != nil || file == nil || len(file.Path) > storedMaxPathBytes {
			return nil, ErrStoredPieceUnavailable
		}
		files = append(files, file)
	}
	if token, err := d.Token(); err != nil || token != json.Delim(']') {
		return nil, ErrStoredPieceUnavailable
	}
	return files, nil
}

func decodeStoredV1Info(ctx context.Context, raw []byte) (metainfo.Info, error) {
	// Keep the files field encoded until its entries can be counted. An
	// encoded list of tiny entries can otherwise allocate many times its
	// own size in FileInfo structs before the caller can check the count.
	var wire struct {
		PieceLength int64         `bencode:"piece length"`
		Pieces      []byte        `bencode:"pieces"`
		Name        string        `bencode:"name"`
		NameUTF8    string        `bencode:"name.utf-8"`
		Length      int64         `bencode:"length"`
		Files       bencode.Bytes `bencode:"files"`
		MetaVersion int64         `bencode:"meta version"`
		FileTree    bencode.Bytes `bencode:"file tree"`
	}
	if !decodeStoredBencode(raw, int64(len(raw)), &wire) || wire.MetaVersion != 0 ||
		(len(wire.FileTree) != 0 && !bytes.Equal(wire.FileTree, []byte("de"))) {
		return metainfo.Info{}, ErrStoredPieceUnavailable
	}
	info := metainfo.Info{
		PieceLength: wire.PieceLength, Pieces: wire.Pieces,
		Name: wire.Name, NameUtf8: wire.NameUTF8, Length: wire.Length,
	}
	if len(wire.Files) == 0 {
		return info, nil
	}
	if len(wire.Files) < 2 || wire.Files[0] != 'l' || wire.Files[len(wire.Files)-1] != 'e' {
		return metainfo.Info{}, ErrStoredPieceUnavailable
	}
	src := bytes.NewReader(wire.Files[1 : len(wire.Files)-1])
	d := bencode.NewDecoder(src)
	d.MaxDepth, d.MaxStrLen = 8, storedMaxPathBytes
	for src.Len() > 0 {
		if err := ctx.Err(); err != nil {
			return metainfo.Info{}, err
		}
		if len(info.Files) >= storedMaxFiles {
			return metainfo.Info{}, ErrStoredPieceUnavailable
		}
		var rawFile bencode.Bytes
		if err := d.Decode(&rawFile); err != nil || len(rawFile) > 4*storedMaxPathBytes {
			return metainfo.Info{}, ErrStoredPieceUnavailable
		}
		var file metainfo.FileInfo
		if !decodeStoredBencode(rawFile, storedMaxPathBytes, &file) {
			return metainfo.Info{}, ErrStoredPieceUnavailable
		}
		info.Files = append(info.Files, file)
	}
	return info, nil
}

func decodeStoredBencode(raw []byte, maxString int64, dst any) bool {
	src := bytes.NewReader(raw)
	decoder := bencode.NewDecoder(src)
	decoder.MaxStrLen, decoder.MaxDepth = maxString, 16
	return decoder.Decode(dst) == nil && src.Len() == 0
}
