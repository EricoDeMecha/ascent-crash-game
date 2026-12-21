// Package ledger is the game's money in Postgres: a double-entry ledger, the
// player wallet the engine debits, the writer that applies the engine's
// event log, and the game and round registry that let an engine restart
// without reusing a seed. The chain secret itself is the keeper's
// (internal/keeper): it is stored here only sealed.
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

// Game is a game's row: its public commitment, salt and length, and its
// chain secret sealed by the keeper's KMS. Only the keeper (internal/keeper)
// creates games and opens the sealed secret; engines need only the public
// fields (JoinGame).
type Game struct {
	Name       string
	Salt       string
	Length     int       // playable rounds
	Commitment fair.Seed // published before round 1
	Sealed     string    // the chain's last link, sealed; empty only in a legacy row
	// Plain is set only in a row from before the keeper, which kept the
	// secret in plain text. The keeper seals it (SealGame).
	Plain *fair.Seed
}

// ErrNoGame means the game has not been created yet: the keeper creates it.
var ErrNoGame = errors.New("ledger: game not created yet")

// LoadGame reads a game's row. It returns ErrNoGame if there is none.
func LoadGame(ctx context.Context, db *pgxpool.Pool, game string) (Game, error) {
	g := Game{Name: game}
	var commitment string
	var plain, sealed *string
	err := db.QueryRow(ctx, `SELECT chain_secret, chain_sealed, chain_length, commitment, salt FROM games WHERE game = $1`, game).
		Scan(&plain, &sealed, &g.Length, &commitment, &g.Salt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Game{}, ErrNoGame
	}
	if err != nil {
		return Game{}, fmt.Errorf("ledger: load game: %w", err)
	}
	if g.Commitment, err = fair.ParseSeed(commitment); err != nil {
		return Game{}, fmt.Errorf("ledger: game %q: commitment: %w", game, err)
	}
	if sealed != nil {
		g.Sealed = *sealed
	}
	if plain != nil {
		s, err := fair.ParseSeed(*plain)
		if err != nil {
			return Game{}, fmt.Errorf("ledger: game %q: stored chain secret: %w", game, err)
		}
		g.Plain = &s
	}
	if g.Sealed == "" && g.Plain == nil {
		return Game{}, fmt.Errorf("ledger: game %q has no chain secret", game)
	}
	return g, nil
}

// CreateGame stores a new game with its sealed secret. If the game exists
// already, as when two keepers race, it changes nothing: load it again.
func CreateGame(ctx context.Context, db *pgxpool.Pool, g Game) error {
	if g.Sealed == "" {
		return errors.New("ledger: create game: the secret must be sealed")
	}
	_, err := db.Exec(ctx, `
		INSERT INTO games (game, chain_sealed, chain_length, commitment, salt)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT (game) DO NOTHING`,
		g.Name, g.Sealed, g.Length, g.Commitment.String(), g.Salt)
	if err != nil {
		return fmt.Errorf("ledger: create game: %w", err)
	}
	return nil
}

// SealGame replaces a legacy row's plain-text secret with its sealed form.
// It reports false if the row no longer holds plain (another keeper sealed
// it first): load it again.
func SealGame(ctx context.Context, db *pgxpool.Pool, game string, plain fair.Seed, sealed string) (bool, error) {
	tag, err := db.Exec(ctx, `
		UPDATE games SET chain_sealed = $3, chain_secret = NULL
		 WHERE game = $1 AND chain_secret = $2 AND chain_sealed IS NULL`, game, plain.String(), sealed)
	if err != nil {
		return false, fmt.Errorf("ledger: seal game: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// JoinGame is how an engine starts: it loads the game's public fields and
// checks its salt, without touching the secret. The salt is fixed for the
// life of the game, since players verify crash points against it, so a
// different one is an error. It returns ErrNoGame until the keeper has
// created the game.
func JoinGame(ctx context.Context, db *pgxpool.Pool, game, salt string) (Game, error) {
	g, err := LoadGame(ctx, db, game)
	if err != nil {
		return Game{}, err
	}
	if g.Salt != salt {
		return Game{}, fmt.Errorf("ledger: game %q was created with a different salt; the salt cannot change", game)
	}
	if _, err := db.Exec(ctx, `INSERT INTO accounts (id, kind) VALUES ($1, 'house') ON CONFLICT DO NOTHING`, "house:"+game); err != nil {
		return Game{}, fmt.Errorf("ledger: house account: %w", err)
	}
	g.Sealed, g.Plain = "", nil // the engine has no use for them
	return g, nil
}

// ReleaseSeed asks Postgres whether the keeper may give round's seed to the
// engine holding token, and records the release if so. The status is one of
// "ok", "fenced", "not_open" or "released"; see ledger_release_seed in
// schema.sql.
func ReleaseSeed(ctx context.Context, db *pgxpool.Pool, game string, round, token uint64, holder string) (string, error) {
	var status string
	err := db.QueryRow(ctx, `SELECT ledger_release_seed($1, $2, $3, $4)`, game, int64(round), int64(token), holder).Scan(&status)
	if err != nil {
		return "", fmt.Errorf("ledger: release seed: %w", err)
	}
	return status, nil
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
