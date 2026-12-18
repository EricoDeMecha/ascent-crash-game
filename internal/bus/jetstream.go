package bus

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nuid"

	"crashgame/internal/engine"
)

// StreamName is the JetStream stream that records every game's events.
const StreamName = "CRASH_EVENTS"

// EventLog is where an engine's events go. Publish must not block for long:
// it runs on the engine's actor goroutine.
type EventLog interface {
	engine.Sink
	// Instance identifies this engine run.
	Instance() string
	// Epoch is the engine's fencing token, stamped on every event.
	Epoch() uint64
	// Sync waits until every event published so far is durable. Request
	// handlers call it before telling a player "accepted" or "cashed out",
	// so that a player is never told about an outcome the log could lose.
	Sync(ctx context.Context) error
}

// Sync implements EventLog. Core NATS has nothing to wait for: a Publisher
// is for running without a ledger, where nothing is durable anyway.
func (p *Publisher) Sync(context.Context) error { return nil }

// StreamConfig configures the event stream.
type StreamConfig struct {
	Replicas int           // 3 in production; default 1
	MaxAge   time.Duration // how long events are kept; default 7 days
}

// EnsureStream creates or updates the event stream. It captures publishes
// on every game's events subject, so gateways keep reading core NATS
// while the ledger reads the stream.
func EnsureStream(ctx context.Context, js jetstream.JetStream, c StreamConfig) (jetstream.Stream, error) {
	if c.Replicas <= 0 {
		c.Replicas = 1
	}
	if c.MaxAge <= 0 {
		c.MaxAge = 7 * 24 * time.Hour
	}
	return js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:       StreamName,
		Subjects:   []string{"crash.*.events"},
		Storage:    jetstream.FileStorage,
		Replicas:   c.Replicas,
		MaxAge:     c.MaxAge,
		Duplicates: 2 * time.Minute, // a retried publish within this window is stored once
	})
}

// JetStreamPublisher is the EventLog used with a ledger. Publish hands each
// event to JetStream without waiting; a background loop collects the
// acknowledgements in order and republishes any that failed, using the same
// message id so the stream stores each event once. If JetStream is down for
// long, Publish blocks once 8,192 events are unacknowledged, pausing the
// engine rather than letting it run on without a record.
type JetStreamPublisher struct {
	js       jetstream.JetStream
	subject  string
	instance string
	epoch    uint64
	log      *slog.Logger
	stop     chan struct{} // closed by Abandon
	stopOnce sync.Once

	queue     chan pendingPub
	published atomic.Uint64
	mu        sync.Mutex
	durable   uint64
	advanced  chan struct{} // closed and replaced whenever durable moves
	done      chan struct{}
}

type pendingPub struct {
	seq  uint64
	id   string
	data []byte
	ack  jetstream.PubAckFuture
}

// NewJetStreamPublisher returns game's publisher for the engine holding the
// fencing token epoch. Call Close after the engine has stopped, or Abandon if
// it lost its lease.
func NewJetStreamPublisher(js jetstream.JetStream, game string, epoch uint64, log *slog.Logger) (*JetStreamPublisher, error) {
	subj, err := SubjectsFor(game)
	if err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.Default()
	}
	p := &JetStreamPublisher{
		js:       js,
		subject:  subj.Events,
		instance: nuid.Next(),
		epoch:    epoch,
		log:      log,
		stop:     make(chan struct{}),
		queue:    make(chan pendingPub, 8192),
		advanced: make(chan struct{}),
		done:     make(chan struct{}),
	}
	go p.ackLoop()
	return p, nil
}

// Instance implements EventLog.
func (p *JetStreamPublisher) Instance() string { return p.instance }

// Epoch implements EventLog.
func (p *JetStreamPublisher) Epoch() uint64 { return p.epoch }

// ErrAbandoned is returned by Sync after Abandon.
var ErrAbandoned = errors.New("bus: event publisher abandoned")

// Abandon stops retrying: events not yet stored are given up, Publish drops
// new ones, and Sync fails. It is for an engine that lost its lease, whose
// unrecorded events its successor's void makes moot. Call Close after it.
func (p *JetStreamPublisher) Abandon() {
	p.stopOnce.Do(func() { close(p.stop) })
}

func (p *JetStreamPublisher) abandoned() bool {
	select {
	case <-p.stop:
		return true
	default:
		return false
	}
}

// Publish implements engine.Sink.
func (p *JetStreamPublisher) Publish(seq uint64, ev engine.Event) {
	if p.abandoned() {
		return
	}
	env, err := Encode(p.instance, seq, ev)
	env.Epoch = p.epoch
	var data []byte
	if err == nil {
		data, err = json.Marshal(env)
	}
	if err != nil {
		p.log.Error("encoding event failed; it will be missing from the log", "seq", seq, "err", err)
		return
	}
	id := p.instance + "-" + strconv.FormatUint(seq, 10)
	backoff := 50 * time.Millisecond
	for {
		ack, err := p.js.PublishAsync(p.subject, data, jetstream.WithMsgID(id))
		if err == nil {
			p.published.Store(seq)
			p.queue <- pendingPub{seq: seq, id: id, data: data, ack: ack}
			return
		}
		p.log.Warn("event log publish failed; retrying", "seq", seq, "err", err, "in", backoff)
		select {
		case <-time.After(backoff):
		case <-p.stop:
			return
		}
		backoff = min(2*backoff, 2*time.Second)
	}
}

func (p *JetStreamPublisher) ackLoop() {
	defer close(p.done)
	for pp := range p.queue {
		select {
		case <-pp.ack.Ok():
		case err := <-pp.ack.Err():
			p.log.Warn("event log ack failed; republishing", "seq", pp.seq, "err", err)
			if !p.republish(pp) {
				continue // abandoned: never count it as durable
			}
		case <-p.stop:
			continue
		}
		p.mu.Lock()
		p.durable = pp.seq
		close(p.advanced)
		p.advanced = make(chan struct{})
		p.mu.Unlock()
	}
}

// republish retries one event synchronously until the stream has it. It
// reports false if the publisher was abandoned first.
func (p *JetStreamPublisher) republish(pp pendingPub) bool {
	backoff := 100 * time.Millisecond
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := p.js.Publish(ctx, p.subject, pp.data, jetstream.WithMsgID(pp.id))
		cancel()
		if err == nil {
			return true
		}
		p.log.Error("event log republish failed; retrying", "seq", pp.seq, "err", err, "in", backoff)
		select {
		case <-time.After(backoff):
		case <-p.stop:
			return false
		}
		backoff = min(2*backoff, 5*time.Second)
	}
}

// Sync implements EventLog.
func (p *JetStreamPublisher) Sync(ctx context.Context) error {
	target := p.published.Load()
	for {
		p.mu.Lock()
		if p.durable >= target {
			p.mu.Unlock()
			return nil
		}
		ch := p.advanced
		p.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		case <-p.stop:
			return ErrAbandoned
		}
	}
}

// Close waits for outstanding events to be stored, up to ctx. Call it only
// after the engine has stopped publishing.
func (p *JetStreamPublisher) Close(ctx context.Context) error {
	close(p.queue)
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Balance subjects. Balances are per player, not per game.
const (
	SubjectBalance    = "crash.balance"     // BalanceUpdate, published after every change
	SubjectBalanceGet = "crash.balance.get" // request BalanceRequest → BalanceUpdate
)

// BalanceUpdate is a player's balance. Version grows with every change, so
// a consumer that sees updates out of order keeps the highest.
type BalanceUpdate struct {
	UserID  string `json:"user"`
	Balance int64  `json:"balance"`
	Version int64  `json:"version"`
}

// BalanceRequest asks for one player's balance.
type BalanceRequest struct {
	UserID string `json:"user"`
}

// SubjectLeaderboardGet answers LeaderboardRequest with Leaderboard: players
// ranked by balance. Everyone starts with the same grant in play-money mode,
// so the balance is the score.
const SubjectLeaderboardGet = "crash.leaderboard.get"

// LeaderboardRequest asks for the top players and the standing of Users.
type LeaderboardRequest struct {
	Top   int      `json:"top"`
	Users []string `json:"users,omitempty"`
}

// Standing is one player's place. Equal balances share a rank (1, 2, 2, 4).
type Standing struct {
	UserID  string `json:"user"`
	Balance int64  `json:"balance"`
	Rank    int    `json:"rank"`
}

// Leaderboard is the reply to LeaderboardRequest.
type Leaderboard struct {
	Players int        `json:"players"`
	Top     []Standing `json:"top"`
	Users   []Standing `json:"users,omitempty"` // the requested users that have a balance
}

// RankBalances builds a Leaderboard from every player's balance, ranking the
// way the ledger's SQL does. It is for the in-memory wallet.
func RankBalances(balances map[string]int64, req LeaderboardRequest) Leaderboard {
	all := make([]Standing, 0, len(balances))
	for u, b := range balances {
		all = append(all, Standing{UserID: u, Balance: b})
	}
	slices.SortFunc(all, func(a, b Standing) int {
		if c := cmp.Compare(b.Balance, a.Balance); c != 0 {
			return c
		}
		return cmp.Compare(a.UserID, b.UserID)
	})
	for i := range all {
		if i > 0 && all[i].Balance == all[i-1].Balance {
			all[i].Rank = all[i-1].Rank
		} else {
			all[i].Rank = i + 1
		}
	}
	lb := Leaderboard{Players: len(all), Top: all[:min(max(req.Top, 0), len(all))]}
	want := make(map[string]bool, len(req.Users))
	for _, u := range req.Users {
		want[u] = true
	}
	for _, s := range all {
		if want[s.UserID] {
			lb.Users = append(lb.Users, s)
		}
	}
	return lb
}
