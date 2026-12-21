package torrent

import (
	"sync"
	"testing"
	"time"
)

func TestCompletePieces(t *testing.T) {
	tor := newForgetTorrent(t) // 4 pieces
	tor.cl.lock()
	tor._completedPieces.Add(1)
	tor._completedPieces.Add(3)
	tor.cl.unlock()

	got := tor.CompletePieces(0, 4)
	if len(got) != 4 || got[0] || !got[1] || got[2] || !got[3] {
		t.Fatalf("pieces 0..3: %v", got)
	}
	// Out of range reads false and keeps the slice aligned with the request.
	got = tor.CompletePieces(2, 5)
	if len(got) != 5 || got[0] || !got[1] || got[2] || got[3] || got[4] {
		t.Fatalf("pieces 2..6: %v", got)
	}
	if got = tor.CompletePieces(-1, 2); len(got) != 2 || got[0] || got[1] {
		t.Fatalf("pieces -1..0: %v", got)
	}
	if tor.CompletePieces(0, 0) != nil {
		t.Fatal("n=0 must give nil")
	}
}

func TestTryCompletePiecesSkipsBusyLocks(t *testing.T) {
	tor := newForgetTorrent(t)
	for name, lock := range map[string]sync.Locker{"client": tor.cl.locker(), "metadata": &tor.nameMu} {
		t.Run(name, func(t *testing.T) {
			lock.Lock()
			defer lock.Unlock()
			done := make(chan []bool, 1)
			go func() {
				_, _, complete := tor.TryCompletePieces(0, 1, 1)
				done <- complete
			}()
			select {
			case complete := <-done:
				if complete != nil {
					t.Error("busy lock must leave the range unobserved")
				}
			case <-time.After(time.Second):
				t.Error("blocked on a busy lock")
			}
		})
	}
}

func TestTryCompletePiecesSkipsDroppedTorrent(t *testing.T) {
	tor := newForgetTorrent(t)
	file := tor.Files()[0]
	tor.Drop()
	if _, _, complete := file.Torrent().TryCompletePieces(0, 1, 1); complete != nil {
		t.Fatalf("retained file exposed a dropped torrent's bitmap: %v", complete)
	}
}
