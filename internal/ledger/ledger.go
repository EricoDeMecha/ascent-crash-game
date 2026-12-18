// Package ledger is the game's money in Postgres: a double-entry ledger, the
// player wallet the engine debits, the writer that applies the engine's
// event log, and the hash chain and round registry that let an engine
// restart without reusing a seed.
//
// Money moves in exactly two places:
//
//   - Wallet: synchronous, from the engine. Bets (debits) and refunds of bets
//     the engine rejected or aborted.
//   - Writer: asynchronous, from the JetStream event log. Payouts, refunds of
//     aborted rounds, and refunds of rounds an engine crash interrupted.
//
// Both go through the ledger_transfer function, which makes every transfer
// idempotent by key and settles each bet at most once.
package ledger

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"crashgame/internal/engine"
	"crashgame/internal/fair"
)

//go:embed schema.sql
var schema string

// Migrate creates or updates the schema. Concurrent callers are serialized
// with an advisory lock, so the engine and the ledger can both run it.
func Migrate(ctx context.Context, db *pgxpool.Pool) error {
	conn, err := db.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock(hashtext('crashgame-migrate'))"); err != nil {
		return fmt.Errorf("ledger: migrate lock: %w", err)
	}
	defer conn.Exec(context.Background(), "SELECT pg_advisory_unlock(hashtext('crashgame-migrate'))")
	if _, err := conn.Exec(ctx, schema); err != nil {
		return fmt.Errorf("ledger: migrate: %w", err)
	}
	return nil
}

// EnsureGame loads game's hash chain, creating it on first use. The chain and
// salt are fixed for the life of the game: they are what players verify
// against, so a different salt is an error, not an update.
func EnsureGame(ctx context.Context, db *pgxpool.Pool, game, salt string, chainLength int) (*fair.Chain, error) {
	load := func() (secret, commitment, storedSalt string, length int, err error) {
		err = db.QueryRow(ctx, `SELECT chain_secret, chain_length, commitment, salt FROM games WHERE game = $1`, game).
			Scan(&secret, &length, &commitment, &storedSalt)
		return
	}
	secretHex, commitment, storedSalt, length, err := load()
	if errors.Is(err, pgx.ErrNoRows) {
		// First start: make the chain. If another engine races us, its row
		// wins and we load that one.
		fresh := fair.NewChain(chainLength)
		secret, _ := fresh.Seed(uint64(chainLength))
		_, err = db.Exec(ctx, `
			INSERT INTO games (game, chain_secret, chain_length, commitment, salt)
			VALUES ($1, $2, $3, $4, $5) ON CONFLICT (game) DO NOTHING`,
			game, secret.String(), chainLength, fresh.Commitment().String(), salt)
		if err != nil {
			return nil, fmt.Errorf("ledger: create game: %w", err)
		}
		secretHex, commitment, storedSalt, length, err = load()
	}
	if err != nil {
		return nil, fmt.Errorf("ledger: load game: %w", err)
	}
	if storedSalt != salt {
		return nil, fmt.Errorf("ledger: game %q was created with a different salt; the salt cannot change", game)
	}
	secret, err := fair.ParseSeed(secretHex)
	if err != nil {
		return nil, fmt.Errorf("ledger: stored chain secret: %w", err)
	}
	chain := fair.ChainFrom(secret, length)
	if chain.Commitment().String() != commitment {
		return nil, fmt.Errorf("ledger: game %q: chain does not match its published commitment", game)
	}
	if _, err := db.Exec(ctx, `INSERT INTO accounts (id, kind) VALUES ($1, 'house') ON CONFLICT DO NOTHING`, "house:"+game); err != nil {
		return nil, fmt.Errorf("ledger: house account: %w", err)
	}
	return chain, nil
}

// NextRound is the round a (re)starting engine should play first: one past
// every round ever opened, so no seed is used twice.
func NextRound(ctx context.Context, db *pgxpool.Pool, game string) (uint64, error) {
	var n int64
	err := db.QueryRow(ctx, `SELECT COALESCE(MAX(round), 0) + 1 FROM rounds WHERE game = $1`, game).Scan(&n)
	return uint64(n), err
}

// ErrFenced means another engine has claimed the game since this one did:
// this engine has lost its lease and must stop. It matches engine.ErrStopped,
// so players are told the engine is unavailable and retry.
var ErrFenced = fmt.Errorf("ledger: another engine has taken over this game: %w", engine.ErrStopped)

// ClaimGame makes the engine holding token the game's engine, fencing out
// every engine with an older token. It waits for stakes those engines are
// debiting right now, so none lands after it returns. It returns ErrFenced if
// an engine with a newer token has claimed the game already. Tokens come from
// the lease (lease.Lease.Token); an unclaimed game has token 0.
func ClaimGame(ctx context.Context, db *pgxpool.Pool, game string, token uint64) error {
	var ok bool
	if err := db.QueryRow(ctx, `SELECT ledger_claim_game($1, $2)`, game, int64(token)).Scan(&ok); err != nil {
		return fmt.Errorf("ledger: claim game: %w", err)
	}
	if !ok {
		return ErrFenced
	}
	return nil
}

// OpenRound records that a round is opening, for the engine holding token.
// The engine calls it before the round's first event, through
// engine.Config.OpenRound. It returns ErrFenced to any other engine.
func OpenRound(ctx context.Context, db *pgxpool.Pool, game string, round, token uint64) error {
	var ok bool
	if err := db.QueryRow(ctx, `SELECT ledger_engine_open_round($1, $2, $3)`, game, int64(round), int64(token)).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return ErrFenced
	}
	return nil
}

// Balance returns a player's balance and its version. Unknown players have 0.
func Balance(ctx context.Context, db *pgxpool.Pool, userID string) (balance, version int64, err error) {
	err = db.QueryRow(ctx, `SELECT balance, version FROM accounts WHERE id = $1`, "user:"+userID).Scan(&balance, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, nil
	}
	return balance, version, err
}

// OrphanMargin is how long after a stake's debit a round must have opened
// for its closing to prove the stake was never placed. It must exceed the
// longest a bet request can take to reach the engine's round (the bus allows
// 5 seconds) by a wide margin.
const OrphanMargin = time.Minute

// Refund is a stake returned by RefundOrphans.
type Refund struct {
	UserID, BetID    string
	Amount           int64
	Status           string // ledger_transfer's: "ok", or "duplicate" if refunded meanwhile
	Balance, Version int64
}

// RefundOrphans refunds every stake older than olderThan that provably will
// never be placed (see ledger_refund_orphans in schema.sql). Stakes it
// cannot prove yet stay in Orphans' report: usually the writer is behind.
func RefundOrphans(ctx context.Context, db *pgxpool.Pool, olderThan time.Duration) ([]Refund, error) {
	rows, err := db.Query(ctx, `SELECT user_id, bet_id, amount, status, balance, version FROM ledger_refund_orphans($1::interval, $2::interval)`,
		olderThan, OrphanMargin)
	if err != nil {
		return nil, fmt.Errorf("ledger: refund orphans: %w", err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Refund, error) {
		var x Refund
		err := r.Scan(&x.UserID, &x.BetID, &x.Amount, &x.Status, &x.Balance, &x.Version)
		return x, err
	})
}

// Orphan is a stake that was debited but never placed in a round: the engine
// stopped between debiting it and recording the bet, so nobody was told the
// bet was accepted. It needs a refund.
type Orphan struct {
	Key     string
	UserID  string
	Amount  int64
	BetID   string
	Created time.Time
}

// Orphans lists stakes debited more than olderThan ago that no round claims
// and nothing settled. RefundOrphans settles those it can prove are
// orphaned; what remains here after it ran needs a look.
func Orphans(ctx context.Context, db *pgxpool.Pool, olderThan time.Duration) ([]Orphan, error) {
	rows, err := db.Query(ctx, `
		SELECT t.key, t.user_id, t.amount, COALESCE(t.bet_id, ''), t.created_at
		  FROM transfers t
		 WHERE t.kind = 'bet' AND t.round IS NULL AND t.created_at < now() - $1::interval
		   AND NOT EXISTS (SELECT 1 FROM settlements s WHERE s.user_id = t.user_id AND s.bet_id = t.bet_id)
		 ORDER BY t.id`, olderThan)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Orphan, error) {
		var o Orphan
		err := r.Scan(&o.Key, &o.UserID, &o.Amount, &o.BetID, &o.Created)
		return o, err
	})
}

// CheckInvariants verifies the books: entries sum to zero overall and per
// transfer, and every player's balance equals the sum of their entries.
func CheckInvariants(ctx context.Context, db *pgxpool.Pool) error {
	var total int64
	if err := db.QueryRow(ctx, `SELECT COALESCE(SUM(amount), 0) FROM entries`).Scan(&total); err != nil {
		return err
	}
	if total != 0 {
		return fmt.Errorf("ledger: entries sum to %d, not 0", total)
	}
	var badTransfers int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM (SELECT transfer_id FROM entries GROUP BY transfer_id HAVING SUM(amount) <> 0) x`).Scan(&badTransfers); err != nil {
		return err
	}
	if badTransfers != 0 {
		return fmt.Errorf("ledger: %d transfers do not balance", badTransfers)
	}
	var mismatched int
	err := db.QueryRow(ctx, `
		SELECT count(*) FROM accounts a
		 WHERE a.kind = 'user'
		   AND a.balance <> (SELECT COALESCE(SUM(e.amount), 0) FROM entries e WHERE e.account_id = a.id)`).Scan(&mismatched)
	if err != nil {
		return err
	}
	if mismatched != 0 {
		return fmt.Errorf("ledger: %d player balances disagree with their entries", mismatched)
	}
	return nil
}
