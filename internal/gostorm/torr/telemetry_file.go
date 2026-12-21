package torr

import (
	"flodni/internal/gostorm/torr/state"

	"github.com/anacrolix/torrent"
)

// TryTelemetryFile samples an existing file without queuing a demand read
// behind registry or lifecycle work. A miss is an unknown observation.
func TryTelemetryFile(hashHex string, fileID int) *torrent.File {
	hash, ok := parseHash(hashHex)
	if !ok || fileID <= 0 || !btsMu.TryRLock() {
		return nil
	}
	server := bts
	btsMu.RUnlock()
	if server == nil || !server.mu.TryLock() {
		return nil
	}
	t := server.torrents[hash]
	server.mu.Unlock()
	if t == nil || !t.muTorrent.TryLock() {
		return nil
	}
	defer t.muTorrent.Unlock()

	// Status sorts the live slice in place under muTorrent before caching
	// the canonical IDs. Never build, copy or search that table here.
	live := t.Torrent
	if !InfoReady(live) || t.Stat == state.TorrentClosed || t.Stat == state.TorrentInDB ||
		fileID > len(t.cachedFileStats) || fileID > len(live.Files()) {
		return nil
	}
	entry := t.cachedFileStats[fileID-1]
	file := live.Files()[fileID-1]
	if entry == nil || entry.Id != fileID || entry.Path == "" || file == nil ||
		entry.Path != file.Path() || entry.Length != file.Length() {
		return nil
	}
	return file
}
