package ledger

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"crashgame/internal/wallet"
)

// WalletOptions configures a Wallet.
type WalletOptions struct {
	// Grant, if positive, deposits this much for each player the first time
	// they bet: play money for development. Leave it 0 with real money.
	Grant int64
	// OnChange is called after each applied transfer, for pushing balances
	// to clients.
	OnChange func(wallet.Change)
	// Token is the fencing token of the engine using this wallet (see
	// ClaimGame). Stakes are refused with ErrFenced once a newer engine has
	// claimed the game. 0 suits a game that is never claimed.
	Token uint64
	// OnFenced is called when a stake is refused with ErrFenced, so the
	// engine can stop at once instead of waiting for its lease to expire.
	OnFenced func()
	Logger   *slog.Logger
}

// Wallet is the engine's wallet.Wallet for one game, backed by Postgres.
// Each call is one round trip to ledger_transfer and locks only the
// player's row.
type Wallet struct {
	db      *pgxpool.Pool
	game    string
	opts    WalletOptions
	granted sync.Map
}

// NewWallet returns game's wallet.
func NewWallet(db *pgxpool.Pool, game string, opts WalletOptions) *Wallet {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Wallet{db: db, game: game, opts: opts}
}

// Debit implements wallet.Wallet.
func (w *Wallet) Debit(ctx context.Context, t wallet.Transfer) error {
	if t.Kind != wallet.KindBet {
		return fmt.Errorf("ledger: debit of kind %q", t.Kind)
	}
	if w.opts.Grant > 0 {
		if err := w.grant(ctx, t.UserID); err != nil {
			return err
		}
	}
	return w.apply(ctx, t)
}

// Credit implements wallet.Wallet.
func (w *Wallet) Credit(ctx context.Context, t wallet.Transfer) error {
	if t.Kind == wallet.KindBet {
		return fmt.Errorf("ledger: credit of kind %q", t.Kind)
	}
	return w.apply(ctx, t)
}

// Deposit adds money from outside the game, idempotently by key.
func (w *Wallet) Deposit(ctx context.Context, userID string, amount int64, key string) error {
	return w.apply(ctx, wallet.Transfer{Key: key, Kind: wallet.KindDeposit, UserID: userID, Amount: amount})
}

func (w *Wallet) grant(ctx context.Context, userID string) error {
	if _, done := w.granted.Load(userID); done {
		return nil
	}
	err := GrantOnce(ctx, w.db, userID, w.opts.Grant, w.opts.OnChange)
	if err == nil {
		w.granted.Store(userID, true)
		return nil
	}
	return err
}

func (w *Wallet) apply(ctx context.Context, t wallet.Transfer) error {
	var round, bet any
	if t.Round != 0 {
		round = int64(t.Round)
	}
	if t.BetID != "" {
		bet = t.BetID
	}
	var game any
	if t.Kind != wallet.KindDeposit {
		game = w.game
	}
	var (
		status           string
		balance, version int64
	)
	var row pgx.Row
	if t.Kind == wallet.KindBet {
		row = w.db.QueryRow(ctx, `SELECT status, balance, version FROM ledger_engine_bet($1, $2, $3, $4, $5, $6)`,
			int64(w.opts.Token), t.Key, t.UserID, t.Amount, game, bet)
	} else {
		row = w.db.QueryRow(ctx, `SELECT status, balance, version FROM ledger_transfer($1, $2, $3, $4, $5, $6, $7)`,
			t.Key, string(t.Kind), t.UserID, t.Amount, game, round, bet)
	}
	err := row.Scan(&status, &balance, &version)
	if err != nil {
		return fmt.Errorf("ledger: %s %s: %w", t.Kind, t.Key, err)
	}
	switch status {
	case "ok":
		if w.opts.OnChange != nil {
			w.opts.OnChange(wallet.Change{UserID: t.UserID, Balance: balance, Version: version})
		}
		return nil
	case "duplicate":
		return wallet.ErrDuplicate
	case "insufficient_funds":
		return wallet.ErrInsufficientFunds
	case "already_settled":
		w.opts.Logger.Error("transfer refused: bet already settled", "key", t.Key, "kind", t.Kind, "user", t.UserID)
		return wallet.ErrDuplicate
	case "fenced":
		if w.opts.OnFenced != nil {
			w.opts.OnFenced()
		}
		return ErrFenced
	case "no_stake":
		return fmt.Errorf("ledger: %s %s refused: no matching stake for bet %q", t.Kind, t.Key, t.BetID)
	}
	return fmt.Errorf("ledger: unexpected transfer status %q", status)
}

// GrantOnce deposits a player's starting play money the first time it is
// called for them; later calls change nothing. The engine's wallet and the
// balance service both call it, under the same key, so a player gets it
// exactly once, when they join or bet, whichever comes first.
func GrantOnce(ctx context.Context, db *pgxpool.Pool, userID string, amount int64, onChange func(wallet.Change)) error {
	var (
		status           string
		balance, version int64
	)
	err := db.QueryRow(ctx, `SELECT status, balance, version FROM ledger_transfer($1, 'deposit', $2, $3, NULL, NULL, NULL)`,
		"grant:"+userID, userID, amount).Scan(&status, &balance, &version)
	if err != nil {
		return fmt.Errorf("ledger: grant: %w", err)
	}
	if status == "ok" && onChange != nil {
		onChange(wallet.Change{UserID: userID, Balance: balance, Version: version})
	}
	return nil
}
