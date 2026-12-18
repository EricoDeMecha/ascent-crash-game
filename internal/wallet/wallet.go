// Package wallet defines the balance store the engine debits and credits,
// plus an in-memory implementation for tests, simulation and the demo.
//
// Every operation carries an idempotency key. Applying the same key twice is
// a no-op that returns ErrDuplicate, so callers can safely retry. In
// Postgres this is a unique constraint on the ledger's key column, checked in
// the same transaction as the balance update.
package wallet

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
)

var (
	// ErrInsufficientFunds means the debit would take the balance below zero.
	// The key is not recorded, so the same key may be retried later.
	ErrInsufficientFunds = errors.New("wallet: insufficient funds")
	// ErrDuplicate means the key was already applied. Nothing changed.
	ErrDuplicate = errors.New("wallet: idempotency key already applied")
	// ErrInvalidAmount means a negative or zero amount where one is not allowed.
	ErrInvalidAmount = errors.New("wallet: invalid amount")
)

// Kind says why money moves.
type Kind string

const (
	KindDeposit Kind = "deposit" // from outside the game
	KindBet     Kind = "bet"     // stake, player → house
	KindPayout  Kind = "payout"  // winnings including the stake, house → player
	KindRefund  Kind = "refund"  // stake returned, house → player
)

// Transfer is one movement of money between a player and the house (or, for
// a deposit, the outside world). Amounts are minor units (cents).
type Transfer struct {
	Key    string // idempotency key
	Kind   Kind
	UserID string
	Amount int64
	Round  uint64 // when known
	BetID  string // for bets, payouts and refunds
}

// Change is a player's balance after a transfer. Versions only grow, so a
// consumer that sees changes out of order keeps the highest.
type Change struct {
	UserID  string
	Balance int64
	Version int64
}

// Wallet holds player balances.
type Wallet interface {
	// Debit atomically takes t.Amount from the player if the balance covers it.
	Debit(ctx context.Context, t Transfer) error
	// Credit gives t.Amount to the player.
	Credit(ctx context.Context, t Transfer) error
}

// Memory is an in-memory Wallet. It is safe for concurrent use.
type Memory struct {
	// OnChange, if set before use, is called after every balance change.
	OnChange func(Change)

	mu       sync.Mutex
	balances map[string]int64
	versions map[string]int64
	applied  map[string]struct{}
}

// NewMemory returns an empty in-memory wallet.
func NewMemory() *Memory {
	return &Memory{balances: map[string]int64{}, versions: map[string]int64{}, applied: map[string]struct{}{}}
}

// changed records a change under the lock and returns the notice to send
// after unlocking.
func (m *Memory) changed(user string) Change {
	m.versions[user]++
	return Change{UserID: user, Balance: m.balances[user], Version: m.versions[user]}
}

func (m *Memory) notify(c Change) {
	if m.OnChange != nil {
		m.OnChange(c)
	}
}

// BalanceVersion returns a balance and its version.
func (m *Memory) BalanceVersion(userID string) (balance, version int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.balances[userID], m.versions[userID]
}

// Deposit adds funds outside the game, for setting up tests and demos.
func (m *Memory) Deposit(userID string, amount int64) {
	m.mu.Lock()
	m.balances[userID] += amount
	c := m.changed(userID)
	m.mu.Unlock()
	m.notify(c)
}

// Balances returns every user's balance.
func (m *Memory) Balances() map[string]int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.balances)
}

// Balance returns userID's balance.
func (m *Memory) Balance(userID string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.balances[userID]
}

// Total returns the sum of all balances.
func (m *Memory) Total() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	var t int64
	for _, b := range m.balances {
		t += b
	}
	return t
}

// Debit implements Wallet.
func (m *Memory) Debit(_ context.Context, t Transfer) error {
	if t.Amount <= 0 {
		return fmt.Errorf("%w: debit of %d", ErrInvalidAmount, t.Amount)
	}
	m.mu.Lock()
	if _, ok := m.applied[t.Key]; ok {
		m.mu.Unlock()
		return ErrDuplicate
	}
	if m.balances[t.UserID] < t.Amount {
		m.mu.Unlock()
		return ErrInsufficientFunds
	}
	m.balances[t.UserID] -= t.Amount
	m.applied[t.Key] = struct{}{}
	c := m.changed(t.UserID)
	m.mu.Unlock()
	m.notify(c)
	return nil
}

// Credit implements Wallet.
func (m *Memory) Credit(_ context.Context, t Transfer) error {
	if t.Amount < 0 {
		return fmt.Errorf("%w: credit of %d", ErrInvalidAmount, t.Amount)
	}
	m.mu.Lock()
	if _, ok := m.applied[t.Key]; ok {
		m.mu.Unlock()
		return ErrDuplicate
	}
	m.balances[t.UserID] += t.Amount
	m.applied[t.Key] = struct{}{}
	c := m.changed(t.UserID)
	m.mu.Unlock()
	m.notify(c)
	return nil
}

// Faucet is a Memory wallet that grants every new user the same starting
// balance, when they join or at their first debit, whichever is first. It
// stands in for the real ledger in development; it must never back real
// money.
type Faucet struct {
	*Memory
	grant int64
	mu    sync.Mutex
	seen  map[string]bool
}

// NewFaucet returns a faucet wallet granting grant to each new user.
func NewFaucet(grant int64) *Faucet {
	return &Faucet{Memory: NewMemory(), grant: grant, seen: map[string]bool{}}
}

// Join grants userID the starting balance, once.
func (f *Faucet) Join(userID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.seen[userID] {
		f.seen[userID] = true
		f.Memory.Deposit(userID, f.grant)
	}
}

// Debit implements Wallet.
func (f *Faucet) Debit(ctx context.Context, t Transfer) error {
	f.Join(t.UserID)
	return f.Memory.Debit(ctx, t)
}
