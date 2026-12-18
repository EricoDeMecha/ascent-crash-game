package ledger

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"

	"crashgame/internal/bus"
)

const (
	adminTop       = 10
	adminMaxRounds = 1000
	bigWinRounds   = 500 // big wins are searched in this many recent rounds
)

// AdminStats gathers the house's figures for one game. The audit (sums over
// every entry) is not filled in; see Audit.
func AdminStats(ctx context.Context, db *pgxpool.Pool, req bus.AdminStatsRequest) (bus.AdminStats, error) {
	s := bus.AdminStats{At: time.Now()}
	req.Rounds = min(max(req.Rounds, 0), adminMaxRounds)

	err := db.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE status = 'ended'),
		       count(*) FILTER (WHERE status = 'aborted'),
		       coalesce(sum(bets) FILTER (WHERE status = 'ended'), 0),
		       coalesce(sum(wagered) FILTER (WHERE status = 'ended'), 0),
		       coalesce(sum(paid) FILTER (WHERE status = 'ended'), 0),
		       count(*) FILTER (WHERE status = 'ended' AND ended_at > now() - interval '24 hours'),
		       count(*) FILTER (WHERE status = 'aborted' AND opened_at > now() - interval '24 hours'),
		       coalesce(sum(bets) FILTER (WHERE status = 'ended' AND ended_at > now() - interval '24 hours'), 0),
		       coalesce(sum(wagered) FILTER (WHERE status = 'ended' AND ended_at > now() - interval '24 hours'), 0),
		       coalesce(sum(paid) FILTER (WHERE status = 'ended' AND ended_at > now() - interval '24 hours'), 0)
		FROM rounds WHERE game = $1`, req.Game).Scan(
		&s.All.Rounds, &s.All.Aborted, &s.All.Bets, &s.All.Wagered, &s.All.Paid,
		&s.Day.Rounds, &s.Day.Aborted, &s.Day.Bets, &s.Day.Wagered, &s.Day.Paid)
	if err != nil {
		return s, err
	}

	rows, err := db.Query(ctx, `
		SELECT round, coalesce(ended_at, opened_at), status, coalesce(crash, 0),
		       coalesce(bets, 0), coalesce(wagered, 0), coalesce(paid, 0)
		FROM rounds WHERE game = $1 AND status IN ('ended', 'aborted')
		ORDER BY round DESC LIMIT $2`, req.Game, req.Rounds)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var r bus.AdminRound
		var round, crash int64
		if err := rows.Scan(&round, &r.EndedAt, &r.Status, &crash, &r.Bets, &r.Wagered, &r.Paid); err != nil {
			rows.Close()
			return s, err
		}
		r.Round, r.Crash = uint64(round), uint64(crash)
		s.Rounds = append(s.Rounds, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return s, err
	}

	// Deposits come from the external account's entries, which are indexed;
	// a grant is a deposit.
	const players = `
		WITH dep AS (
			SELECT t.user_id, sum(-e.amount) AS d
			FROM entries e JOIN transfers t ON t.id = e.transfer_id
			WHERE e.account_id = 'external'
			GROUP BY t.user_id
		)
		SELECT substr(a.id, 6), a.balance, coalesce(dep.d, 0)::bigint
		FROM accounts a LEFT JOIN dep ON 'user:' || dep.user_id = a.id
		WHERE a.kind = 'user'`
	err = db.QueryRow(ctx, `
		SELECT count(*), count(*) FILTER (WHERE balance < $1),
		       coalesce(sum(balance), 0)::bigint, coalesce(sum(d), 0)::bigint
		FROM (`+players+`) p(user_id, balance, d)`, req.MinBet).Scan(
		&s.Players.Total, &s.Players.Broke, &s.Players.Balances, &s.Players.Deposited)
	if err != nil {
		return s, err
	}
	for _, order := range []string{"DESC", "ASC"} {
		rows, err := db.Query(ctx, players+` ORDER BY a.balance - coalesce(dep.d, 0) `+order+`, a.id LIMIT $1`, adminTop)
		if err != nil {
			return s, err
		}
		var list []bus.AdminPlayer
		for rows.Next() {
			var p bus.AdminPlayer
			if err := rows.Scan(&p.User, &p.Balance, &p.Deposited); err != nil {
				rows.Close()
				return s, err
			}
			list = append(list, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return s, err
		}
		if order == "DESC" {
			s.Winners = list
		} else {
			s.Losers = list
		}
	}

	var latest int64
	if len(s.Rounds) > 0 {
		latest = int64(s.Rounds[0].Round)
	}
	rows, err = db.Query(ctx, `
		SELECT p.user_id, p.round, b.amount, p.amount
		FROM transfers p
		JOIN transfers b ON b.kind = 'bet' AND b.user_id = p.user_id AND b.bet_id = p.bet_id
		WHERE p.kind = 'payout' AND p.game = $1 AND p.round > $2
		ORDER BY p.amount - b.amount DESC LIMIT $3`, req.Game, latest-bigWinRounds, adminTop)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var w bus.AdminWin
		var round int64
		if err := rows.Scan(&w.User, &round, &w.Stake, &w.Payout); err != nil {
			rows.Close()
			return s, err
		}
		w.Round = uint64(round)
		s.BigWins = append(s.BigWins, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return s, err
	}

	var seq int64
	err = db.QueryRow(ctx, `
		SELECT coalesce((SELECT stream_seq FROM ledger_position WHERE consumer = 'ledger'), 0),
		       coalesce((SELECT engine_token FROM games WHERE game = $1), 0),
		       (SELECT count(*) FROM transfers WHERE kind = 'bet' AND round IS NULL AND created_at < now() - interval '1 minute')`,
		req.Game).Scan(&seq, &s.Health.EngineToken, &s.Health.Unplaced)
	s.Health.LedgerSeq = uint64(seq)
	return s, err
}

// Audit sums the house account and every entry. The second must be zero.
func Audit(ctx context.Context, db *pgxpool.Pool, game string) (bus.AdminAudit, error) {
	a := bus.AdminAudit{At: time.Now()}
	err := db.QueryRow(ctx, `
		SELECT coalesce((SELECT sum(amount) FROM entries WHERE account_id = 'house:' || $1), 0)::bigint,
		       coalesce((SELECT sum(amount) FROM entries), 0)::bigint`, game).Scan(&a.HouseAccount, &a.BooksSum)
	return a, err
}

// AdminOptions configures ServeAdmin.
type AdminOptions struct {
	// StreamLast reports the event stream's last sequence number, to show
	// how far behind the ledger is. Optional.
	StreamLast func(ctx context.Context) (uint64, error)
	Logger     *slog.Logger
}

// ServeAdmin answers the admin dashboard's requests. Answers are cached for
// a few seconds, so dashboards left open cost the database little, and the
// audit is recomputed at most once a minute.
func ServeAdmin(nc *nats.Conn, db *pgxpool.Pool, o AdminOptions) (*nats.Subscription, error) {
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	type cached struct {
		at    time.Time
		stats bus.AdminStats
	}
	var (
		mu     sync.Mutex
		cache  = map[bus.AdminStatsRequest]cached{}
		audits = map[string]bus.AdminAudit{}
	)
	sub, err := nc.QueueSubscribe(bus.SubjectAdminStats, "ledger", func(m *nats.Msg) {
		var req bus.AdminStatsRequest
		if json.Unmarshal(m.Data, &req) != nil || req.Game == "" {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			mu.Lock()
			c, hit := cache[req]
			audit, audited := audits[req.Game]
			mu.Unlock()
			if !hit || time.Since(c.at) > 3*time.Second {
				s, err := AdminStats(ctx, db, req)
				if err != nil {
					log.Warn("admin stats query failed", "err", err)
					return
				}
				if o.StreamLast != nil {
					if last, err := o.StreamLast(ctx); err == nil {
						s.Health.StreamSeq = last
					}
				}
				if !audited || time.Since(audit.At) > time.Minute {
					if a, err := Audit(ctx, db, req.Game); err == nil {
						audit = a
						mu.Lock()
						audits[req.Game] = a
						mu.Unlock()
					} else {
						log.Warn("admin audit failed", "err", err)
					}
				}
				c = cached{at: time.Now(), stats: s}
				mu.Lock()
				if len(cache) > 16 {
					clear(cache)
				}
				cache[req] = c
				mu.Unlock()
			}
			c.stats.Audit = audit
			b, _ := json.Marshal(c.stats)
			_ = m.Respond(b)
		}()
	})
	if err != nil {
		return nil, err
	}
	return sub, nc.Flush()
}
