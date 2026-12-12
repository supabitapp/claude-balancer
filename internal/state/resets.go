package state

import (
	"context"
	"time"
)

const resetSchema = `CREATE TABLE IF NOT EXISTS account_resets (
	account_id TEXT PRIMARY KEY REFERENCES accounts(account_id) ON DELETE CASCADE,
	automatic_after_ns INTEGER NOT NULL
) STRICT, WITHOUT ROWID;`

func (s *Store) migrateAccountResets() error {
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

func (s *Store) ClaimReset(ctx context.Context, accountID string, now, until time.Time, automatic bool) (time.Time, bool, error) {
	result, err := s.db.ExecContext(ctx, `INSERT INTO account_resets (account_id, automatic_after_ns)
		SELECT account_id, ? FROM accounts WHERE account_id = ? AND (? OR (paused = 0 AND reauth = ''))
		ON CONFLICT (account_id) DO UPDATE SET automatic_after_ns = excluded.automatic_after_ns
		WHERE ? OR account_resets.automatic_after_ns <= ?`,
		encodeTime(until), accountID, !automatic, !automatic, encodeTime(now))
	if err != nil {
		return time.Time{}, false, err
	}
	rows, err := result.RowsAffected()
	if err != nil || rows == 1 {
		return until, rows == 1, err
	}
	var heldUntil int64
	err = s.db.QueryRowContext(ctx, `SELECT coalesce(max(automatic_after_ns), 0)
		FROM account_resets WHERE account_id = ?`, accountID).Scan(&heldUntil)
	return decodeTime(heldUntil), false, err
}
