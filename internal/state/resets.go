package state

import (
	"context"
	"time"
)

const resetSchema = `CREATE TABLE IF NOT EXISTS automatic_reset_holds (
	account_id TEXT PRIMARY KEY REFERENCES accounts(account_id) ON DELETE CASCADE,
	until_ns INTEGER NOT NULL
) STRICT, WITHOUT ROWID;`

func (s *Store) migrateAutomaticResetHolds() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(resetSchema); err != nil {
		return err
	}
	if _, err := tx.Exec("PRAGMA user_version = 11"); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) HoldAutomaticResets(ctx context.Context, accountID string, until time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO automatic_reset_holds (account_id, until_ns) VALUES (?, ?)
		ON CONFLICT (account_id) DO UPDATE SET until_ns = max(until_ns, excluded.until_ns)`,
		accountID, encodeTime(until))
	return err
}

func (s *Store) ReserveAutomaticReset(ctx context.Context, accountID string, now, until time.Time) (time.Time, bool, error) {
	result, err := s.db.ExecContext(ctx, `INSERT INTO automatic_reset_holds (account_id, until_ns)
		SELECT account_id, ? FROM accounts WHERE account_id = ? AND paused = 0 AND reauth = ''
		ON CONFLICT (account_id) DO UPDATE SET until_ns = excluded.until_ns
		WHERE automatic_reset_holds.until_ns <= ?`,
		encodeTime(until), accountID, encodeTime(now))
	if err != nil {
		return time.Time{}, false, err
	}
	rows, err := result.RowsAffected()
	if err != nil || rows == 1 {
		return until, rows == 1, err
	}
	var heldUntil int64
	err = s.db.QueryRowContext(ctx, `SELECT coalesce(max(until_ns), 0)
		FROM automatic_reset_holds WHERE account_id = ?`, accountID).Scan(&heldUntil)
	return decodeTime(heldUntil), false, err
}
