package ledger

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"

	"crashgame/internal/bus"
	"crashgame/internal/engine"
	"crashgame/internal/fair"
	"crashgame/internal/wallet"
)

// WriterOptions configures a Writer.
type WriterOptions struct {
	Name      string        // position row name; default "ledger"
	BatchSize int           // events per transaction; default 500
	MaxWait   time.Duration // how long to wait to fill a batch; default 200ms
	OnChange  func(wallet.Change)
	Logger    *slog.Logger

	// AdoptStream lets a writer that finds ErrStreamMismatch bind to the
	// stream as it is now and apply it from its first event. Replaying is
	// safe, because every transfer is keyed, but the missing events are
	// gone: only set this once the gap has been accounted for (the orphan
	// report lists the stakes it left unplaced).
	AdoptStream bool
}

// ErrStreamMismatch means the event stream no longer continues from the
// stored position: it was deleted and created again, or the events after the
// position expired or were deleted before the ledger applied them. Payouts in
// those events cannot be recovered from the stream, so the writer stops
// rather than skip them.
var ErrStreamMismatch = errors.New("ledger: the event stream does not continue from the stored position")

// Writer applies the event stream to the ledger.
//
// It reads with an ordered consumer from the position stored in Postgres,
// and moves that position in the same transaction as the money, so every
// event is applied exactly once even across crashes. Two writers can run at
// once: the position row is locked per batch, and the loser of a race finds
// the position moved, discards its batch and catches up. That makes a hot
// standby safe.
type Writer struct {
	db     *pgxpool.Pool
	stream jetstream.Stream
	opts   WriterOptions
	log    *slog.Logger
}

// NewWriter returns a writer for stream.
func NewWriter(db *pgxpool.Pool, stream jetstream.Stream, opts WriterOptions) *Writer {
	if opts.Name == "" {
		opts.Name = "ledger"
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = 500
	}
	if opts.MaxWait <= 0 {
		opts.MaxWait = 200 * time.Millisecond
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Writer{db: db, stream: stream, opts: opts, log: opts.Logger}
}

// Position is the stream sequence of the last applied event.
func (w *Writer) Position(ctx context.Context) (uint64, error) {
	var seq int64
	err := w.db.QueryRow(ctx, `SELECT stream_seq FROM ledger_position WHERE consumer = $1`, w.opts.Name).Scan(&seq)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return uint64(seq), err
}

// Run applies events until ctx is canceled. Failures are retried from the
// stored position after a backoff; a stuck writer delays payouts but never
// loses or repeats them. The exception is ErrStreamMismatch, which Run
// returns: retrying cannot fix it.
func (w *Writer) Run(ctx context.Context) error {
	if _, err := w.db.Exec(ctx, `INSERT INTO ledger_position (consumer, stream_seq) VALUES ($1, 0) ON CONFLICT DO NOTHING`, w.opts.Name); err != nil {
		return fmt.Errorf("ledger: init position: %w", err)
	}
	backoff := 200 * time.Millisecond
	for {
		err := w.follow(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, ErrStreamMismatch) {
			return err
		}
		w.log.Error("ledger writer interrupted; resuming from stored position", "err", err, "in", backoff)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return nil
		}
		backoff = min(2*backoff, 10*time.Second)
	}
}

// follow reads from the stored position until an error.
func (w *Writer) follow(ctx context.Context) error {
	pos, err := w.bind(ctx)
	if err != nil {
		return err
	}
	cons, err := w.stream.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{
		DeliverPolicy: jetstream.DeliverByStartSequencePolicy,
		OptStartSeq:   pos + 1,
	})
	if err != nil {
		return fmt.Errorf("ledger: consumer: %w", err)
	}
	for ctx.Err() == nil {
		batch, err := cons.Fetch(w.opts.BatchSize, jetstream.FetchMaxWait(w.opts.MaxWait))
		if err != nil {
			return fmt.Errorf("ledger: fetch: %w", err)
		}
		var msgs []jetstream.Msg
		for m := range batch.Messages() {
			msgs = append(msgs, m)
		}
		if err := batch.Error(); err != nil && !errors.Is(err, jetstream.ErrNoMessages) && !errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("ledger: fetch: %w", err)
		}
		if len(msgs) == 0 {
			continue
		}
		moved, err := w.apply(ctx, msgs)
		if err != nil {
			return err
		}
		if moved {
			// Another writer applied these first. Our consumer is now behind
			// the stored position; restart from it.
			return errors.New("position moved by another writer")
		}
	}
	return ctx.Err()
}

// bind checks that the stream continues from the stored position, records
// which stream that is the first time, and returns the position.
func (w *Writer) bind(ctx context.Context) (uint64, error) {
	info, err := w.stream.Info(ctx)
	if err != nil {
		return 0, fmt.Errorf("ledger: stream info: %w", err)
	}
	created := info.Created.UTC().Truncate(time.Microsecond) // timestamptz precision
	var (
		seq   int64
		bound *time.Time
	)
	err = w.db.QueryRow(ctx, `SELECT stream_seq, stream_created FROM ledger_position WHERE consumer = $1`, w.opts.Name).Scan(&seq, &bound)
	if err != nil {
		return 0, fmt.Errorf("ledger: read position: %w", err)
	}
	pos, st := uint64(seq), info.State

	var problem string
	switch {
	case bound != nil && !bound.Equal(created):
		problem = "the stream was deleted and created again"
	case st.LastSeq < pos:
		problem = "the stream ends before the stored position"
	case st.FirstSeq > pos+1:
		problem = "events after the stored position are gone from the stream"
	}
	if problem == "" {
		if bound == nil {
			_, err := w.db.Exec(ctx, `UPDATE ledger_position SET stream_created = $2 WHERE consumer = $1 AND stream_created IS NULL`, w.opts.Name, created)
			if err != nil {
				return 0, fmt.Errorf("ledger: bind stream: %w", err)
			}
		}
		return pos, nil
	}
	if !w.opts.AdoptStream {
		return 0, fmt.Errorf("%w: %s (position %d; stream holds %d to %d); the events after the position were never applied, so check the books, then run with -adopt-stream",
			ErrStreamMismatch, problem, pos, st.FirstSeq, st.LastSeq)
	}
	from := uint64(0)
	if st.FirstSeq > 0 {
		from = st.FirstSeq - 1
	}
	tag, err := w.db.Exec(ctx, `UPDATE ledger_position SET stream_seq = $3, stream_created = $4 WHERE consumer = $1 AND stream_seq = $2`,
		w.opts.Name, seq, int64(from), created)
	if err != nil {
		return 0, fmt.Errorf("ledger: adopt stream: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return 0, errors.New("ledger: position moved while adopting the stream")
	}
	w.log.Error("adopted the event stream as it is; events after the old position were never applied",
		"problem", problem, "old_position", pos, "new_position", from)
	return from, nil
}

// apply writes one batch in one transaction. It reports moved if the stored
// position was not where this batch starts, meaning another writer got
// there first.
func (w *Writer) apply(ctx context.Context, msgs []jetstream.Msg) (moved bool, err error) {
	tx, err := w.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(context.Background())

	var stored int64
	if err := tx.QueryRow(ctx, `SELECT stream_seq FROM ledger_position WHERE consumer = $1 FOR UPDATE`, w.opts.Name).Scan(&stored); err != nil {
		return false, fmt.Errorf("ledger: lock position: %w", err)
	}
	first, err := msgs[0].Metadata()
	if err != nil {
		return false, err
	}
	if first.Sequence.Stream <= uint64(stored) {
		return true, nil
	}

	var (
		b       pgx.Batch
		changes []wallet.Change
		last    uint64
	)
	note := func(user string, status string, balance, version int64, what string) {
		switch status {
		case "ok":
			changes = append(changes, wallet.Change{UserID: user, Balance: balance, Version: version})
		case "duplicate":
		default:
			w.log.Error("ledger refused a transfer", "what", what, "user", user, "status", status)
		}
	}
	for i, m := range msgs {
		md, err := m.Metadata()
		if err != nil {
			return false, err
		}
		// Sequences in the stream are contiguous; a hole is a deleted or
		// expired event, which must not be skipped.
		if want := uint64(stored) + 1 + uint64(i); md.Sequence.Stream != want {
			return false, fmt.Errorf("%w: expected event %d, got %d", ErrStreamMismatch, want, md.Sequence.Stream)
		}
		last = md.Sequence.Stream
		game, ok := gameOf(m.Subject())
		if !ok {
			w.log.Error("event on unexpected subject; skipped", "subject", m.Subject(), "seq", last)
			continue
		}
		var env bus.Envelope
		if err := json.Unmarshal(m.Data(), &env); err != nil {
			w.log.Error("undecodable event; skipped", "seq", last, "err", err)
			continue
		}
		ev, err := env.Event()
		if err != nil {
			w.log.Error("undecodable event; skipped", "seq", last, "err", err)
			continue
		}
		w.queue(&b, game, ev, note)
	}
	b.Queue(`UPDATE ledger_position SET stream_seq = $2 WHERE consumer = $1`, w.opts.Name, int64(last))

	if err := tx.SendBatch(ctx, &b).Close(); err != nil {
		return false, fmt.Errorf("ledger: apply events: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("ledger: commit: %w", err)
	}
	if w.opts.OnChange != nil {
		for _, c := range changes {
			w.opts.OnChange(c)
		}
	}
	return false, nil
}

const transferSQL = `SELECT status, balance, version FROM ledger_transfer($1, $2, $3, $4, $5, $6, $7)`

// queue adds the SQL for one event to the batch.
func (w *Writer) queue(b *pgx.Batch, game string, ev engine.Event, note func(user, status string, balance, version int64, what string)) {
	transfer := func(key, kind, user string, amount int64, round uint64, bet string) {
		b.Queue(transferSQL, key, kind, user, amount, game, int64(round), bet).QueryRow(func(row pgx.Row) error {
			var (
				status           string
				balance, version int64
			)
			if err := row.Scan(&status, &balance, &version); err != nil {
				return err
			}
			note(user, status, balance, version, kind+" "+key)
			return nil
		})
	}

	switch e := ev.(type) {
	case engine.RoundOpened:
		// A new round means every earlier round still open was interrupted
		// by an engine crash: void them and refund their unsettled bets.
		b.Queue(`INSERT INTO rounds (game, round) VALUES ($1, $2) ON CONFLICT DO NOTHING`, game, int64(e.Round))
		b.Queue(`SELECT round, user_id, status, balance, version FROM ledger_void_rounds($1, $2)`, game, int64(e.Round)).
			Query(func(rows pgx.Rows) error {
				for rows.Next() {
					var (
						round            int64
						user, status     string
						balance, version int64
					)
					if err := rows.Scan(&round, &user, &status, &balance, &version); err != nil {
						return err
					}
					w.log.Warn("refunded bet in interrupted round", "game", game, "round", round, "user", user)
					note(user, status, balance, version, "void refund")
				}
				return rows.Err()
			})

	case engine.BetPlaced:
		// Stamp the round on the stake the wallet debited. If the round was
		// voided already (this came from an engine that has been replaced),
		// the stake is refunded.
		key := engine.DebitKey(e.Bet.UserID, e.Bet.ID)
		b.Queue(`SELECT user_id, status, balance, version FROM ledger_place_bet($1, $2, $3)`, game, int64(e.Round), key).
			Query(func(rows pgx.Rows) error {
				found := false
				for rows.Next() {
					found = true
					var (
						user, status     string
						balance, version int64
					)
					if err := rows.Scan(&user, &status, &balance, &version); err != nil {
						return err
					}
					if status != "placed" {
						w.log.Warn("bet placed in a voided round by a replaced engine; refunded", "game", game, "round", e.Round, "user", user)
						note(user, status, balance, version, "late bet refund")
					}
				}
				if !found {
					w.log.Error("bet placed with no recorded stake", "key", key)
				}
				return rows.Err()
			})

	case engine.CashedOut:
		key := "payout:" + game + ":" + strconv.FormatUint(e.Round, 10) + ":" + e.Bet.ID
		transfer(key, "payout", e.Bet.UserID, e.Bet.Payout, e.Round, e.Bet.ID)

	case engine.RoundEnded:
		b.Queue(`
			INSERT INTO rounds (game, round, status, ended_at, crash, seed, bets, wagered, paid, scheme, client_seeds)
			VALUES ($1, $2, 'ended', $3, $4, $5, $6, $7, $8, $9, $10)
			ON CONFLICT (game, round) DO UPDATE SET
				status = 'ended', ended_at = EXCLUDED.ended_at, crash = EXCLUDED.crash, seed = EXCLUDED.seed,
				bets = EXCLUDED.bets, wagered = EXCLUDED.wagered, paid = EXCLUDED.paid,
				scheme = EXCLUDED.scheme, client_seeds = EXCLUDED.client_seeds
			WHERE rounds.status <> 'void'`, // a replaced engine finishing a round its successor voided
			game, int64(e.Round), e.At, int64(e.CrashX100), e.Seed.String(), e.Bets, e.Wagered, e.Paid,
			cmp.Or(e.Scheme, fair.SchemeSalted), clientSeedsJSON(e.ClientSeeds))

	case engine.RoundAborted:
		// The engine refunded these already; the same keys make this a no-op
		// unless it crashed before finishing.
		for _, bet := range e.Refunded {
			transfer(engine.RefundKey(bet.UserID, bet.ID), "refund", bet.UserID, bet.Amount, e.Round, bet.ID)
		}
		b.Queue(`
			INSERT INTO rounds (game, round, status, ended_at) VALUES ($1, $2, 'aborted', $3)
			ON CONFLICT (game, round) DO UPDATE SET status = 'aborted', ended_at = EXCLUDED.ended_at
			WHERE rounds.status <> 'void'`,
			game, int64(e.Round), e.At)
	}
}

// gameOf extracts G from "crash.G.events".
func gameOf(subject string) (string, bool) {
	rest, ok := strings.CutPrefix(subject, "crash.")
	if !ok {
		return "", false
	}
	return strings.CutSuffix(rest, ".events")
}

// clientSeedsJSON is a round's client seeds for the rounds table: NULL for a
// salted round or one nobody bet in.
func clientSeedsJSON(seeds []fair.ClientSeed) []byte {
	if len(seeds) == 0 {
		return nil
	}
	b, _ := json.Marshal(seeds)
	return b
}
