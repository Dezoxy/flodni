package daemon

import (
	"bytes"
	"context"
	"errors"
	"sort"

	"flodni/internal/library"
)

const (
	subtitlePassItemLimit = 100000
	subtitlePassPathBytes = 64 << 20
)

var errSubtitlePassInventory = errors.New("subtitle pass inventory unavailable")

type subtitlePassItem struct {
	digest     [32]byte
	key        subtitleFileKey
	kind, path string
}

type subtitlePassCensus struct {
	Movies     int `json:"movies"`
	TV         int `json:"tv"`
	Invalid    int `json:"invalid"`
	Duplicates int `json:"duplicates"`
}

// inventorySubtitlePass keeps exact physical paths in memory. An alias belongs
// to the library of its lexicographically first filed path.
func inventorySubtitlePass(ctx context.Context, source string, perKind int, priority [][32]byte) ([]subtitlePassItem, subtitlePassCensus, error) {
	var census subtitlePassCensus
	if perKind < 0 || perKind > subtitlePassItemLimit || len(priority) > subtitlePassItemLimit {
		return nil, census, errSubtitlePassInventory
	}
	items := make(map[[32]byte]subtitlePassItem)
	pathBytes := 0
	err := library.WalkSubtitleStubs(ctx, source, func(stub library.SubtitleStub) error {
		switch stub.Kind {
		case "movies":
			census.Movies++
		case "tv":
			census.TV++
		default:
			return errSubtitlePassInventory
		}
		if census.Movies+census.TV > subtitlePassItemLimit {
			return errSubtitlePassInventory
		}
		key := subtitleFileKey{hash: stub.Hash, fileID: stub.FileID, size: stub.Size}
		digest, ok := subtitlePlanKeyDigest(key)
		if !ok || key.size <= 0 {
			census.Invalid++
			return nil
		}
		if previous, found := items[digest]; found {
			census.Duplicates++
			if previous.path <= stub.Path {
				return nil
			}
			pathBytes -= len(previous.path)
		}
		if len(stub.Path) > subtitlePassPathBytes-pathBytes {
			return errSubtitlePassInventory
		}
		pathBytes += len(stub.Path)
		items[digest] = subtitlePassItem{digest: digest, key: key, kind: stub.Kind, path: stub.Path}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, census, ctx.Err()
		}
		// Directory errors can contain private paths. Expose a bounded class.
		return nil, census, errSubtitlePassInventory
	}

	selected := make([]subtitlePassItem, 0, len(items))
	for _, item := range items {
		selected = append(selected, item)
	}
	if perKind > 0 {
		selected = selectSubtitlePilot(selected, perKind, priority)
	}

	sort.Slice(selected, func(i, j int) bool {
		a, b := selected[i], selected[j]
		if a.key.hash != b.key.hash {
			return a.key.hash < b.key.hash
		}
		if a.key.fileID != b.key.fileID {
			return a.key.fileID < b.key.fileID
		}
		return bytes.Compare(a.digest[:], b.digest[:]) < 0
	})
	return selected, census, nil
}

func selectSubtitlePilot(items []subtitlePassItem, perKind int, priority [][32]byte) []subtitlePassItem {
	ranks := make(map[[32]byte]int, len(priority))
	for i, digest := range priority {
		if _, ok := ranks[digest]; !ok {
			ranks[digest] = i
		}
	}
	sort.Slice(items, func(i, j int) bool {
		a, aPriority := ranks[items[i].digest]
		b, bPriority := ranks[items[j].digest]
		if aPriority != bPriority {
			return aPriority
		}
		if aPriority && a != b {
			return a < b
		}
		return bytes.Compare(items[i].digest[:], items[j].digest[:]) < 0
	})
	selected := items[:0]
	count := make(map[string]int, 2)
	for _, item := range items {
		if count[item.kind] >= perKind {
			continue
		}
		count[item.kind]++
		selected = append(selected, item)
	}
	clear(items[len(selected):])
	return selected
}
