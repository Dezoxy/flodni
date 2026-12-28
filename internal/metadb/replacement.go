package metadb

import (
	"context"
	"database/sql"
	"errors"
)

// EpisodeUpdate binds an intended row to the exact row observed before filing.
// A nil Before requires the key to be unused.
type EpisodeUpdate struct {
	Before *EpisodeEntry
	After  EpisodeEntry
}

// ReplacementMarker returns an empty digest only when no operation is pending.
func (d *DB) ReplacementMarker() (string, bool, error) {
	var digest string
	var committed bool
	err := d.db.QueryRow("SELECT digest, committed FROM tv_replacement WHERE id=1").Scan(&digest, &committed)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err == nil && len(digest) != 64 {
		err = errors.New("invalid replacement marker")
	}
	return digest, committed, err
}

func (d *DB) PrepareReplacement(digest string) error {
	return d.withFullSync(func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "INSERT INTO tv_replacement (id,digest,committed) VALUES (1,?,0)", digest)
		return err
	})
}

func changedMarker(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("replacement marker changed")
	}
	return nil
}

// CommitReplacement publishes a pack and the decision about its files together.
// Taking SQLite's write lock before rechecking the rows closes the read/write gap.
func (d *DB) CommitReplacement(digest string, updates []EpisodeUpdate) error {
	return d.withFullSync(func(ctx context.Context, conn *sql.Conn) error {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if err := changedMarker(tx.Exec("UPDATE tv_replacement SET committed=1 WHERE id=1 AND digest=? AND committed=0", digest)); err != nil {
			return err
		}
		for _, u := range updates {
			key := u.After.EpisodeKey
			row, ok, err := getEpisode(tx, key)
			if err != nil {
				return err
			}
			if ok != (u.Before != nil) || ok && *row != *u.Before {
				return errors.New("replacement row changed")
			}
			if ok && *row == u.After {
				continue
			}
			if err := upsertEpisode(tx, key, u.After); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
}

func (d *DB) ClearReplacement(digest string, committed bool) error {
	return d.withFullSync(func(ctx context.Context, conn *sql.Conn) error {
		return changedMarker(conn.ExecContext(ctx, "DELETE FROM tv_replacement WHERE id=1 AND digest=? AND committed=?", digest, committed))
	})
}
