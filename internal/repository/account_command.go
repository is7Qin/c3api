// SPDX-License-Identifier: AGPL-3.0-or-later

package repository

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"entgo.io/ent/dialect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// UnconfirmedAccountCommit is a receipt failure, not permission to replay.
type UnconfirmedAccountCommit struct{}

func (*UnconfirmedAccountCommit) Error() string {
	return "提交结果未确认，请刷新列表核实"
}

// WithAccountTx distinguishes a failed command from a lost commit receipt.
// Ordinary WithTx callers still receive the driver's original error.
func (r *Repository) WithAccountTx(ctx context.Context, fn func(TxStore) error) error {
	commit, err := r.withTx(ctx, func(tx TxStore) error {
		if err := fn(tx); err != nil {
			return err
		}
		// Cancellation is definitive while we can still choose to roll back.
		// After requesting COMMIT the same error may mean a lost receipt.
		return ctx.Err()
	})
	if !commit || err == nil || errors.Is(err, pgx.ErrTxCommitRollback) || errors.Is(err, sql.ErrTxDone) {
		return err
	}
	// A server rejection (including a deferred constraint) is definitive.
	// Connection exceptions, session termination and statement_completion_unknown are not.
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Severity != "FATAL" && pg.Severity != "PANIC" &&
		!strings.HasPrefix(pg.Code, "08") && pg.Code != "40003" {
		return err
	}
	return &UnconfirmedAccountCommit{}
}

// advanceAccountSet is the last write of a transfer or deletion. No further
// business lock may be acquired while holding this common commit fence.
func advanceAccountSet(ctx context.Context, driver dialect.Driver) error {
	var result sql.Result
	if err := driver.Exec(ctx, `UPDATE account_set_watermark SET revision = revision + 1 WHERE id = 1`, []any{}, &result); err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("account set watermark missing")
	}
	return nil
}
