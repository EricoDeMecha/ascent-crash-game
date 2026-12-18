package lease_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	natstest "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"crashgame/internal/lease"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

const ttl = time.Second

// setup runs a JetStream server and returns a function that connects a new
// client to it and gives that client its own elector for key.
func setup(t *testing.T) func(holder, key string) (*nats.Conn, jetstream.KeyValue, *lease.Elector) {
	t.Helper()
	opts := natstest.DefaultTestOptions
	opts.Port = -1
	opts.JetStream = true
	opts.StoreDir = t.TempDir()
	ns := natstest.RunServer(&opts)
	t.Cleanup(ns.Shutdown)
	return func(holder, key string) (*nats.Conn, jetstream.KeyValue, *lease.Elector) {
		nc, err := nats.Connect(ns.ClientURL(), nats.NoReconnect())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(nc.Close)
		js, _ := jetstream.New(nc)
		ctx := context.Background()
		kv, err := lease.EnsureBucket(ctx, js, ttl, 1)
		if err != nil {
			t.Fatal(err)
		}
		e, err := lease.NewElector(ctx, kv, key, holder, quiet)
		if err != nil {
			t.Fatal(err)
		}
		return nc, kv, e
	}
}

func acquire(t *testing.T, e *lease.Elector, within time.Duration) *lease.Lease {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	l, err := e.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	return l
}

func TestOneLeaderAndFastHandover(t *testing.T) {
	connect := setup(t)
	_, _, a := connect("a", "main")
	_, _, b := connect("b", "main")

	la := acquire(t, a, time.Second)

	// While a renews, b waits, for several TTLs.
	ctx, cancel := context.WithTimeout(context.Background(), 3*ttl)
	if _, err := b.Acquire(ctx); err == nil {
		t.Fatal("b acquired a lease a is holding")
	}
	cancel()
	select {
	case <-la.Lost():
		t.Fatal("a lost its lease while renewing")
	default:
	}

	// a steps down: b takes over well before the key would have expired.
	start := time.Now()
	if err := la.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	lb := acquire(t, b, ttl)
	if took := time.Since(start); took > ttl/2 {
		t.Errorf("handover took %v", took)
	}
	if lb.Token() <= la.Token() {
		t.Errorf("token went from %d to %d", la.Token(), lb.Token())
	}
	_ = lb.Release(context.Background())
}

// A leader cut off from NATS must give up before anyone else can get in.
func TestDeadLeaderStopsBeforeTheStandbyStarts(t *testing.T) {
	connect := setup(t)
	ncA, _, a := connect("a", "main")
	_, _, b := connect("b", "main")

	la := acquire(t, a, time.Second)
	time.Sleep(ttl / 2) // a few renewals
	ncA.Close()

	lostAt := make(chan time.Time, 1)
	go func() { <-la.Lost(); lostAt <- time.Now() }()
	lb := acquire(t, b, 3*ttl)
	bGot := time.Now()
	var aLost time.Time
	select {
	case aLost = <-lostAt:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("b took over while a still thought it led")
	}
	t.Logf("a gave up %v before b took over", bGot.Sub(aLost))
	if !aLost.Before(bGot) {
		t.Errorf("a gave up at %v, after b took over at %v", aLost, bGot)
	}
	if lb.Token() <= la.Token() {
		t.Errorf("token went from %d to %d", la.Token(), lb.Token())
	}
}

// If the key changes under a leader (here, an operator deletes it), the
// next renewal fails and the leader stops.
func TestRefusedRenewalLosesTheLease(t *testing.T) {
	connect := setup(t)
	_, kv, a := connect("a", "main")
	la := acquire(t, a, time.Second)
	if err := kv.Delete(context.Background(), "main"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-la.Lost():
	case <-time.After(ttl):
		t.Fatal("leader kept its lease after the key was deleted")
	}
	// Releasing a lost lease must not delete anyone else's key.
	_, _, b := connect("b", "main")
	lb := acquire(t, b, time.Second)
	if err := la.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Get(context.Background(), "main"); err != nil {
		t.Errorf("a's release removed b's key: %v", err)
	}
	_ = lb.Release(context.Background())
}

func TestTokensGrowAcrossKeys(t *testing.T) {
	connect := setup(t)
	_, _, g1 := connect("x", "game1")
	_, _, g2 := connect("x", "game2")
	var last uint64
	for range 3 {
		for _, e := range []*lease.Elector{g1, g2} {
			l := acquire(t, e, time.Second)
			if l.Token() <= last {
				t.Fatalf("token %d after %d", l.Token(), last)
			}
			last = l.Token()
			if err := l.Release(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
	}
}
