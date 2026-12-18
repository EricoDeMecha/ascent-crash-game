package bus

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nuid"

	"crashgame/internal/engine"
)

// Publisher is the engine.Sink that sends events to the gateways.
type Publisher struct {
	nc       *nats.Conn
	subject  string
	instance string
	log      *slog.Logger
}

// NewPublisher returns a sink publishing game's events. Each Publisher has a
// fresh instance id, so gateways notice an engine restart.
func NewPublisher(nc *nats.Conn, game string, log *slog.Logger) (*Publisher, error) {
	subj, err := SubjectsFor(game)
	if err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.Default()
	}
	return &Publisher{nc: nc, subject: subj.Events, instance: nuid.Next(), log: log}, nil
}

// Instance identifies this engine run.
func (p *Publisher) Instance() string { return p.instance }

// Epoch implements EventLog: always 0, as a Publisher runs without a lease.
func (p *Publisher) Epoch() uint64 { return 0 }

// Publish implements engine.Sink. Core NATS publishes are buffered by the
// client, so this does not wait on the network. A lost event shows up to the
// gateways as a sequence gap, and they resync.
func (p *Publisher) Publish(seq uint64, ev engine.Event) {
	env, err := Encode(p.instance, seq, ev)
	if err == nil {
		var b []byte
		if b, err = json.Marshal(env); err == nil {
			err = p.nc.Publish(p.subject, b)
		}
	}
	if err != nil {
		p.log.Error("publishing event failed", "seq", seq, "err", err)
	}
}

// Server answers command requests for one engine.
type Server struct {
	nc       *nats.Conn
	eng      *engine.Engine
	events   EventLog
	instance string
	log      *slog.Logger
	timeout  time.Duration
	sem      chan struct{}

	mu     sync.Mutex
	closed bool
	subs   []*nats.Subscription
	wg     sync.WaitGroup
}

// ServerConfig tunes a Server. Zero values take the defaults.
type ServerConfig struct {
	// MaxInFlight bounds concurrent requests; beyond it requests are answered
	// with CodeUnavailable at once. Default 1024.
	MaxInFlight int
	// Timeout bounds one request inside the engine. Default 5s.
	Timeout time.Duration
	Logger  *slog.Logger
}

// Serve subscribes to game's command subjects and answers them from eng.
// events must be the engine's sink: snapshots carry its instance, and
// replies wait for its Sync.
//
// Only the engine that holds the game's leader lease may call Serve: a second
// engine on the same subjects would run its own rounds.
func Serve(nc *nats.Conn, game string, eng *engine.Engine, events EventLog, cfg ServerConfig) (*Server, error) {
	subj, err := SubjectsFor(game)
	if err != nil {
		return nil, err
	}
	if cfg.MaxInFlight <= 0 {
		cfg.MaxInFlight = 1024
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	s := &Server{
		nc:       nc,
		eng:      eng,
		events:   events,
		instance: events.Instance(),
		log:      cfg.Logger,
		timeout:  cfg.Timeout,
		sem:      make(chan struct{}, cfg.MaxInFlight),
	}
	for subject, fn := range map[string]func(context.Context, []byte) any{
		subj.Bet:      s.placeBet,
		subj.Cashout:  s.cashout,
		subj.Snapshot: s.snapshot,
	} {
		sub, err := nc.Subscribe(subject, s.handler(fn))
		if err != nil {
			s.Close()
			return nil, err
		}
		s.subs = append(s.subs, sub)
	}
	return s, nc.Flush() // make sure the subscriptions are live before returning
}

// Close stops taking requests and waits for those in flight to finish.
func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	subs := s.subs
	s.mu.Unlock()
	for _, sub := range subs {
		_ = sub.Unsubscribe()
	}
	s.wg.Wait()
}

// handler runs each request in its own goroutine. NATS calls a subscription's
// handler serially, and a bet waits on the wallet, so handling bets inline
// would cap the whole game at one wallet round trip at a time.
func (s *Server) handler(fn func(context.Context, []byte) any) nats.MsgHandler {
	return func(m *nats.Msg) {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		select {
		case s.sem <- struct{}{}:
		default:
			s.mu.Unlock()
			s.respond(m, Reply{Error: &Error{Code: CodeUnavailable, Message: "engine busy, retry"}})
			return
		}
		s.wg.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.wg.Done()
			defer func() { <-s.sem }()
			ctx, cancel := context.WithTimeout(context.Background(), s.timeout)
			defer cancel()
			s.respond(m, fn(ctx, m.Data))
		}()
	}
}

func (s *Server) respond(m *nats.Msg, v any) {
	b, err := json.Marshal(v)
	if err == nil {
		err = m.Respond(b)
	}
	if err != nil && !errors.Is(err, nats.ErrMsgNoReply) {
		s.log.Warn("responding to request failed", "subject", m.Subject, "err", err)
	}
}

func (s *Server) placeBet(ctx context.Context, data []byte) any {
	var req engine.BetRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return Reply{Error: &Error{Code: CodeInvalidBet, Message: "malformed request"}}
	}
	bet, err := s.eng.PlaceBet(ctx, req)
	return s.durableReply(ctx, bet, err)
}

func (s *Server) cashout(ctx context.Context, data []byte) any {
	var req CashoutRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return Reply{Error: &Error{Code: CodeInvalidBet, Message: "malformed request"}}
	}
	bet, err := s.eng.Cashout(ctx, req.UserID, req.BetID)
	return s.durableReply(ctx, bet, err)
}

func (s *Server) snapshot(ctx context.Context, _ []byte) any {
	snap, err := s.eng.Snapshot(ctx)
	if err != nil {
		return Reply{Error: ToError(err)}
	}
	return SnapshotReply{Instance: s.instance, Epoch: s.events.Epoch(), Snapshot: snap}
}

// durableReply holds a success back until the event recording it is in the
// log. If that takes too long the player hears "timeout": the outcome stands
// and a retry with the same id reports it.
func (s *Server) durableReply(ctx context.Context, bet engine.Bet, err error) Reply {
	if err == nil {
		if serr := s.events.Sync(ctx); serr != nil {
			s.log.Warn("event log sync timed out", "bet", bet.ID, "err", serr)
			return Reply{Bet: &bet, Error: &Error{Code: CodeTimeout, Message: "not yet confirmed; retry with the same id"}}
		}
	}
	return reply(bet, err)
}

func reply(bet engine.Bet, err error) Reply {
	r := Reply{Error: ToError(err)}
	if bet.ID != "" {
		r.Bet = &bet
	}
	return r
}
