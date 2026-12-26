package metadb

import (
	"database/sql"
	"time"
)

// PlaybackRecord represents a persisted playback state entry.
type PlaybackRecord struct {
	Path        string
	Hash        string
	ImdbID      string
	OpenedAt    time.Time
	ConfirmedAt time.Time
	IsHealthy   bool
	IsStopped   bool
	LastReadAt  time.Time
	ReadCount   int64
	LastSeekOff int64
}

// SavePlaybackState persists a playback state record to SQLite.
func (d *DB) SavePlaybackState(rec *PlaybackRecord) error {
	var openedAt, confirmedAt, lastReadAt interface{}
	if !rec.OpenedAt.IsZero() {
		openedAt = rec.OpenedAt.Format(time.RFC3339Nano)
	}
	if !rec.ConfirmedAt.IsZero() {
		confirmedAt = rec.ConfirmedAt.Format(time.RFC3339Nano)
	}
	if !rec.LastReadAt.IsZero() {
		lastReadAt = rec.LastReadAt.Format(time.RFC3339Nano)
	}
	_, err := d.db.Exec(`
		INSERT OR REPLACE INTO playback_states
		(path, hash, imdb_id, opened_at, confirmed_at, is_healthy, is_stopped, last_read_at, read_count, last_seek_off)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.Path, rec.Hash, rec.ImdbID,
		openedAt, confirmedAt,
		boolToInt(rec.IsHealthy),
		boolToInt(rec.IsStopped),
		lastReadAt,
		rec.ReadCount,
		rec.LastSeekOff,
	)
	return err
}

// LoadPlaybackStates loads all playback states newer than maxAge.
func (d *DB) LoadPlaybackStates(maxAge time.Duration) ([]*PlaybackRecord, error) {
	cutoff := time.Now().Add(-maxAge).Format(time.RFC3339Nano)
	rows, err := d.db.Query(`
		SELECT path, hash, imdb_id, opened_at, confirmed_at, is_healthy, is_stopped, last_read_at, read_count, last_seek_off
		FROM playback_states
		WHERE COALESCE(last_read_at, confirmed_at, opened_at) > ?`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []*PlaybackRecord
	for rows.Next() {
		rec := &PlaybackRecord{}
		var openedAt, confirmedAt, lastReadAt sql.NullString
		var isHealthy, isStopped int
		err := rows.Scan(&rec.Path, &rec.Hash, &rec.ImdbID, &openedAt, &confirmedAt, &isHealthy, &isStopped, &lastReadAt, &rec.ReadCount, &rec.LastSeekOff)
		if err != nil {
			continue
		}
		if openedAt.Valid {
			rec.OpenedAt, _ = time.Parse(time.RFC3339Nano, openedAt.String)
		}
		if confirmedAt.Valid {
			rec.ConfirmedAt, _ = time.Parse(time.RFC3339Nano, confirmedAt.String)
		}
		rec.IsHealthy = isHealthy == 1
		rec.IsStopped = isStopped == 1
		if lastReadAt.Valid {
			rec.LastReadAt, _ = time.Parse(time.RFC3339Nano, lastReadAt.String)
		}
		results = append(results, rec)
	}
	return results, rows.Err()
}

// DeletePlaybackState removes a playback state by path.
func (d *DB) DeletePlaybackState(path string) error {
	_, err := d.db.Exec("DELETE FROM playback_states WHERE path = ?", path)
	return err
}

// DeletePlaybackStateForHash retires only the removed source. A new
// file may already have saved its own playback at the same path.
func (d *DB) DeletePlaybackStateForHash(path, hash string) error {
	_, err := d.db.Exec("DELETE FROM playback_states WHERE path = ? AND hash = ?", path, hash)
	return err
}

// LoadPlaybackStateByPath returns a single playback state row regardless of age.
// The boot-time restore (restorePlaybackStates) keeps only IsHealthy rows, so a
// cleanly-stopped session's resume position is still available here for pump
// anchoring on the next open. Returns (nil, nil) when no row exists.
func (d *DB) LoadPlaybackStateByPath(path string) (*PlaybackRecord, error) {
	row := d.db.QueryRow(`
		SELECT path, hash, imdb_id, opened_at, confirmed_at, is_healthy, is_stopped, last_read_at, read_count, last_seek_off
		FROM playback_states
		WHERE path = ?`, path)

	rec := &PlaybackRecord{}
	var openedAt, confirmedAt, lastReadAt sql.NullString
	var isHealthy, isStopped int
	err := row.Scan(&rec.Path, &rec.Hash, &rec.ImdbID, &openedAt, &confirmedAt, &isHealthy, &isStopped, &lastReadAt, &rec.ReadCount, &rec.LastSeekOff)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if openedAt.Valid {
		rec.OpenedAt, _ = time.Parse(time.RFC3339Nano, openedAt.String)
	}
	if confirmedAt.Valid {
		rec.ConfirmedAt, _ = time.Parse(time.RFC3339Nano, confirmedAt.String)
	}
	rec.IsHealthy = isHealthy == 1
	rec.IsStopped = isStopped == 1
	if lastReadAt.Valid {
		rec.LastReadAt, _ = time.Parse(time.RFC3339Nano, lastReadAt.String)
	}
	return rec, nil
}

// ClearPlaybackSeekOff repairs only the tail probe the pump observed.
// A replacement or a more recent seek must keep its own position.
func (d *DB) ClearPlaybackSeekOff(path, hash string, observed int64) (bool, error) {
	result, err := d.db.Exec(`UPDATE playback_states SET last_seek_off = 0
		WHERE path = ? AND hash = ? AND last_seek_off = ?`, path, hash, observed)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n != 0, err
}

// CleanupPlaybackStates removes entries older than maxAge.
func (d *DB) CleanupPlaybackStates(maxAge time.Duration) (int, error) {
	cutoff := time.Now().Add(-maxAge).Format(time.RFC3339Nano)
	result, err := d.db.Exec("DELETE FROM playback_states WHERE COALESCE(last_read_at, confirmed_at, opened_at) < ?", cutoff)
	if err != nil {
		return 0, err
	}
	n, _ := result.RowsAffected()
	return int(n), nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
