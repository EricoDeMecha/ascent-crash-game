package ledger_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats-server/v2/server"
	natstest "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"crashgame/internal/bus"
	"crashgame/internal/engine"
	"crashgame/internal/fair"
	"crashgame/internal/ledger"
)

// runWriter runs a writer until it stops on its own or the test ends, and
// returns what Run returned.
func runWriter(t *testing.T, db *pgxpool.Pool, stream jetstream.Stream, opts ledger.WriterOptions) (*ledger.Writer, <-chan error) {
	t.Helper()
	opts.MaxWait = 50 * time.Millisecond
	opts.Logger = quiet
	w := ledger.NewWriter(db, stream, opts)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	t.Cleanup(cancel)
	return w, done
}

func wantMismatch(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if !errors.Is(err, ledger.ErrStreamMismatch) {
			t.Fatalf("writer stopped with %v, want ErrStreamMismatch", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("writer kept running on a stream that does not continue from its position")
	}
}

// startRound debits ann's stake and opens round 1, as the engine would.
func startRound(t *testing.T, db *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	w := ledger.NewWallet(db, "g", ledger.WalletOptions{})
	if err := w.Deposit(ctx, "ann", 1000, "dep-ann"); err != nil {
		t.Fatal(err)
	}
	if err := w.Debit(ctx, bet("ann", "a1", 100)); err != nil {
		t.Fatal(err)
	}
	if err := ledger.OpenRound(ctx, db, "g", 1, 0); err != nil {
		t.Fatal(err)
	}
}

// A NATS restart keeps the stream, so the writer must carry on, not mistake
// it for a new one.
func TestWriterSurvivesNATSRestart(t *testing.T) {
	db := testDB(t)
	mustGame(t, db, "g")
	startRound(t, db)

	dir := t.TempDir()
	start := func() (*server.Server, jetstream.JetStream, jetstream.Stream) {
		opts := natstest.DefaultTestOptions
		opts.Port = -1
		opts.JetStream = true
		opts.StoreDir = dir
		ns := natstest.RunServer(&opts)
		t.Cleanup(ns.Shutdown)
		nc, err := nats.Connect(ns.ClientURL())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(nc.Close)
		js, _ := jetstream.New(nc)
		stream, err := bus.EnsureStream(context.Background(), js, bus.StreamConfig{})
		if err != nil {
			t.Fatal(err)
		}
		return ns, js, stream
	}

	ns, js, stream := start()
	var seq uint64
	publish(t, js, "inst-1", &seq, engine.RoundOpened{Round: 1}, placed(1, "ann", "a1", 100))
	w, _ := runWriter(t, db, stream, ledger.WriterOptions{})
	waitPosition(t, w, stream)
	before, _ := stream.Info(context.Background())

	// Restart NATS on the same store. The writer loses its connection and
	// retries; give it the new one, as a restarted ledger would get.
	ns.Shutdown()
	_, js, stream = start()
	after, _ := stream.Info(context.Background())
	if !before.Created.Equal(after.Created) {
		t.Fatalf("stream creation time changed across a restart: %v, then %v", before.Created, after.Created)
	}
	publish(t, js, "inst-1", &seq, engine.RoundStarted{Round: 1}, cashed(1, "ann", "a1", 100, 300),
		engine.RoundEnded{Round: 1, CrashX100: 400, Seed: fair.Seed{1}, Bets: 1, Wagered: 100, Paid: 300})
	w2, done2 := runWriter(t, db, stream, ledger.WriterOptions{})
	waitPosition(t, w2, stream)
	select {
	case err := <-done2:
		t.Fatalf("writer stopped after a NATS restart: %v", err)
	default:
	}
	if got := balance(t, db, "ann"); got != 1200 {
		t.Errorf("ann %d, want 1200", got)
	}
	checkBooks(t, db)
}

// A stream deleted and created again numbers its events from 1. The writer
// must stop, not wait at its old position and miss every payout in it; once
// told to adopt the new stream, it applies it.
func TestWriterStopsWhenTheStreamIsReplaced(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	mustGame(t, db, "g")
	startRound(t, db)
	_, js, stream := testJetStream(t)

	var seq uint64
	publish(t, js, "inst-1", &seq, engine.RoundOpened{Round: 1}, placed(1, "ann", "a1", 100), engine.RoundStarted{Round: 1})
	w, _ := runWriter(t, db, stream, ledger.WriterOptions{Name: "first"})
	waitPosition(t, w, stream)

	if err := js.DeleteStream(ctx, bus.StreamName); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond) // a distinct creation time
	stream, err := bus.EnsureStream(ctx, js, bus.StreamConfig{})
	if err != nil {
		t.Fatal(err)
	}
	publish(t, js, "inst-1", &seq, cashed(1, "ann", "a1", 100, 300))

	// A new writer under the same name finds the position from the old stream.
	_, done := runWriter(t, db, stream, ledger.WriterOptions{Name: "first"})
	wantMismatch(t, done)
	if got := balance(t, db, "ann"); got != 900 {
		t.Fatalf("ann %d before adopting, want 900", got)
	}

	// The old position (3) is past the new stream's end (1), so wait for
	// the money, not the position.
	_, done = runWriter(t, db, stream, ledger.WriterOptions{Name: "first", AdoptStream: true})
	for deadline := time.Now().Add(5 * time.Second); balance(t, db, "ann") != 1200; time.Sleep(20 * time.Millisecond) {
		select {
		case err := <-done:
			t.Fatalf("adopting writer stopped: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("ann %d after adopting, want 1200", balance(t, db, "ann"))
		}
	}
	checkBooks(t, db)
}

// Events gone from the stream before the ledger applied them, whether the
// next one or one further on, stop the writer.
func TestWriterStopsAtMissingEvents(t *testing.T) {
	for _, tc := range []struct {
		name    string
		deleted uint64
	}{
		{"next event", 1},
		{"later event", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := testDB(t)
			mustGame(t, db, "g")
			startRound(t, db)
			_, js, stream := testJetStream(t)

			var seq uint64
			publish(t, js, "inst-1", &seq, engine.RoundOpened{Round: 1}, placed(1, "ann", "a1", 100), cashed(1, "ann", "a1", 100, 300))
			if err := stream.DeleteMsg(ctx, tc.deleted); err != nil {
				t.Fatal(err)
			}
			_, done := runWriter(t, db, stream, ledger.WriterOptions{})
			wantMismatch(t, done)
		})
	}
}
