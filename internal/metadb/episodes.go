package metadb

import (
	"database/sql"
	"errors"
)

// EpisodeEntry represents a TV episode registry entry.
type EpisodeEntry struct {
	EpisodeKey   string
	QualityScore int
	Hash         string
	FilePath     string
	Source       string
	Created      int64 // unix timestamp
	// ShowIMDB is the show's id, not the episode's: it is what lets a stub be traced
	// back to TMDB when the discovery feed no longer returns the show.
	ShowIMDB string
}

// UpsertEpisode inserts or updates an episode entry.
func (d *DB) UpsertEpisode(key string, entry EpisodeEntry) error {
	return upsertEpisode(d.db, key, entry)
}

func upsertEpisode(db interface {
	Exec(string, ...any) (sql.Result, error)
}, key string, entry EpisodeEntry) error {
	_, err := db.Exec(
		`INSERT OR REPLACE INTO tv_episodes
		 (episode_key, quality_score, hash, file_path, source, created, show_imdb)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		key, entry.QualityScore, entry.Hash, entry.FilePath, entry.Source, entry.Created, entry.ShowIMDB,
	)
	return err
}

// GetEpisode returns a single episode by its key.
func (d *DB) GetEpisode(key string) (*EpisodeEntry, bool, error) {
	return getEpisode(d.db, key)
}

func getEpisode(db interface{ QueryRow(string, ...any) *sql.Row }, key string) (*EpisodeEntry, bool, error) {
	var e EpisodeEntry
	err := db.QueryRow(
		"SELECT episode_key, quality_score, hash, file_path, source, created, COALESCE(show_imdb, '') FROM tv_episodes WHERE episode_key = ?",
		key,
	).Scan(&e.EpisodeKey, &e.QualityScore, &e.Hash, &e.FilePath, &e.Source, &e.Created, &e.ShowIMDB)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return &e, true, nil
}

// DeleteEpisode deletes an episode by its key.
func (d *DB) DeleteEpisode(key string) error {
	_, err := d.db.Exec("DELETE FROM tv_episodes WHERE episode_key = ?", key)
	return err
}

// DeleteEpisodesByFilePath unregisters only episodes that still use the
// removed stub. A replacement can update the episode key concurrently.
func (d *DB) DeleteEpisodesByFilePath(path string) error {
	_, err := d.db.Exec("DELETE FROM tv_episodes WHERE file_path = ?", path)
	return err
}

// AllEpisodes returns all episode entries.
func (d *DB) AllEpisodes() ([]EpisodeEntry, error) {
	rows, err := d.db.Query(
		"SELECT episode_key, quality_score, hash, file_path, source, created, COALESCE(show_imdb, '') FROM tv_episodes",
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var entries []EpisodeEntry
	for rows.Next() {
		var e EpisodeEntry
		if err := rows.Scan(&e.EpisodeKey, &e.QualityScore, &e.Hash, &e.FilePath, &e.Source, &e.Created, &e.ShowIMDB); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}

	return entries, rows.Err()
}

// VisitEpisodePaths scans the registry once in key order. The library holds
// its publication lock across the pass. Release SQLite's single connection
// before the caller checks each page against the filesystem.
func (d *DB) VisitEpisodePaths(visit func(key, path string) error) error {
	const pageSize = 512
	type claim struct{ key, path string }
	page := make([]claim, 0, pageSize)
	query := "SELECT episode_key,file_path FROM tv_episodes ORDER BY episode_key LIMIT ?"
	args := []any{pageSize}
	for {
		rows, err := d.db.Query(query, args...)
		if err != nil {
			return err
		}
		page = page[:0]
		for rows.Next() {
			// Scanning directly into strings coerces BLOBs into apparent
			// text keys. SQLite sorts BLOBs after every text cursor, so
			// such a page could repeat forever or hide a competing key.
			var key, path any
			if err := rows.Scan(&key, &path); err != nil {
				_ = rows.Close()
				return err
			}
			k, keyOK := key.(string)
			p, pathOK := path.(string)
			if !keyOK || !pathOK {
				_ = rows.Close()
				return errors.New("non-text episode key or file path")
			}
			page = append(page, claim{k, p})
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, c := range page {
			if err := visit(c.key, c.path); err != nil {
				return err
			}
		}
		if len(page) < pageSize {
			return nil
		}
		query = "SELECT episode_key,file_path FROM tv_episodes WHERE episode_key>? ORDER BY episode_key LIMIT ?"
		args = []any{page[len(page)-1].key, pageSize}
	}
}

// EpisodesByFilePath returns all episodes that reference a given file path.
// Used for cleanup by file existence.
func (d *DB) EpisodesByFilePath(filePath string) ([]EpisodeEntry, error) {
	rows, err := d.db.Query(
		"SELECT episode_key, quality_score, hash, file_path, source, created, COALESCE(show_imdb, '') FROM tv_episodes WHERE file_path = ?",
		filePath,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var entries []EpisodeEntry
	for rows.Next() {
		var e EpisodeEntry
		if err := rows.Scan(&e.EpisodeKey, &e.QualityScore, &e.Hash, &e.FilePath, &e.Source, &e.Created, &e.ShowIMDB); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}

	return entries, rows.Err()
}
