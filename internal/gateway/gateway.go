// Package gateway is the WebSocket edge: it holds client connections, forwards
// their bets and cash-outs to the engine over the bus, and fans the engine's
// events out to every client.
//
// Gateways are stateless apart from a mirror of the current round that they
// rebuild from an engine snapshot, so they scale horizontally: run as many as
// connection count needs, behind a plain L4 load balancer.
//
// One hub goroutine (Run) owns the mirror and the set of connections, so none
// of it needs locks. Each connection has a reader goroutine, a writer
// goroutine and a bounded send queue. A client that cannot keep up is
// disconnected rather than allowed to slow the hub for everyone.
package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"crashgame/internal/bus"
	"crashgame/internal/engine"
	"crashgame/internal/fair"
)

// Engine is what the gateway needs from the engine. *bus.Client implements it.
type Engine interface {
	PlaceBet(ctx context.Context, req engine.BetRequest) (engine.Bet, error)
	Cashout(ctx context.Context, userID, betID string) (engine.Bet, error)
	Snapshot(ctx context.Context) (bus.SnapshotReply, error)
	Balance(ctx context.Context, userID string) (bus.BalanceUpdate, error)
	Leaderboard(ctx context.Context, req bus.LeaderboardRequest) (bus.Leaderboard, error)
}

// Authenticator turns an upgrade request into a user id.
type Authenticator interface {
	Authenticate(r *http.Request) (userID string, err error)
}

// AuthFunc adapts a function to Authenticator.
type AuthFunc func(r *http.Request) (string, error)

// Authenticate implements Authenticator.
func (f AuthFunc) Authenticate(r *http.Request) (string, error) { return f(r) }

var (
	validName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
	validID   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// DevAuth trusts the ?user= query parameter. Anyone can claim any name, so it
// is for local development only.
var DevAuth = AuthFunc(func(r *http.Request) (string, error) {
	u := r.URL.Query().Get("user")
	if !validName.MatchString(u) {
		return "", errors.New("user must be 1–32 letters, digits, '-' or '_'")
	}
	return u, nil
})

// Config tunes a Gateway. Zero values take the defaults in brackets.
type Config struct {
	Auth           Authenticator // required
	OriginPatterns []string      // extra browser origins allowed [same origin only]
	FlushInterval  time.Duration // how often bet and cash-out feeds go out [100ms]
	FeedSize       int           // largest entries per feed message [20]
	SendBuffer     int           // queued messages per connection before it is dropped [256]
	ReadLimit      int64         // largest client message in bytes [4096]
	RatePerSecond  float64       // client messages per second [10]
	RateBurst      float64       // burst allowance [20]
	MaxInFlight    int           // concurrent requests per connection [4]
	RequestTimeout time.Duration // per request to the engine [5s]
	PingInterval   time.Duration // keepalive [25s]
	// LeaderboardInterval is how often clients get the standings; negative
	// turns them off [3s]. LeaderboardSize is how many top players [10].
	LeaderboardInterval time.Duration
	LeaderboardSize     int
	Logger              *slog.Logger
	Now                 func() time.Time
}

const (
	historyLen   = 20
	maxBuffered  = 100_000 // events held while waiting for a snapshot
	writeTimeout = 10 * time.Second
)

// Gateway serves WebSocket clients. Mount it as an http.Handler, call Run,
// and pass HandleEnvelope to bus.Client.Subscribe.
type Gateway struct {
	cfg Config
	eng Engine
	log *slog.Logger

	events     chan bus.Envelope
	balances   chan bus.BalanceUpdate
	syncs      chan bus.SnapshotReply
	boards     chan bus.Leaderboard
	adminReqs  chan chan AdminLive
	register   chan *client
	unregister chan *client
	done       chan struct{}
	conns      atomic.Int64

	// Owned by the hub goroutine.
	clients   map[*client]struct{}
	byUser    map[string]map[*client]struct{}
	st        state
	resyncing bool
	// epoch is the newest engine epoch seen. Events and snapshots from an
	// older one come from an engine that has been replaced but has not
	// noticed yet, and are dropped.
	epoch     uint64
	staleFrom string // instance last reported as stale, to log it once
	buffer    []bus.Envelope
	newBets   []feedItem
	newCash   []feedItem
	recent    []bus.AdminRound // finished rounds, oldest first, for the admin dashboard
}

// state mirrors the engine's current round.
type state struct {
	synced      bool
	instance    string
	seq         uint64
	round       uint64
	phase       engine.Phase
	seedHash    fair.Seed
	bettingEnds time.Time
	startedAt   time.Time
	k           float64
	limits      engine.Limits
	bets        map[string]engine.Bet // by user
	players     int
	wagered     int64
	cashed      int
	paid        int64
	history     []roundResult
}

// New returns a Gateway that talks to eng.
func New(cfg Config, eng Engine) (*Gateway, error) {
	if cfg.Auth == nil {
		return nil, errors.New("gateway: an Authenticator is required")
	}
	if eng == nil {
		return nil, errors.New("gateway: an Engine is required")
	}
	def := func(v *time.Duration, d time.Duration) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&cfg.FlushInterval, 100*time.Millisecond)
	def(&cfg.RequestTimeout, 5*time.Second)
	def(&cfg.PingInterval, 25*time.Second)
	if cfg.LeaderboardInterval == 0 {
		cfg.LeaderboardInterval = 3 * time.Second
	}
	if cfg.LeaderboardSize <= 0 {
		cfg.LeaderboardSize = 10
	}
	if cfg.FeedSize <= 0 {
		cfg.FeedSize = 20
	}
	if cfg.SendBuffer <= 0 {
		cfg.SendBuffer = 256
	}
	if cfg.ReadLimit <= 0 {
		cfg.ReadLimit = 4096
	}
	if cfg.RatePerSecond <= 0 {
		cfg.RatePerSecond = 10
	}
	if cfg.RateBurst <= 0 {
		cfg.RateBurst = 20
	}
	if cfg.MaxInFlight <= 0 {
		cfg.MaxInFlight = 4
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Gateway{
		cfg:        cfg,
		eng:        eng,
		log:        cfg.Logger,
		events:     make(chan bus.Envelope, 4096),
		balances:   make(chan bus.BalanceUpdate, 4096),
		syncs:      make(chan bus.SnapshotReply),
		boards:     make(chan bus.Leaderboard),
		adminReqs:  make(chan chan AdminLive),
		register:   make(chan *client),
		unregister: make(chan *client),
		done:       make(chan struct{}),
		clients:    map[*client]struct{}{},
		byUser:     map[string]map[*client]struct{}{},
	}, nil
}

// Connections is the number of open client connections.
func (g *Gateway) Connections() int64 { return g.conns.Load() }

// HandleEnvelope feeds one engine event to the gateway. It blocks while the
// hub is busy, which pushes back on the NATS subscription; if that overflows,
// NATS drops messages and the gateway resyncs.
func (g *Gateway) HandleEnvelope(env bus.Envelope) {
	select {
	case g.events <- env:
	case <-g.done:
	}
}

// HandleBalance feeds one balance change to the gateway, which passes it to
// the player's connections, if any. Pass it to bus.Client.SubscribeBalances.
func (g *Gateway) HandleBalance(b bus.BalanceUpdate) {
	select {
	case g.balances <- b:
	case <-g.done:
	}
}

// Run is the hub. It returns when ctx is canceled, after closing every client.
func (g *Gateway) Run(ctx context.Context) error {
	defer close(g.done)
	g.resync(ctx)
	tick := time.NewTicker(g.cfg.FlushInterval)
	defer tick.Stop()
	var boardTick <-chan time.Time
	if g.cfg.LeaderboardInterval > 0 {
		t := time.NewTicker(g.cfg.LeaderboardInterval)
		defer t.Stop()
		boardTick = t.C
	}
	fetchingBoard := false
	for {
		select {
		case <-ctx.Done():
			for c := range g.clients {
				c.kick(websocket.StatusGoingAway, "server shutting down")
			}
			return ctx.Err()
		case env := <-g.events:
			g.onEnvelope(ctx, env)
		case b := <-g.balances:
			g.toUser(b.UserID, balanceMsg{Type: "balance", Balance: b.Balance, Version: b.Version})
		case snap := <-g.syncs:
			g.onSnapshot(ctx, snap)
		case c := <-g.register:
			g.add(c)
		case c := <-g.unregister:
			g.remove(c)
		case <-tick.C:
			g.flush()
		case <-boardTick:
			if !fetchingBoard && len(g.byUser) > 0 {
				fetchingBoard = true
				g.fetchLeaderboard(ctx)
			}
		case lb := <-g.boards:
			fetchingBoard = false
			g.sendLeaderboard(lb)
		case reply := <-g.adminReqs:
			reply <- g.adminLive()
		}
	}
}

// fetchLeaderboard asks for the standings of the top players and of every
// player connected here, in the background; the result comes back on boards.
// The hub always reads boards, so exactly one result arrives per fetch.
func (g *Gateway) fetchLeaderboard(ctx context.Context) {
	users := make([]string, 0, len(g.byUser))
	for u := range g.byUser {
		users = append(users, u)
	}
	go func() {
		rctx, cancel := context.WithTimeout(ctx, g.cfg.RequestTimeout)
		defer cancel()
		lb, err := g.eng.Leaderboard(rctx, bus.LeaderboardRequest{Top: g.cfg.LeaderboardSize, Users: users})
		if err != nil && ctx.Err() == nil {
			g.log.Debug("leaderboard fetch failed", "err", err)
		}
		select {
		case g.boards <- lb: // an empty board on error just clears the flag
		case <-ctx.Done():
		}
	}()
}

// sendLeaderboard gives every client the top players and its own place.
func (g *Gateway) sendLeaderboard(lb bus.Leaderboard) {
	if lb.Players == 0 {
		return
	}
	mine := make(map[string]bus.Standing, len(lb.Users))
	for _, s := range lb.Users {
		mine[s.UserID] = s
	}
	for user, conns := range g.byUser {
		msg := leaderboardMsg{Type: "leaderboard", Players: lb.Players, Top: lb.Top}
		if s, ok := mine[user]; ok {
			msg.You = &s
		}
		b, err := json.Marshal(msg)
		if err != nil {
			continue
		}
		for c := range conns {
			g.sendTo(c, b)
		}
	}
}

// ---------------------------------------------------------------- the mirror

// resync drops the mirror and fetches a snapshot in the background. Events
// that arrive meanwhile are buffered and replayed on top of it.
func (g *Gateway) resync(ctx context.Context) { g.resyncAfter(ctx, 0) }

func (g *Gateway) resyncAfter(ctx context.Context, delay time.Duration) {
	g.st.synced = false
	g.buffer = g.buffer[:0]
	if g.resyncing {
		return
	}
	g.resyncing = true
	go func() {
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return
			}
		}
		backoff := 100 * time.Millisecond
		for {
			snap, err := g.eng.Snapshot(ctx)
			if err == nil {
				select {
				case g.syncs <- snap:
				case <-ctx.Done():
				}
				return
			}
			if ctx.Err() != nil {
				return
			}
			g.log.Warn("engine snapshot failed; retrying", "err", err, "in", backoff)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return
			}
			backoff = min(backoff*2, 5*time.Second)
		}
	}()
}

// stale reports whether env comes from an engine older than the newest seen,
// and otherwise notes its epoch.
func (g *Gateway) stale(env bus.Envelope) bool {
	if env.Epoch < g.epoch {
		if env.Instance != g.staleFrom {
			g.staleFrom = env.Instance
			g.log.Warn("ignoring events from a replaced engine", "instance", env.Instance, "epoch", env.Epoch, "current", g.epoch)
		}
		return true
	}
	g.epoch = env.Epoch
	return false
}

func (g *Gateway) onEnvelope(ctx context.Context, env bus.Envelope) {
	if g.stale(env) {
		return
	}
	if !g.st.synced {
		if len(g.buffer) < maxBuffered {
			g.buffer = append(g.buffer, env)
		}
		return
	}
	if env.Instance == g.st.instance && env.Seq <= g.st.seq {
		return // duplicate or late
	}
	if env.Instance != g.st.instance || env.Seq != g.st.seq+1 {
		g.log.Warn("event stream gap; resyncing", "have", g.st.seq, "got", env.Seq, "instance", env.Instance)
		g.resync(ctx)
		g.buffer = append(g.buffer, env)
		return
	}
	g.applyEnvelope(ctx, env, true)
}

// applyEnvelope decodes and applies one in-order envelope. It reports false
// if the envelope was unusable, in which case a resync has started.
func (g *Gateway) applyEnvelope(ctx context.Context, env bus.Envelope, emit bool) bool {
	ev, err := env.Event()
	if err != nil {
		g.log.Error("undecodable event; resyncing", "seq", env.Seq, "err", err)
		g.resync(ctx)
		return false
	}
	g.st.seq = env.Seq
	g.apply(ev, emit)
	return true
}

func (g *Gateway) onSnapshot(ctx context.Context, rep bus.SnapshotReply) {
	g.resyncing = false
	if rep.Epoch < g.epoch {
		// A replaced engine answered before it noticed; its successor will
		// be serving shortly.
		g.log.Warn("snapshot from a replaced engine; retrying", "instance", rep.Instance, "epoch", rep.Epoch, "current", g.epoch)
		g.resyncAfter(ctx, 200*time.Millisecond)
		return
	}
	g.epoch = rep.Epoch
	s := rep.Snapshot
	st := state{
		synced:      true,
		instance:    rep.Instance,
		seq:         s.Seq,
		round:       s.Round,
		phase:       s.Phase,
		seedHash:    s.SeedHash,
		bettingEnds: s.BettingEnds,
		startedAt:   s.StartedAt,
		k:           s.K,
		limits:      s.Limits,
		bets:        make(map[string]engine.Bet, len(s.Bets)),
	}
	for _, b := range s.Bets {
		st.bets[b.UserID] = b
		st.players++
		st.wagered += b.Amount
		if b.Status == engine.BetCashedOut {
			st.cashed++
			st.paid += b.Payout
		}
	}
	for _, h := range s.History {
		st.history = append(st.history, roundResult{Round: h.Round, Crash: h.CrashX100, Seed: h.Seed.String()})
	}
	g.st = st
	g.newBets, g.newCash = g.newBets[:0], g.newCash[:0]

	// Replay what arrived while we waited, quietly: clients get the result
	// as one state message below. A gap here means events were lost before
	// the snapshot caught up; drop them all and take a fresh snapshot.
	buffered := g.buffer
	g.buffer = nil
	slices.SortStableFunc(buffered, func(a, b bus.Envelope) int { return cmp.Compare(a.Seq, b.Seq) })
	for _, env := range buffered {
		if env.Epoch < g.epoch || env.Instance == g.st.instance && env.Seq <= g.st.seq {
			continue
		}
		if env.Instance != g.st.instance || env.Seq != g.st.seq+1 || !g.applyEnvelope(ctx, env, false) {
			g.resync(ctx)
			return
		}
	}
	g.log.Info("synced with engine", "instance", g.st.instance, "seq", g.st.seq, "round", g.st.round)
	for c := range g.clients {
		g.sendTo(c, g.stateFor(c.user, "state"))
	}
}

// apply updates the mirror with one event and, when emit is set, tells the
// clients. Feeds are flushed before phase changes so that clients see bets
// before the start and cash-outs before the crash.
func (g *Gateway) apply(ev engine.Event, emit bool) {
	st := &g.st
	switch e := ev.(type) {
	case engine.RoundOpened:
		if emit {
			g.flush()
		}
		*st = state{
			synced:      true,
			instance:    st.instance,
			seq:         st.seq,
			round:       e.Round,
			phase:       engine.PhaseBetting,
			seedHash:    e.SeedHash,
			bettingEnds: e.BettingEnds,
			k:           st.k,
			limits:      st.limits,
			bets:        map[string]engine.Bet{},
			history:     st.history,
		}
		if emit {
			g.broadcast(roundOpenedMsg{Type: "round_opened", Round: e.Round, BettingEnds: ms(e.BettingEnds), SeedHash: e.SeedHash.String()})
		}

	case engine.BetPlaced:
		st.bets[e.Bet.UserID] = e.Bet
		st.players++
		st.wagered += e.Bet.Amount
		if emit {
			g.newBets = g.pushFeed(g.newBets, feedItem{User: e.Bet.UserID, Amount: e.Bet.Amount}, byAmount)
			g.toUser(e.Bet.UserID, betUpdateMsg{Type: "bet_update", Bet: toClientBet(e.Bet)})
		}

	case engine.RoundStarted:
		if emit {
			g.flush()
		}
		st.phase, st.startedAt, st.k = engine.PhaseRunning, e.At, e.K
		if emit {
			g.broadcast(roundStartedMsg{Type: "round_started", Round: e.Round, StartedAt: ms(e.At), K: e.K})
		}

	case engine.CashedOut:
		st.bets[e.Bet.UserID] = e.Bet
		st.cashed++
		st.paid += e.Bet.Payout
		if emit {
			item := feedItem{User: e.Bet.UserID, Amount: e.Bet.Amount, Cashout: e.Bet.CashoutX100, Payout: e.Bet.Payout}
			g.newCash = g.pushFeed(g.newCash, item, byPayout)
			g.toUser(e.Bet.UserID, betUpdateMsg{Type: "bet_update", Bet: toClientBet(e.Bet)})
		}

	case engine.RoundEnded:
		if emit {
			g.flush()
		}
		st.phase = engine.PhaseEnded
		g.recordRound(bus.AdminRound{Round: e.Round, EndedAt: e.At, Status: "ended", Crash: e.CrashX100, Bets: int64(e.Bets), Wagered: e.Wagered, Paid: e.Paid})
		st.history = append(st.history, roundResult{Round: e.Round, Crash: e.CrashX100, Seed: e.Seed.String()})
		if n := len(st.history); n > historyLen {
			st.history = slices.Delete(st.history, 0, n-historyLen)
		}
		for user, b := range st.bets {
			if b.Status == engine.BetActive {
				b.Status = engine.BetLost
				st.bets[user] = b
				if emit {
					g.toUser(user, betUpdateMsg{Type: "bet_update", Bet: toClientBet(b)})
				}
			}
		}
		if emit {
			g.broadcast(roundEndedMsg{Type: "round_ended", Round: e.Round, Crash: e.CrashX100, End: e.EndX100, Seed: e.Seed.String()})
		}

	case engine.RoundAborted:
		st.phase = engine.PhaseEnded
		g.recordRound(bus.AdminRound{Round: e.Round, EndedAt: e.At, Status: "aborted", Bets: int64(len(e.Refunded))})
		for _, b := range e.Refunded {
			st.bets[b.UserID] = b
			if emit {
				g.toUser(b.UserID, betUpdateMsg{Type: "bet_update", Bet: toClientBet(b)})
			}
		}
		if emit {
			g.broadcast(roundAbortedMsg{Type: "round_aborted", Round: e.Round})
		}
	}
}

func byAmount(it feedItem) int64 { return it.Amount }
func byPayout(it feedItem) int64 { return it.Payout }

// pushFeed adds an item, keeping memory bounded to a few times FeedSize by
// trimming to the largest entries.
func (g *Gateway) pushFeed(items []feedItem, it feedItem, key func(feedItem) int64) []feedItem {
	items = append(items, it)
	if len(items) >= 4*g.cfg.FeedSize {
		items = topN(items, g.cfg.FeedSize, key)
	}
	return items
}

func topN(items []feedItem, n int, key func(feedItem) int64) []feedItem {
	slices.SortFunc(items, func(a, b feedItem) int { return cmp.Compare(key(b), key(a)) })
	return items[:min(n, len(items))]
}

func (g *Gateway) flush() {
	if len(g.newBets) > 0 {
		g.broadcast(feedMsg{Type: "bets", Round: g.st.round, Count: g.st.players, Total: g.st.wagered,
			Recent: topN(g.newBets, g.cfg.FeedSize, byAmount)})
		g.newBets = g.newBets[:0]
	}
	if len(g.newCash) > 0 {
		g.broadcast(feedMsg{Type: "cashouts", Round: g.st.round, Count: g.st.cashed, Total: g.st.paid,
			Recent: topN(g.newCash, g.cfg.FeedSize, byPayout)})
		g.newCash = g.newCash[:0]
	}
}

func (g *Gateway) stateFor(user, typ string) []byte {
	st := &g.st
	m := stateMsg{
		Type:       typ,
		User:       user,
		ServerTime: ms(g.cfg.Now()),
		Synced:     st.synced,
		History:    append([]roundResult{}, st.history...),
	}
	if st.synced {
		phase, _ := st.phase.MarshalText()
		m.Round = st.round
		m.Phase = string(phase)
		m.SeedHash = st.seedHash.String()
		m.BettingEnds = ms(st.bettingEnds)
		m.StartedAt = ms(st.startedAt)
		m.K = st.k
		if st.limits.MaxBet > 0 {
			m.Limits = &st.limits
		}
		m.Players, m.Wagered, m.CashedOut, m.Paid = st.players, st.wagered, st.cashed, st.paid
		if b, ok := st.bets[user]; ok {
			m.YourBet = toClientBet(b)
		}
	}
	b, _ := json.Marshal(m)
	return b
}

// ------------------------------------------------------------------ fan-out

func (g *Gateway) add(c *client) {
	g.clients[c] = struct{}{}
	if g.byUser[c.user] == nil {
		g.byUser[c.user] = map[*client]struct{}{}
	}
	g.byUser[c.user][c] = struct{}{}
	g.conns.Add(1)
	g.sendTo(c, g.stateFor(c.user, "hello"))
	// The balance comes from the ledger, which may be starting or restarting:
	// keep asking while the player is connected.
	go func() {
		backoff := 200 * time.Millisecond
		for {
			ctx, cancel := context.WithTimeout(c.ctx, g.cfg.RequestTimeout)
			b, err := g.eng.Balance(ctx, c.user)
			cancel()
			if err == nil {
				g.reply(c, balanceMsg{Type: "balance", Balance: b.Balance, Version: b.Version})
				return
			}
			g.log.Debug("balance lookup on connect failed; retrying", "user", c.user, "err", err, "in", backoff)
			select {
			case <-time.After(backoff):
			case <-c.ctx.Done():
				return
			}
			backoff = min(2*backoff, 5*time.Second)
		}
	}()
}

func (g *Gateway) remove(c *client) {
	if _, ok := g.clients[c]; !ok {
		return
	}
	delete(g.clients, c)
	delete(g.byUser[c.user], c)
	if len(g.byUser[c.user]) == 0 {
		delete(g.byUser, c.user)
	}
	g.conns.Add(-1)
}

// broadcast encodes once and queues the same bytes for every client.
func (g *Gateway) broadcast(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		g.log.Error("encoding broadcast failed", "err", err)
		return
	}
	for c := range g.clients {
		g.sendTo(c, b)
	}
}

func (g *Gateway) toUser(user string, v any) {
	conns := g.byUser[user]
	if len(conns) == 0 {
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	for c := range conns {
		g.sendTo(c, b)
	}
}

// sendTo never blocks the hub: a client whose queue is full is dropped.
func (g *Gateway) sendTo(c *client, b []byte) {
	select {
	case c.send <- b:
	default:
		c.kick(websocket.StatusPolicyViolation, "slow consumer")
		g.remove(c)
	}
}

// --------------------------------------------------------------- connections

type client struct {
	user     string
	send     chan []byte
	inflight chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	once     sync.Once
	code     websocket.StatusCode
	reason   string

	// Rate limiter, touched only by the reader goroutine.
	tokens float64
	last   time.Time
}

func (c *client) kick(code websocket.StatusCode, reason string) {
	c.once.Do(func() {
		c.code, c.reason = code, reason
		c.cancel()
	})
}

func (c *client) allow(now time.Time, rate, burst float64) bool {
	c.tokens = min(burst, c.tokens+now.Sub(c.last).Seconds()*rate)
	c.last = now
	if c.tokens < 1 {
		return false
	}
	c.tokens--
	return true
}

// ServeHTTP upgrades an authenticated request to a WebSocket and serves it.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	user, err := g.cfg.Auth.Authenticate(r)
	if err != nil {
		http.Error(w, "unauthorized: "+err.Error(), http.StatusUnauthorized)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: g.cfg.OriginPatterns})
	if err != nil {
		return // Accept has written the error response
	}
	ws.SetReadLimit(g.cfg.ReadLimit)

	ctx, cancel := context.WithCancel(context.Background())
	c := &client{
		user:     user,
		send:     make(chan []byte, g.cfg.SendBuffer),
		inflight: make(chan struct{}, g.cfg.MaxInFlight),
		ctx:      ctx,
		cancel:   cancel,
		tokens:   g.cfg.RateBurst,
		last:     g.cfg.Now(),
	}
	select {
	case g.register <- c:
	case <-g.done:
		cancel()
		_ = ws.Close(websocket.StatusTryAgainLater, "gateway stopping")
		return
	}

	var wg sync.WaitGroup
	wg.Go(func() { g.writeLoop(ws, c) })
	g.readLoop(ws, c)
	c.kick(websocket.StatusNormalClosure, "")
	select {
	case g.unregister <- c:
	case <-g.done:
	}
	wg.Wait()
	_ = ws.CloseNow()
}

func (g *Gateway) writeLoop(ws *websocket.Conn, c *client) {
	ping := time.NewTicker(g.cfg.PingInterval)
	defer ping.Stop()
	for {
		select {
		case <-c.ctx.Done():
			_ = ws.Close(c.code, c.reason)
			return
		case b := <-c.send:
			ctx, cancel := context.WithTimeout(c.ctx, writeTimeout)
			err := ws.Write(ctx, websocket.MessageText, b)
			cancel()
			if err != nil {
				c.kick(websocket.StatusGoingAway, "write failed")
			}
		case <-ping.C:
			ctx, cancel := context.WithTimeout(c.ctx, writeTimeout)
			err := ws.Ping(ctx)
			cancel()
			if err != nil {
				c.kick(websocket.StatusPolicyViolation, "ping timeout")
			}
		}
	}
}

// readLoop reads until the connection closes. Close is driven by the writer,
// so reads use a background context.
func (g *Gateway) readLoop(ws *websocket.Conn, c *client) {
	for {
		typ, data, err := ws.Read(context.Background())
		if err != nil {
			return
		}
		if !c.allow(g.cfg.Now(), g.cfg.RatePerSecond, g.cfg.RateBurst) {
			g.reply(c, errorMsg{Type: "error", Error: &errorBody{Code: codeRateLimited, Message: "too many messages; slow down"}})
			continue
		}
		var m inMsg
		if typ != websocket.MessageText || json.Unmarshal(data, &m) != nil {
			g.reply(c, errorMsg{Type: "error", Error: &errorBody{Code: codeBadRequest, Message: "messages must be JSON text"}})
			continue
		}
		switch m.Type {
		case "bet", "cashout":
			select {
			case c.inflight <- struct{}{}:
				go func() {
					defer func() { <-c.inflight }()
					g.request(c, m)
				}()
			default:
				g.reply(c, resultMsg{Type: "result", ID: m.ID, Error: &errorBody{Code: codeTooManyRequests, Message: "wait for earlier requests to finish"}})
			}
		case "time":
			g.reply(c, timeMsg{Type: "time", Client: m.T, Server: ms(g.cfg.Now())})
		default:
			g.reply(c, errorMsg{Type: "error", Error: &errorBody{Code: codeBadRequest, Message: fmt.Sprintf("unknown message type %q", m.Type)}})
		}
	}
}

// request runs one bet or cash-out against the engine. It uses its own
// timeout rather than the connection's lifetime: once sent, a bet should get
// its answer even if the client has gone, so a retry finds it settled.
func (g *Gateway) request(c *client, m inMsg) {
	res := resultMsg{Type: "result", ID: m.ID}
	if !validID.MatchString(m.ID) || (m.Type == "cashout" && !validID.MatchString(m.Bet)) {
		res.Error = &errorBody{Code: codeBadRequest, Message: "ids must be 1–64 letters, digits, '-' or '_'"}
		g.reply(c, res)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), g.cfg.RequestTimeout)
	defer cancel()
	var (
		bet engine.Bet
		err error
	)
	if m.Type == "bet" {
		bet, err = g.eng.PlaceBet(ctx, engine.BetRequest{
			ID:          engineBetID(c.user, m.ID),
			UserID:      c.user,
			Amount:      m.Amount,
			AutoCashout: m.AutoCashout,
		})
	} else {
		bet, err = g.eng.Cashout(ctx, c.user, engineBetID(c.user, m.Bet))
	}
	res.OK = err == nil
	if bet.ID != "" {
		res.Bet = toClientBet(bet)
	}
	if err != nil {
		res.Error = toErrorBody(err)
	}
	g.reply(c, res)
}

// reply queues a message for one client from any goroutine.
func (g *Gateway) reply(c *client, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	select {
	case c.send <- b:
	default:
		c.kick(websocket.StatusPolicyViolation, "slow consumer")
	}
}

func toErrorBody(err error) *errorBody {
	var be *bus.Error
	if errors.As(err, &be) {
		return &errorBody{Code: be.Code, Message: strings.TrimPrefix(be.Message, "engine: ")}
	}
	return &errorBody{Code: bus.CodeInternal, Message: "internal error"}
}
