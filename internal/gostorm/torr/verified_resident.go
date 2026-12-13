package torr

import (
	"flodni/internal/gostorm/torr/state"
	"github.com/anacrolix/torrent"
)

// ReadVerifiedResident copies an exact range from an already live torrent's RAM
// cache. A miss leaves p unchanged and does not wake or retain the torrent.
func ReadVerifiedResident(hashHex string, fileID int, size, offset int64, p []byte) bool {
	hash, ok := parseHash(hashHex)
	if !ok {
		return false
	}
	btsMu.RLock()
	server := bts
	btsMu.RUnlock()
	if server == nil {
		return false
	}
	t := server.GetTorrent(hash)
	if t == nil {
		return false
	}
	_, storage := server.clientAndStorage()
	if storage == nil {
		return false
	}
	cache := storage.GetCache(hash)
	if cache == nil {
		return false
	}

	live, fileOffset, ok := t.verifiedResidentFile(fileID, size)
	return ok && offset >= 0 && len(p) > 0 && offset <= size-int64(len(p)) &&
		cache.ReadVerifiedResident(live, fileOffset+offset, p)
}

// verifiedResidentFile snapshots the canonical file's immutable coordinates.
// The storage lookup separately checks that the cache still serves live.
func (t *Torrent) verifiedResidentFile(fileID int, size int64) (*torrent.Torrent, int64, bool) {
	t.muTorrent.Lock()
	defer t.muTorrent.Unlock()
	live := t.Torrent
	if !InfoReady(live) || t.Stat == state.TorrentClosed || t.Stat == state.TorrentInDB ||
		fileID <= 0 || fileID > len(t.cachedFileStats) || size <= 0 {
		return nil, 0, false
	}
	f := t.cachedFileStats[fileID-1]
	if f == nil || f.Id != fileID || f.Length != size {
		return nil, 0, false
	}
	var matched *torrent.File
	for _, file := range live.Files() {
		if file.Path() == f.Path {
			if matched != nil || file.Length() != size {
				return nil, 0, false
			}
			matched = file
		}
	}
	if matched == nil {
		return nil, 0, false
	}
	return live, matched.Offset(), true
}
