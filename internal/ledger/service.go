package ledger

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"

	"crashgame/internal/bus"
	"crashgame/internal/wallet"
)

// ServeBalances answers balance requests from gateways. Ledger instances
// share the subject through a queue group, so any number can run. If grant
// is positive, a player gets that much play money the first time their
// balance is asked for, which is when they connect.
func ServeBalances(nc *nats.Conn, db *pgxpool.Pool, grant int64, log *slog.Logger) (*nats.Subscription, error) {
	if log == nil {
		log = slog.Default()
	}
	sem := make(chan struct{}, 256)
	sub, err := nc.QueueSubscribe(bus.SubjectBalanceGet, "ledger", func(m *nats.Msg) {
		var req bus.BalanceRequest
		if json.Unmarshal(m.Data, &req) != nil || req.UserID == "" {
			return
		}
		select {
		case sem <- struct{}{}:
		default:
			return // overloaded: the gateway's request times out and it moves on
		}
		go func() {
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if grant > 0 {
				if err := GrantOnce(ctx, db, req.UserID, grant, nil); err != nil {
					log.Warn("starting grant failed", "user", req.UserID, "err", err)
				}
			}
			balance, version, err := Balance(ctx, db, req.UserID)
			if err != nil {
				log.Warn("balance lookup failed", "user", req.UserID, "err", err)
				return
			}
			b, _ := json.Marshal(bus.BalanceUpdate{UserID: req.UserID, Balance: balance, Version: version})
			_ = m.Respond(b)
		}()
	})
	if err != nil {
		return nil, err
	}
	return sub, nc.Flush()
}

// PublishBalances returns an OnChange hook that announces each new balance
// on bus.SubjectBalance, where gateways pick it up for connected players.
func PublishBalances(nc *nats.Conn, log *slog.Logger) func(wallet.Change) {
	if log == nil {
		log = slog.Default()
	}
	return func(c wallet.Change) {
		b, _ := json.Marshal(bus.BalanceUpdate{UserID: c.UserID, Balance: c.Balance, Version: c.Version})
		if err := nc.Publish(bus.SubjectBalance, b); err != nil {
			log.Warn("publishing balance failed", "user", c.UserID, "err", err)
		}
	}
}

// Leaderboard ranks players by balance: the top ones, and the standing of
// users. Ranks match bus.RankBalances.
func Leaderboard(ctx context.Context, db *pgxpool.Pool, req bus.LeaderboardRequest) (bus.Leaderboard, error) {
	users := req.Users
	if users == nil {
		users = []string{}
	}
	rows, err := db.Query(ctx, `
		WITH ranked AS (
			SELECT substr(id, 6) AS u, balance, rank() OVER (ORDER BY balance DESC) AS rk, count(*) OVER () AS n
			  FROM accounts WHERE kind = 'user')
		SELECT u, balance, rk, n FROM ranked
		 WHERE rk <= $1 OR u = ANY($2)
		 ORDER BY rk, u`, req.Top, users)
	if err != nil {
		return bus.Leaderboard{}, err
	}
	defer rows.Close()
	want := make(map[string]bool, len(users))
	for _, u := range users {
		want[u] = true
	}
	lb := bus.Leaderboard{Top: []bus.Standing{}}
	for rows.Next() {
		var (
			s bus.Standing
			n int64
		)
		if err := rows.Scan(&s.UserID, &s.Balance, &s.Rank, &n); err != nil {
			return bus.Leaderboard{}, err
		}
		lb.Players = int(n)
		if len(lb.Top) < req.Top {
			lb.Top = append(lb.Top, s)
		}
		if want[s.UserID] {
			lb.Users = append(lb.Users, s)
		}
	}
	return lb, rows.Err()
}

// ServeLeaderboard answers leaderboard requests from gateways.
func ServeLeaderboard(nc *nats.Conn, db *pgxpool.Pool, log *slog.Logger) (*nats.Subscription, error) {
	if log == nil {
		log = slog.Default()
	}
	sub, err := nc.QueueSubscribe(bus.SubjectLeaderboardGet, "ledger", func(m *nats.Msg) {
		var req bus.LeaderboardRequest
		if json.Unmarshal(m.Data, &req) != nil {
			return
		}
		req.Top = min(max(req.Top, 0), 100)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			lb, err := Leaderboard(ctx, db, req)
			if err != nil {
				log.Warn("leaderboard query failed", "err", err)
				return
			}
			b, _ := json.Marshal(lb)
			_ = m.Respond(b)
		}()
	})
	if err != nil {
		return nil, err
	}
	return sub, nc.Flush()
}
