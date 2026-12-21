package app_test

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	natstest "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"

	"crashgame/internal/app"
	"crashgame/internal/bus"
	"crashgame/internal/engine"
	"crashgame/internal/fair"
	"crashgame/internal/gateway"
	"crashgame/internal/ledger"
)

const testTTL = 1500 * time.Millisecond

// TestEngineFailover runs two engines for one game. The leader is cut off
// from NATS in the middle of a round; the standby must take over, the
// interrupted round must be voided and its stakes refunded, and the cut-off
// engine's late events must change nothing. Then the new leader shuts down
// cleanly and a third engine takes over without waiting for the TTL.
func TestEngineFailover(t *testing.T) {
	db := testDB(t)
	seedGame(t, db)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	opts := natstest.DefaultTestOptions
	opts.Port = -1
	opts.JetStream = true
	opts.StoreDir = t.TempDir()
	ns := natstest.RunServer(&opts)
	t.Cleanup(ns.Shutdown)
	connect := func(name string) *nats.Conn {
		nc, err := app.ConnectNATS(ns.ClientURL(), name, quiet)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(nc.Close)
		return nc
	}

	go func() { _ = app.RunLedger(ctx, connect("ledger"), db, app.LedgerOptions{Logger: quiet}) }()
	startKeeper(t, ctx, connect("keeper"), db)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = app.RunGateway(ctx, connect("gateway"), app.GatewayOptions{
			Game: "main", Addr: ln.Addr().String(), Auth: gateway.DevAuth, Listener: ln, Logger: quiet,
		})
	}()

	type engineRun struct {
		nc     *nats.Conn
		cancel context.CancelFunc
		done   chan error
	}
	start := func(name string) *engineRun {
		ectx, ecancel := context.WithCancel(ctx)
		r := &engineRun{nc: connect(name), cancel: ecancel, done: make(chan error, 1)}
		go func() {
			r.done <- app.RunEngine(ectx, r.nc, app.EngineOptions{
				Game: "main", Round: fastConfig(), BettingWindow: 1500 * time.Millisecond, ChainLength: 100,
				Grant: 10_000, DB: db, LeaseTTL: testTTL, Holder: name, Logger: quiet,
			})
		}()
		return r
	}
	token := func() (n int64) {
		_ = db.QueryRow(context.Background(), `SELECT engine_token FROM games WHERE game = 'main'`).Scan(&n)
		return n
	}
	status := func(round int64) (s string) {
		_ = db.QueryRow(context.Background(), `SELECT status FROM rounds WHERE game = 'main' AND round = $1`, round).Scan(&s)
		return s
	}

	// Engine A leads round 1 and takes alice's stake.
	a := start("engine-a")
	alice := dial(t, ln.Addr().String(), "alice")
	alice.waitFor(func(m map[string]any) bool {
		return (m["type"] == "round_opened" && num(m, "round") == 1) ||
			((m["type"] == "hello" || m["type"] == "state") && m["synced"] == true && num(m, "round") == 1 && m["phase"] == "betting")
	}, "round 1 betting")
	tokenA := token()
	b := start("engine-b") // stands by

	alice.send(map[string]any{"type": "bet", "id": "r1", "amount": 1000})
	if r := alice.waitFor(typ("result"), "bet on A"); r["ok"] != true {
		t.Fatalf("bet on A: %v", r)
	}
	alice.waitBalanceMsg(9_000)

	// Cut A off from NATS while round 1 is still taking bets.
	cut := time.Now()
	a.nc.Close()

	// B takes over: a synced state for round 2 from the new engine.
	alice.waitFor(func(m map[string]any) bool {
		return m["type"] == "state" && m["synced"] == true && num(m, "round") == 2
	}, "round 2 from engine B")
	t.Logf("B took over %v after A was cut off (TTL %v)", time.Since(cut).Round(time.Millisecond), testTTL)
	if tokenB := token(); tokenB <= tokenA {
		t.Fatalf("token after failover %d, before %d", tokenB, tokenA)
	}

	// Round 1 was voided and alice's stake refunded.
	waitBalance(t, db, "alice", 10_000)
	alice.waitBalanceMsg(10_000)
	if s := status(1); s != "void" {
		t.Errorf("round 1 is %q, want void", s)
	}

	// A late event from A, as if it had stalled rather than died: the
	// gateway ignores it and the ledger keeps round 1 void.
	env, _ := bus.Encode("engine-a-zombie", 99, engine.RoundEnded{Round: 1, CrashX100: 500, Seed: fair.Seed{1}, Bets: 1, Wagered: 1000})
	env.Epoch = uint64(tokenA)
	raw, _ := json.Marshal(env)
	if err := connect("zombie").Publish("crash.main.events", raw); err != nil {
		t.Fatal(err)
	}

	// Alice plays round 2 on B. The zombie's round_ended for round 1 must
	// never reach her.
	alice.send(map[string]any{"type": "bet", "id": "r2", "amount": 500, "auto_cashout": 101})
	if r := alice.waitFor(func(m map[string]any) bool {
		if m["type"] == "round_ended" && num(m, "round") == 1 {
			t.Error("gateway forwarded the replaced engine's round_ended")
		}
		return m["type"] == "result"
	}, "bet on B"); r["ok"] != true {
		t.Fatalf("bet on B: %v", r)
	}
	end2 := alice.waitFor(func(m map[string]any) bool {
		if m["type"] == "round_ended" && num(m, "round") == 1 {
			t.Error("gateway forwarded the replaced engine's round_ended")
		}
		return m["type"] == "round_ended" && num(m, "round") == 2
	}, "round 2 end")
	want := int64(9_500)
	if num(end2, "crash") >= 101 {
		want = 10_005 // 500 at 1.01x
	}
	waitBalance(t, db, "alice", want)
	if s := status(1); s != "void" {
		t.Errorf("round 1 is %q after the zombie's event, want void", s)
	}

	// Graceful handover: C stands by, B is told to stop. B releases the
	// lease, so C starts well inside the TTL.
	c := start("engine-c")
	time.Sleep(300 * time.Millisecond) // C is standing by
	b.cancel()
	if err := <-b.done; err != nil {
		t.Fatalf("engine B: %v", err)
	}
	released := time.Now()
	var last int64
	_ = db.QueryRow(context.Background(), `SELECT MAX(round) FROM rounds WHERE game = 'main'`).Scan(&last)
	alice.waitFor(func(m map[string]any) bool {
		return (m["type"] == "state" && m["synced"] == true || m["type"] == "round_opened") && num(m, "round") > last
	}, "a round from engine C")
	if took := time.Since(released); took > testTTL {
		t.Errorf("graceful handover took %v, longer than the TTL %v", took, testTTL)
	} else {
		t.Logf("C took over %v after B released the lease", took.Round(time.Millisecond))
	}

	c.cancel()
	if err := <-c.done; err != nil {
		t.Fatalf("engine C: %v", err)
	}
	a.cancel()
	<-a.done
	if orphans, err := ledger.Orphans(context.Background(), db, 0); err != nil || len(orphans) > 0 {
		t.Errorf("unplaced stakes: %v %v", orphans, err)
	}
	if err := ledger.CheckInvariants(context.Background(), db); err != nil {
		t.Error(err)
	}
}
