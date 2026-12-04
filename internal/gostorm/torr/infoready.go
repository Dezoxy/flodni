package torr

import "github.com/anacrolix/torrent"

// InfoReady reports whether tt's info is fully installed: the engine sets its info
// pointer before it builds the file list, the length and the pieces, and closes
// GotInfo only after all of them. A nil tt is not ready.
func InfoReady(tt *torrent.Torrent) bool {
	if tt == nil {
		return false
	}
	select {
	case <-tt.GotInfo():
		return true
	default:
		return false
	}
}
