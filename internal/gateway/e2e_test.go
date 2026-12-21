package gateway_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/nats-io/nats-server/v2/server"
	natstest "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"

	"crashgame/internal/bus"
	"crashgame/internal/engine"
	"crashgame/internal/fair"
	"crashgame/internal/gateway"
	"crashgame/internal/wallet"
)

const game = "test"

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// A fast curve: 2x at ~69ms. Rounds are short, so tests are quick.
func fastConfig() engine.RoundConfig {
	c := engine.DefaultRoundConfig()
	c.Curve = engine.Curve{K: 0.01}
	c.MaxMultiplier = 2000
	c.Salt = []byte("e2e")
	return c
}

// chainWhere finds a deterministic chain whose round 1 crash satisfies ok.
func chainWhere(t *testing.T, ok func(crash uint64) bool) (*fair.Chain, uint64) {
	t.Helper()
	cfg := fastConfig()
	for i := range 100_000 {
		ch := fair.ChainFrom(fair.Seed{byte(i), byte(i >> 8), 0xe2}, 50)
		seed, _ := ch.Seed(1)
		if c := fair.CrashPoint(seed, cfg.Salt, cfg.EdgeBP); ok(c) {
			return ch, c
		}
	}
	t.Fatal("no suitable chain")
	return nil, 0
}

type stack struct {
	ns     *server.Server
	nc     *nats.Conn
	wallet *wallet.Memory
	pub    *bus.Publisher
	gw     *gateway.Gateway
	url    string // ws://…
	http   string // http://…
}

// startStack runs NATS, a gateway and, if chain is non-nil, an engine, all
// in-process and wired exactly as the real binaries wire them.
func startStack(t *testing.T, chain *fair.Chain, users ...string) *stack {
	t.Helper()
	ns := natstest.RunRandClientPortServer()
	t.Cleanup(ns.Shutdown)
	nc, err := nats.Connect(ns.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)

	ctx, cancel := context.WithCancel(context.Background())
	s := &stack{ns: ns, nc: nc, wallet: wallet.NewMemory()}
	for _, u := range users {
		s.wallet.Deposit(u, 10_000)
	}

	client, err := bus.NewClient(nc, game, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	gw, err := gateway.New(gateway.Config{Auth: gateway.DevAuth, Logger: quiet}, client)
	if err != nil {
		t.Fatal(err)
	}
	s.gw = gw
	sub, err := client.Subscribe(gw.HandleEnvelope)
	if err != nil {
		t.Fatal(err)
	}
	gwDone := make(chan struct{})
	go func() { defer close(gwDone); _ = gw.Run(ctx) }()
	hs := httptest.NewServer(gw)
	s.http, s.url = hs.URL, "ws"+strings.TrimPrefix(hs.URL, "http")

	var (
		srv     *bus.Server
		engDone = make(chan struct{})
	)
	if chain != nil {
		if s.pub, err = bus.NewPublisher(nc, game, quiet); err != nil {
			t.Fatal(err)
		}
		eng, err := engine.New(engine.Config{Round: fastConfig(), BettingWindow: 400 * time.Millisecond, Logger: quiet},
			engine.LocalSeeds(chain), s.wallet, engine.WalletSettler(s.wallet, s.pub, quiet))
		if err != nil {
			t.Fatal(err)
		}
		if srv, err = bus.Serve(nc, game, eng, s.pub, bus.ServerConfig{Logger: quiet}); err != nil {
			t.Fatal(err)
		}
		go func() { defer close(engDone); _ = eng.Run(ctx) }()
	} else {
		close(engDone)
	}

	t.Cleanup(func() {
		cancel()
		<-engDone
		<-gwDone
		if srv != nil {
			srv.Close()
		}
		_ = sub.Unsubscribe()
		hs.Close()
	})
	return s
}

// ------------------------------------------------------------- test client

type msg map[string]any

func (m msg) str(k string) string { s, _ := m[k].(string); return s }
func (m msg) num(k string) int64  { f, _ := m[k].(float64); return int64(f) }
func (m msg) obj(k string) msg    { o, _ := m[k].(map[string]any); return o }

type wsClient struct {
	t    *testing.T
	name string
	conn *websocket.Conn
	in   chan msg
}

func dial(t *testing.T, s *stack, user string) *wsClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, s.url+"/?user="+user, nil)
	if err != nil {
		t.Fatalf("dial %s: %v", user, err)
	}
	c := &wsClient{t: t, name: user, conn: conn, in: make(chan msg, 4096)}
	go func() {
		defer close(c.in)
		for {
			_, b, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var m msg
			if json.Unmarshal(b, &m) == nil {
				c.in <- m
			}
		}
	}()
	t.Cleanup(func() { _ = conn.CloseNow() })
	return c
}

func (c *wsClient) send(v any) {
	c.t.Helper()
	b, _ := json.Marshal(v)
	if err := c.conn.Write(context.Background(), websocket.MessageText, b); err != nil {
		c.t.Fatalf("%s: write: %v", c.name, err)
	}
}

// waitFor returns the first message of type typ that satisfies match,
// skipping everything before it.
func (c *wsClient) waitFor(typ string, match func(msg) bool) msg {
	c.t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case m, ok := <-c.in:
			if !ok {
				c.t.Fatalf("%s: connection closed while waiting for %s", c.name, typ)
			}
			if m.str("type") == typ && (match == nil || match(m)) {
				return m
			}
		case <-timeout:
			c.t.Fatalf("%s: timed out waiting for %s", c.name, typ)
		}
	}
}

// waitBetting waits until the client knows round is taking bets.
func (c *wsClient) waitBetting(round int64) {
	c.t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case m := <-c.in:
			switch m.str("type") {
			case "hello", "state":
				if m["synced"] == true && m.num("round") == round && m.str("phase") == "betting" {
					return
				}
			case "round_opened":
				if m.num("round") == round {
					return
				}
			}
		case <-timeout:
			c.t.Fatalf("%s: round %d never opened for betting", c.name, round)
		}
	}
}

func (c *wsClient) request(v map[string]any) msg {
	c.t.Helper()
	c.send(v)
	id := v["id"]
	return c.waitFor("result", func(m msg) bool { return m["id"] == id })
}

// ------------------------------------------------------------------- tests

func TestFullRoundOverWebSockets(t *testing.T) {
	chain, crash := chainWhere(t, func(c uint64) bool { return c >= 350 && c < 2000 })
	s := startStack(t, chain, "alice", "bob")
	alice, bob := dial(t, s, "alice"), dial(t, s, "bob")
	alice.waitBetting(1)
	bob.waitBetting(1)

	bet := map[string]any{"type": "bet", "id": "a1", "amount": 1000, "auto_cashout": 150}
	r := alice.request(bet)
	if r["ok"] != true || r.obj("bet").str("id") != "a1" || r.obj("bet").num("round") != 1 {
		t.Fatalf("alice bet: %v", r)
	}
	if r := alice.request(bet); r["ok"] != true || r.obj("bet").str("id") != "a1" {
		t.Fatalf("retrying the same bet should return it: %v", r)
	}
	if r := bob.request(map[string]any{"type": "bet", "id": "b1", "amount": 1000}); r["ok"] != true {
		t.Fatalf("bob bet: %v", r)
	}
	if r := bob.request(map[string]any{"type": "bet", "id": "b2", "amount": 1000}); r["ok"] != false || r.obj("error").str("code") != bus.CodeAlreadyBet {
		t.Fatalf("second bet should be refused: %v", r)
	}
	if r := bob.request(map[string]any{"type": "bet", "id": "bad/id", "amount": 1000}); r.obj("error").str("code") != "bad_request" {
		t.Fatalf("invalid id should be refused: %v", r)
	}

	alice.waitFor("bets", func(m msg) bool { return m.num("count") == 2 && m.num("total") == 2000 })
	bob.waitFor("round_started", func(m msg) bool { return m.num("round") == 1 && m.num("started_at") > 0 })
	r = bob.request(map[string]any{"type": "cashout", "id": "c1", "bet": "b1"})
	if r["ok"] != true || r.obj("bet").str("status") != "cashed_out" {
		t.Fatalf("bob cash-out: %v", r)
	}
	bobX := r.obj("bet").num("cashout")
	if bobX < 100 || bobX >= int64(crash) {
		t.Errorf("bob cashed out at %d with crash %d", bobX, crash)
	}

	upd := alice.waitFor("bet_update", func(m msg) bool { return m.obj("bet").str("status") == "cashed_out" })
	if upd.obj("bet").num("cashout") != 150 || upd.obj("bet").str("reason") != "auto" {
		t.Errorf("alice's auto cash-out: %v", upd)
	}
	feed := bob.waitFor("cashouts", func(m msg) bool { return m.num("count") == 2 })
	if want := 1500 + 1000*bobX/100; feed.num("total") != want {
		t.Errorf("cash-out feed total %d, want %d", feed.num("total"), want)
	}

	end := alice.waitFor("round_ended", func(m msg) bool { return m.num("round") == 1 })
	if end.num("crash") != int64(crash) {
		t.Errorf("crash %d, want %d", end.num("crash"), crash)
	}
	seed, err := fair.ParseSeed(end.str("seed"))
	if err != nil || !fair.Verify(seed, chain.Commitment()) {
		t.Errorf("revealed seed %q does not verify against the chain commitment", end.str("seed"))
	}

	if got := s.wallet.Balance("alice"); got != 10_500 {
		t.Errorf("alice balance %d, want 10500", got)
	}
	if got, want := s.wallet.Balance("bob"), 9_000+1000*bobX/100; got != want {
		t.Errorf("bob balance %d, want %d", got, want)
	}

	// A client joining now gets the finished round's result in its history.
	carol := dial(t, s, "carol")
	hello := carol.waitFor("hello", nil)
	if hello["synced"] == true && hello.num("round") >= 2 {
		hist, _ := hello["history"].([]any)
		if len(hist) == 0 || msg(hist[0].(map[string]any)).num("crash") != int64(crash) {
			t.Errorf("new client's history is missing round 1: %v", hello["history"])
		}
	}
}

func TestGatewayResyncsAfterAGap(t *testing.T) {
	chain, _ := chainWhere(t, func(c uint64) bool { return c >= 200 })
	s := startStack(t, chain, "alice")
	alice := dial(t, s, "alice")
	alice.waitBetting(1)

	// An envelope far ahead of the stream looks like lost messages.
	env := bus.Envelope{Instance: s.pub.Instance(), Seq: 1_000_000, Type: bus.TypeRoundStarted, Data: json.RawMessage(`{"round":1}`)}
	b, _ := json.Marshal(env)
	subj, _ := bus.SubjectsFor(game)
	if err := s.nc.Publish(subj.Events, b); err != nil {
		t.Fatal(err)
	}
	st := alice.waitFor("state", nil)
	if st["synced"] != true || st.num("round") < 1 {
		t.Fatalf("expected a fresh synced state after the gap: %v", st)
	}
	// And the live stream carries on afterwards.
	alice.waitFor("round_ended", nil)
}

func TestNoEngineRunning(t *testing.T) {
	s := startStack(t, nil)
	alice := dial(t, s, "alice")
	if hello := alice.waitFor("hello", nil); hello["synced"] != false {
		t.Fatalf("hello without an engine should be unsynced: %v", hello)
	}
	r := alice.request(map[string]any{"type": "bet", "id": "x", "amount": 100})
	if r["ok"] != false || r.obj("error").str("code") != bus.CodeUnavailable {
		t.Fatalf("got %v, want unavailable", r)
	}
}

func TestProtocolErrors(t *testing.T) {
	s := startStack(t, nil)
	resp, err := http.Get(s.http + "/?user=")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("anonymous upgrade: status %d, want 401", resp.StatusCode)
	}

	alice := dial(t, s, "alice")
	alice.waitFor("hello", nil)
	alice.send(map[string]any{"type": "dance"})
	if m := alice.waitFor("error", nil); m.obj("error").str("code") != "bad_request" {
		t.Errorf("unknown type: %v", m)
	}
	alice.send(map[string]any{"type": "time", "t": 42})
	if m := alice.waitFor("time", nil); m.num("client") != 42 || m.num("server") == 0 {
		t.Errorf("time: %v", m)
	}

	// Flooding trips the rate limiter rather than reaching the engine.
	limited := false
	for range 40 {
		alice.send(map[string]any{"type": "time", "t": 1})
	}
	timeout := time.After(3 * time.Second)
	for !limited {
		select {
		case m := <-alice.in:
			limited = m.str("type") == "error" && m.obj("error").str("code") == "rate_limited"
		case <-timeout:
			t.Fatal("40 messages in a burst were not rate limited")
		}
	}
}

func TestClientDisconnectIsCleanedUp(t *testing.T) {
	s := startStack(t, nil)
	a, b := dial(t, s, "alice"), dial(t, s, "alice") // two tabs, one user
	a.waitFor("hello", nil)
	b.waitFor("hello", nil)
	waitConns(t, s.gw, 2)
	_ = a.conn.Close(websocket.StatusNormalClosure, "bye")
	waitConns(t, s.gw, 1)
	_ = b.conn.CloseNow()
	waitConns(t, s.gw, 0)
}

func waitConns(t *testing.T, gw *gateway.Gateway, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for gw.Connections() != want {
		if time.Now().After(deadline) {
			t.Fatalf("gateway has %d connections, want %d", gw.Connections(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
