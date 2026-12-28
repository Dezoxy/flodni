package metadb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
)

// ColdReleases returns the releases that opted out of automatic warming.
func (d *DB) ColdReleases() ([]string, error) {
	rows, err := d.db.Query("SELECT hash FROM cold_releases")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var hashes []string
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return nil, err
		}
		hashes = append(hashes, hash)
	}
	return hashes, rows.Err()
}

// SetColdRelease persists a cold override or clears it to restore normal warming.
// The library supplies the canonical hash and serializes changes to that release.
func (d *DB) SetColdRelease(hash string, cold bool) error {
	return d.withFullSync(func(ctx context.Context, conn *sql.Conn) error {
		if cold {
			_, err := conn.ExecContext(ctx, "INSERT INTO cold_releases (hash) VALUES (?) ON CONFLICT(hash) DO NOTHING", hash)
			return err
		}
		_, err := conn.ExecContext(ctx, "DELETE FROM cold_releases WHERE hash = ?", hash)
		return err
	})
}

func (d *DB) withFullSync(write func(context.Context, *sql.Conn) error) error {
	ctx := context.Background()
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }() // return or discard the pinned connection

	var syncMode int
	if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&syncMode); err != nil {
		return err
	}
	const syncFull = 2
	if syncMode < syncFull {
		// In WAL mode NORMAL can lose a committed write on power loss even
		// after the subsequently exposed stub has been fsynced. Use FULL for
		// this write and restore the connection before reusing it.
		defer func() {
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA synchronous = %d", syncMode)); err != nil {
				d.logger.Error("cannot restore SQLite synchronous setting after a durable write", "err", err)
				// Discard this connection without reporting a committed
				// change as failed to its in-memory caller.
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			}
		}()
		if _, err := conn.ExecContext(ctx, "PRAGMA synchronous = FULL"); err != nil {
			return err
		}
	}
	return write(ctx, conn)
}
