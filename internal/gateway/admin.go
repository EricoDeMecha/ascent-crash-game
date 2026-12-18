package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"crashgame/internal/bus"
	"crashgame/internal/engine"
)

// recentRounds is how many round results the gateway keeps for the admin
// dashboard: its history when there is no ledger, and since this gateway
// started.
const recentRounds = 500

// AdminLive is the live state of the game as this gateway sees it.
type AdminLive struct {
	ServerTime  int64  `json:"server_time"`
	Synced      bool   `json:"synced"`
	Instance    string `json:"instance"` // the engine instance
	Epoch       uint64 `json:"epoch"`    // the engine's lease token
	Connections int64  `json:"connections"`
	Users       int    `json:"users"` // distinct players connected here

	Round       uint64  `json:"round"`
	Phase       string  `json:"phase"`
	BettingEnds int64   `json:"betting_ends,omitempty"`
	StartedAt   int64   `json:"started_at,omitempty"`
	K           float64 `json:"k"`
	Players     int     `json:"players"`
	StillIn     int     `json:"still_in"`
	Wagered     int64   `json:"wagered"`
	Paid        int64   `json:"paid"`
	// Active is the stake still riding: what the house owes times the
	// multiplier if everyone still in cashed out now.
	Active int64 `json:"active"`
	// LargestActive is the biggest single stake still riding.
	LargestActive int64 `json:"largest_active"`

	Limits       *engine.Limits   `json:"limits,omitempty"`
	RoundLossCap int64            `json:"round_loss_cap"` // 0: no cap
	Recent       []bus.AdminRound `json:"recent"`         // oldest first
}

// adminLive builds AdminLive. It runs on the hub goroutine.
func (g *Gateway) adminLive() AdminLive {
	st := &g.st
	phase, _ := st.phase.MarshalText()
	a := AdminLive{
		ServerTime:  ms(g.cfg.Now()),
		Synced:      st.synced,
		Instance:    st.instance,
		Epoch:       g.epoch,
		Connections: g.conns.Load(),
		Users:       len(g.byUser),
		Round:       st.round,
		Phase:       string(phase),
		BettingEnds: ms(st.bettingEnds),
		StartedAt:   ms(st.startedAt),
		K:           st.k,
		Players:     st.players,
		Wagered:     st.wagered,
		Paid:        st.paid,
		Recent:      append([]bus.AdminRound{}, g.recent...),
	}
	if st.limits.MaxBet > 0 {
		l := st.limits
		a.Limits = &l
	}
	for _, b := range st.bets {
		if b.Status == engine.BetActive {
			a.StillIn++
			a.Active += b.Amount
			a.LargestActive = max(a.LargestActive, b.Amount)
		}
	}
	return a
}

// recordRound keeps a finished round for the dashboard. It runs on the hub
// goroutine, for replayed events too, so it skips rounds it already has.
func (g *Gateway) recordRound(r bus.AdminRound) {
	if n := len(g.recent); n > 0 && g.recent[n-1].Round >= r.Round {
		return
	}
	g.recent = append(g.recent, r)
	if n := len(g.recent); n > recentRounds {
		g.recent = append(g.recent[:0], g.recent[n-recentRounds:]...)
	}
}

// AdminLive asks the hub for the live state.
func (g *Gateway) AdminLive(ctx context.Context) (AdminLive, error) {
	reply := make(chan AdminLive, 1)
	select {
	case g.adminReqs <- reply:
	case <-g.done:
		return AdminLive{}, errors.New("gateway: stopped")
	case <-ctx.Done():
		return AdminLive{}, ctx.Err()
	}
	select {
	case a := <-reply:
		return a, nil
	case <-ctx.Done():
		return AdminLive{}, ctx.Err()
	}
}

// AdminOptions configures AdminHandler.
type AdminOptions struct {
	// Token is the shared secret the dashboard sends as a bearer token.
	// Required: an empty token refuses every request.
	Token string
	// RoundLossCap is the game's per-round loss cap (game.max_round_loss),
	// to show exposure against it.
	RoundLossCap int64
	// Stats fetches the ledger's figures; nil when there is no ledger.
	Stats func(ctx context.Context, req bus.AdminStatsRequest) (bus.AdminStats, error)
}

// AdminHandler serves the dashboard's API under /admin/api/:
//
//	GET /admin/api/live   AdminLive, from this gateway
//	GET /admin/api/stats  bus.AdminStats, from the ledger; 503 without one
//
// Every request needs "Authorization: Bearer <token>".
func (g *Gateway) AdminHandler(o AdminOptions) http.Handler {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	fail := func(w http.ResponseWriter, status int, code, msg string) {
		reply(w, status, map[string]string{"error": code, "message": msg})
	}
	mux.HandleFunc("GET /admin/api/live", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		a, err := g.AdminLive(ctx)
		if err != nil {
			fail(w, http.StatusServiceUnavailable, "unavailable", err.Error())
			return
		}
		a.RoundLossCap = o.RoundLossCap
		reply(w, http.StatusOK, a)
	})
	mux.HandleFunc("GET /admin/api/stats", func(w http.ResponseWriter, r *http.Request) {
		if o.Stats == nil {
			fail(w, http.StatusServiceUnavailable, "no_ledger", "this gateway has no ledger to ask")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		req := bus.AdminStatsRequest{Rounds: 300, MinBet: engine.DefaultRoundConfig().MinBet}
		if a, err := g.AdminLive(ctx); err == nil && a.Limits != nil {
			req.MinBet = a.Limits.MinBet
		}
		s, err := o.Stats(ctx, req)
		var be *bus.Error
		switch {
		case errors.As(err, &be) && be.Code == bus.CodeUnavailable:
			fail(w, http.StatusServiceUnavailable, "no_ledger", "no ledger is running: balances are in memory")
		case err != nil:
			fail(w, http.StatusGatewayTimeout, "timeout", err.Error())
		default:
			reply(w, http.StatusOK, s)
		}
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if o.Token == "" || !ok || subtle.ConstantTimeCompare([]byte(got), []byte(o.Token)) != 1 {
			fail(w, http.StatusUnauthorized, "unauthorized", "a valid admin token is required")
			return
		}
		mux.ServeHTTP(w, r)
	})
}
