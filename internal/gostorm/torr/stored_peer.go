package torr

import (
	"context"
	"crypto/sha1"
	"errors"
	"io"

	"flodni/internal/gostorm/torr/state"
	"flodni/internal/gostorm/torr/storage/torrstor"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
)

// ErrStoredPeerNotLive means there is no live generation to use. It is the
// only condition under which explicit maintenance may try a stored-only wake.
var ErrStoredPeerNotLive = errors.New("stored v1 torrent is not live")

// StoredV1Peer holds one live engine/cache generation for an explicit
// maintenance attempt. It holds no reader persistently.
type StoredV1Peer struct {
	file    *StoredV1File
	server  *BTServer
	wrapper *Torrent
	live    *torrent.Torrent
	cache   *torrstor.Cache
}

// PieceSection returns the file-relative intersection with a torrent piece.
func (f *StoredV1File) PieceSection(index int64) (off, size int64, ok bool) {
	pieceSize := f.PieceBytes(index)
	if pieceSize == 0 {
		return 0, 0, false
	}
	start := index * f.pieceLen
	lo := max(start, f.target.offset)
	hi := min(start+pieceSize, f.target.offset+f.target.length)
	if lo >= hi {
		return 0, 0, false
	}
	return lo - f.target.offset, hi - lo, true
}

// OpenStoredV1Peer takes a snapshot without waking or extending expiry.
func OpenStoredV1Peer(ctx context.Context, file *StoredV1File) (*StoredV1Peer, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if file == nil || file.pieceLen < 2 {
		return nil, ErrStoredPieceUnavailable
	}
	btsMu.RLock()
	server := bts
	btsMu.RUnlock()
	if server == nil {
		return nil, ErrStoredPieceUnavailable
	}
	wrapper := server.GetTorrent(file.hash)
	if wrapper == nil {
		return nil, ErrStoredPeerNotLive
	}
	live := wrapper.UnderlyingTorrent()
	if live == nil {
		return nil, ErrStoredPeerNotLive
	}
	if !InfoReady(live) || live.InfoHash() != file.hash || live.Length() != file.totalBytes ||
		live.Info().PieceLength != file.pieceLen || live.NumPieces() != len(file.hashes)/sha1.Size {
		return nil, ErrStoredPieceUnavailable
	}
	if err := wrapper.checkStoredPeerFile(live, file); err != nil {
		return nil, err
	}
	_, storage := server.clientAndStorage()
	if storage == nil {
		return nil, ErrStoredPieceUnavailable
	}
	cache := storage.GetCache(file.hash)
	if cache == nil {
		return nil, ErrStoredPieceUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	source := &StoredV1Peer{file: file, server: server, wrapper: wrapper, live: live, cache: cache}
	if !source.Current() {
		return nil, ErrStoredPieceUnavailable
	}
	return source, nil
}

// checkStoredPeerFile checks the authenticated extent and any existing
// live ID table. Status may sort live.Files in place to build its table,
// so maintenance never calls it.
func (t *Torrent) checkStoredPeerFile(live *torrent.Torrent, file *StoredV1File) error {
	t.muTorrent.Lock()
	defer t.muTorrent.Unlock()
	if t.Torrent == live && t.idleClosing {
		return ErrTorrentLifecycleBusy
	}
	if t.Torrent != live || t.Stat == state.TorrentClosed || t.Stat == state.TorrentInDB {
		return ErrStoredPieceUnavailable
	}
	if t.cachedFileStats != nil {
		id := file.target.id
		if id <= 0 || id > len(t.cachedFileStats) {
			return ErrStoredPieceUnavailable
		}
		stat := t.cachedFileStats[id-1]
		if stat == nil || stat.Id != id || stat.Path != file.targetPath || stat.Length != file.target.length {
			return ErrStoredPieceUnavailable
		}
	}
	matched := false
	for _, current := range live.Files() {
		if current.Path() == file.targetPath {
			if matched || current.Offset() != file.target.offset || current.Length() != file.target.length {
				return ErrStoredPieceUnavailable
			}
			matched = true
		}
	}
	if !matched {
		return ErrStoredPieceUnavailable
	}
	return nil
}

// Generation is the close signal of the source's exact engine generation.
func (s *StoredV1Peer) Generation() <-chan struct{} { return s.live.Closed() }

func (s *StoredV1Peer) closed() bool {
	select {
	case <-s.live.Closed():
		return true
	default:
		return false
	}
}

// Current reports whether this pinned generation is still eligible for demand.
func (s *StoredV1Peer) Current() bool {
	if s.closed() {
		return false
	}
	btsMu.RLock()
	server := bts
	btsMu.RUnlock()
	return server == s.server && server.GetTorrent(s.file.hash) == s.wrapper &&
		s.wrapper.UnderlyingTorrent() == s.live
}

// PayloadBytes reports the shared torrent generation's incoming data bytes.
// It includes concurrent activity and retransmissions. It is not job
// attribution or an on-the-wire cap.
func (s *StoredV1Peer) PayloadBytes() (int64, bool) {
	if !s.Current() {
		return 0, false
	}
	st := s.live.Stats()
	n := st.BytesReadData.Int64()
	return n, n >= 0 && s.Current()
}

// FinalPayloadBytes can finish an observation against the pinned generation
// after it closes. Stats takes the engine client lock, which guards closing
// and BitTorrent peer payload accounting. Webseed completion can still
// account payload outside that lock after closure. No replacement is sampled.
func (s *StoredV1Peer) FinalPayloadBytes() (int64, bool) {
	if n, ok := s.PayloadBytes(); ok {
		return n, true
	}
	if !s.closed() || len(s.live.WebseedPeerConns()) != 0 {
		return 0, false
	}
	stats := s.live.Stats()
	n := stats.BytesReadData.Int64()
	return n, n >= 0
}

// ReadResident copies only verified RAM bytes from this source's generation.
func (s *StoredV1Peer) ReadResident(dst []byte, off int64) bool {
	return off >= 0 && len(dst) > 0 && off <= s.file.target.length-int64(len(dst)) &&
		s.Current() && s.cache.ReadVerifiedResident(s.live, s.file.target.offset+off, dst)
}

// TriggerPiece asks the engine's strict torrent-wide reader for one byte of
// the selected piece. The caller must authorize the whole piece cost first.
// No playback reader, cache window or manual priority is set. Only this
// active demand can defer idle expiry, without extending the idle deadline.
// issued reports whether the raw read could have raised demand.
func (s *StoredV1Peer) TriggerPiece(ctx context.Context, index int64) (issued bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if _, bounded := ctx.Deadline(); !bounded || !s.Current() {
		return false, ErrStoredPieceUnavailable
	}
	if _, _, ok := s.file.PieceSection(index); !ok {
		return false, ErrStoredPieceUnavailable
	}
	size := s.file.PieceBytes(index)
	start := index * s.file.pieceLen
	finalByte := size == 1 && start+1 == s.file.totalBytes
	want := metainfo.Hash(s.file.hashes[index*sha1.Size:][:sha1.Size])
	if size < 2 && !finalByte || s.live.Info().Piece(int(index)).Hash() != want {
		return false, ErrStoredPieceUnavailable
	}
	if err := s.beginDemand(ctx.Done()); err != nil {
		if cause := ctx.Err(); cause != nil {
			return false, cause
		}
		return false, err
	}
	defer s.endDemand()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !s.Current() {
		return false, ErrStoredPieceUnavailable
	}
	// The engine wants at least one byte at a reading reader's current
	// position, even with no readahead. Keep that position inside this
	// piece after the read, or at torrent EOF for a one-byte final piece.
	r := s.live.NewReader()
	defer func() {
		if closeErr := r.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}()
	r.SetReadahead(0)
	if _, err := r.Seek(start, io.SeekStart); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var byteBuf [1]byte
	n, readErr := r.ReadContext(ctx, byteBuf[:])
	if err := ctx.Err(); err != nil {
		return true, err
	}
	if s.closed() {
		return true, ErrStoredPieceUnavailable
	}
	if n != 1 || (readErr != nil && !(finalByte && errors.Is(readErr, io.EOF))) {
		if readErr != nil {
			return true, readErr
		}
		return true, ErrStoredPieceUnavailable
	}
	if !s.Current() {
		return true, ErrStoredPieceUnavailable
	}
	return true, nil
}

// Register under the same lock as the ticker's expiry commitment. Explicit
// Close does not consult the registration, and cancellation releases expiry
// even while the raw reader is unwinding.
func (s *StoredV1Peer) beginDemand(done <-chan struct{}) error {
	t := s.wrapper
	t.muTorrent.Lock()
	defer t.muTorrent.Unlock()
	if t.Torrent == s.live && t.idleClosing {
		return ErrTorrentLifecycleBusy
	}
	if t.Stat == state.TorrentClosed || t.Torrent != s.live || t.subtitleDemand != nil || done == nil {
		return ErrStoredPieceUnavailable
	}
	select {
	case <-done:
		return ErrStoredPieceUnavailable
	default:
	}
	t.subtitleDemand = done
	return nil
}

func (s *StoredV1Peer) endDemand() {
	t := s.wrapper
	t.muTorrent.Lock()
	t.subtitleDemand = nil
	t.muTorrent.Unlock()
}
