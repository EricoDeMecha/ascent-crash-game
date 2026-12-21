package keeper

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	natstest "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"

	"crashgame/internal/engine"
	"crashgame/internal/fair"
	"crashgame/internal/ledger"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestCheckpointsMatchTheChain(t *testing.T) {
	secret := fair.Seed{7, 7, 7}
	for _, n := range []int{1, 2, 3, 7, 8, 9, 64, 100, 1023, 1024, 1025, 3000} {
		ref := fair.ChainFrom(secret, n)
		for _, k := range []int{1, 3, 8, 1024} {
			c := newCheckpoints(secret, n, k)
			if c.Commitment() != ref.Commitment() || c.Len() != uint64(n) {
				t.Fatalf("n=%d stride=%d: commitment or length differs", n, k)
			}
			for i := uint64(1); i <= uint64(n); i++ {
				got, err := c.Seed(i)
				want, _ := ref.Seed(i)
				if err != nil || got != want {
					t.Fatalf("n=%d stride=%d round %d: %v", n, k, i, err)
				}
			}
			for _, bad := range []uint64{0, uint64(n) + 1} {
				if _, err := c.Seed(bad); !errors.Is(err, fair.ErrChainExhausted) {
					t.Errorf("n=%d round %d: %v, want ErrChainExhausted", n, bad, err)
				}
			}
		}
	}
}

func TestLocalSealer(t *testing.T) {
	ctx := context.Background()
	key, err := ParseLocalKey(NewLocalKey())
	if err != nil {
		t.Fatal(err)
	}
	s, _ := NewLocalSealer(key)
	a, _ := s.Seal(ctx, []byte("secret"))
	b, _ := s.Seal(ctx, []byte("secret"))
	if a == b || !strings.HasPrefix(a, localPrefix) || strings.Contains(a, "secret") {
		t.Errorf("sealed forms %q %q: want distinct, prefixed and opaque", a, b)
	}
	if pt, err := s.Open(ctx, a); err != nil || string(pt) != "secret" {
		t.Errorf("open: %q %v", pt, err)
	}
	// Flip one bit of the ciphertext.
	raw, _ := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(a, localPrefix))
	raw[len(raw)-1] ^= 1
	if _, err := s.Open(ctx, localPrefix+base64.RawStdEncoding.EncodeToString(raw)); err == nil {
		t.Error("a tampered ciphertext opened")
	}
	other, _ := NewLocalSealer([]byte(strings.Repeat("x", 32)))
	if _, err := other.Open(ctx, a); err == nil {
		t.Error("another key opened it")
	}
	if _, err := s.Open(ctx, "vault:v1:abc"); err == nil || !strings.Contains(err.Error(), "vault:v1:") {
		t.Errorf("a Vault ciphertext: %v", err)
	}
	for _, bad := range []string{"", "abcd", strings.Repeat("zz", 32)} {
		if _, err := ParseLocalKey(bad); err == nil {
			t.Errorf("key %q accepted", bad)
		}
	}
}

func TestSealedSecretIsBoundToItsGame(t *testing.T) {
	ctx := context.Background()
	s, _ := NewLocalSealer(make([]byte, 32))
	sealed, err := seal(ctx, s, "main", fair.Seed{9})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := unseal(ctx, s, "main", sealed); err != nil || got != (fair.Seed{9}) {
		t.Errorf("unseal: %v %v", got, err)
	}
	if _, err := unseal(ctx, s, "other", sealed); err == nil {
		t.Error("a secret sealed for main opened as another game's")
	}
}

// fakeTransit is a stand-in for Vault's Transit engine: it "encrypts" by
// base64 under a vault:v1: prefix, and checks the token and paths.
func fakeTransit(t *testing.T, status *int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if *status != http.StatusOK {
			w.WriteHeader(*status)
			fmt.Fprint(w, `{"errors":["nope"]}`)
			return
		}
		if r.Header.Get("X-Vault-Token") != "tok" {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"errors":["permission denied"]}`)
			return
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case "/v1/transit/encrypt/crash-chain":
			fmt.Fprintf(w, `{"data":{"ciphertext":"vault:v1:%s"}}`, body["plaintext"])
		case "/v1/transit/decrypt/crash-chain":
			fmt.Fprintf(w, `{"data":{"plaintext":%q}}`, strings.TrimPrefix(body["ciphertext"], "vault:v1:"))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestVaultSealer(t *testing.T) {
	ctx := context.Background()
	status := http.StatusOK
	srv := fakeTransit(t, &status)
	defer srv.Close()
	v, err := NewVaultSealer(VaultConfig{Addr: srv.URL + "/", Token: "tok", Mount: "/transit/", Key: "crash-chain"})
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := v.Seal(ctx, []byte("secret"))
	if err != nil || !strings.HasPrefix(sealed, "vault:v1:") {
		t.Fatalf("seal: %q %v", sealed, err)
	}
	if pt, err := v.Open(ctx, sealed); err != nil || string(pt) != "secret" {
		t.Errorf("open: %q %v", pt, err)
	}
	if _, err := v.Open(ctx, "local:v1:abc"); err == nil {
		t.Error("a local ciphertext was sent to Vault")
	}

	status = http.StatusServiceUnavailable // sealed
	if _, err := v.Open(ctx, sealed); !errors.Is(err, ErrUnavailable) {
		t.Errorf("503: %v, want ErrUnavailable", err)
	}
	status = http.StatusOK
	bad, _ := NewVaultSealer(VaultConfig{Addr: srv.URL, Token: "wrong", Mount: "transit", Key: "crash-chain"})
	if _, err := bad.Open(ctx, sealed); err == nil || errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("403: %v, want a permanent permission error", err)
	}
	down, _ := NewVaultSealer(VaultConfig{Addr: "http://127.0.0.1:1", Token: "tok", Mount: "transit", Key: "k"})
	if _, err := down.Seal(ctx, []byte("x")); !errors.Is(err, ErrUnavailable) {
		t.Errorf("unreachable: %v, want ErrUnavailable", err)
	}
	for _, c := range []VaultConfig{{Addr: "nope", Token: "t", Mount: "m", Key: "k"}, {Addr: srv.URL, Mount: "m", Key: "k"}} {
		if _, err := NewVaultSealer(c); err == nil {
			t.Errorf("config %+v accepted", c)
		}
	}
}

// TestRealVault runs against a real Vault when CRASH_TEST_VAULT_ADDR and
// CRASH_TEST_VAULT_TOKEN are set, e.g. the one in docker-compose.yml with
// its dev-keeper-token.
func TestRealVault(t *testing.T) {
	addr, token := os.Getenv("CRASH_TEST_VAULT_ADDR"), os.Getenv("CRASH_TEST_VAULT_TOKEN")
	if addr == "" || token == "" {
		t.Skip("CRASH_TEST_VAULT_ADDR and CRASH_TEST_VAULT_TOKEN not set")
	}
	ctx := context.Background()
	v, err := NewVaultSealer(VaultConfig{Addr: addr, Token: token, Mount: "transit", Key: "crash-chain"})
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := seal(ctx, v, "main", fair.Seed{1, 2, 3})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := unseal(ctx, v, "main", sealed); err != nil || got != (fair.Seed{1, 2, 3}) {
		t.Errorf("unseal: %v %v", got, err)
	}
}

func testNATS(t *testing.T) *nats.Conn {
	t.Helper()
	opts := natstest.DefaultTestOptions
	opts.Port = -1
	ns := natstest.RunServer(&opts)
	t.Cleanup(ns.Shutdown)
	nc, err := nats.Connect(ns.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	return nc
}

func TestClientVerifiesSeeds(t *testing.T) {
	nc := testNATS(t)
	chain := fair.ChainFrom(fair.Seed{4, 2}, 50)
	var answer func(req SeedRequest) SeedReply
	sub, err := nc.Subscribe("seeds", func(m *nats.Msg) {
		var req SeedRequest
		_ = json.Unmarshal(m.Data, &req)
		b, _ := json.Marshal(answer(req))
		_ = m.Respond(b)
	})
	if err != nil {
		t.Fatal(err)
	}
	honest := func(req SeedRequest) SeedReply {
		s, _ := chain.Seed(req.Round)
		return SeedReply{Seed: &s}
	}
	fenced := false
	c := NewClient(nc, "seeds", ClientOptions{Token: 3, Holder: "e", Commitment: chain.Commitment(), OnFenced: func() { fenced = true }, Timeout: time.Second})
	ctx := context.Background()

	answer = func(req SeedRequest) SeedReply {
		if req.Token != 3 || req.Holder != "e" {
			t.Errorf("request %+v", req)
		}
		return honest(req)
	}
	for _, round := range []uint64{7, 8, 9, 12} { // a first fetch mid-chain, then in order, then a gap
		got, err := c.Seed(ctx, round)
		want, _ := chain.Seed(round)
		if err != nil || got != want {
			t.Fatalf("round %d: %v", round, err)
		}
	}

	answer = func(req SeedRequest) SeedReply {
		s, _ := chain.Seed(req.Round + 1) // a link from the chain, but the wrong one
		return SeedReply{Seed: &s}
	}
	if _, err := c.Seed(ctx, 13); !errors.Is(err, ErrBadSeed) {
		t.Errorf("wrong link: %v, want ErrBadSeed", err)
	}
	other := fair.ChainFrom(fair.Seed{5}, 50)
	answer = func(req SeedRequest) SeedReply { s, _ := other.Seed(req.Round); return SeedReply{Seed: &s} }
	if _, err := c.Seed(ctx, 13); !errors.Is(err, ErrBadSeed) {
		t.Errorf("another chain: %v, want ErrBadSeed", err)
	}

	for code, check := range map[string]func(error) bool{
		CodeUnavailable: func(err error) bool { return errors.Is(err, engine.ErrSeedUnavailable) },
		CodeNotOpen:     func(err error) bool { return err != nil && !errors.Is(err, engine.ErrSeedUnavailable) },
		CodeExhausted:   func(err error) bool { return errors.Is(err, fair.ErrChainExhausted) },
		CodeFenced: func(err error) bool {
			return errors.Is(err, ledger.ErrFenced) && errors.Is(err, engine.ErrStopped) && fenced
		},
	} {
		answer = func(SeedRequest) SeedReply { return SeedReply{Error: &Error{Code: code, Message: "m"}} }
		if _, err := c.Seed(ctx, 13); !check(err) {
			t.Errorf("%s: %v", code, err)
		}
	}

	_ = sub.Unsubscribe()
	if _, err := c.Seed(ctx, 13); !errors.Is(err, engine.ErrSeedUnavailable) {
		t.Errorf("no keeper: %v, want ErrSeedUnavailable", err)
	}
}

// testDB returns a pool on a fresh database; see the README for running
// the Postgres tests.
func testDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	admin := os.Getenv("CRASH_TEST_DATABASE_URL")
	if admin == "" {
		t.Skip("CRASH_TEST_DATABASE_URL not set; see README for running the Postgres tests")
	}
	ctx := context.Background()
	root, err := pgxpool.New(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("crashtest_%d", rand.Uint64())
	if _, err := root.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(admin)
	u.Path = "/" + name
	db, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		_, _ = root.Exec(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)")
		root.Close()
	})
	return db
}

// TestKeeper runs a keeper on Postgres: it creates the game sealed, answers
// the leading engine for its open round only, and will not start with a key
// that does not open the game.
func TestKeeper(t *testing.T) {
	db := testDB(t)
	nc := testNATS(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sealer, _ := NewLocalSealer(make([]byte, 32))
	opts := Options{Game: "g", Salt: "salt", ChainLength: 3000, DB: db, Sealer: sealer, Logger: quiet}
	done := make(chan error, 1)
	go func() { done <- Run(ctx, nc, opts) }()

	var game ledger.Game
	deadline := time.Now().Add(10 * time.Second)
	for {
		g, err := ledger.JoinGame(ctx, db, "g", "salt")
		if err == nil {
			game = g
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the keeper did not create the game: %v", err)
		}
		select {
		case err := <-done:
			t.Fatalf("keeper stopped: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	stored, _ := ledger.LoadGame(ctx, db, "g")
	if stored.Plain != nil || !strings.HasPrefix(stored.Sealed, localPrefix) || game.Length != 3000 {
		t.Fatalf("stored game: %+v", stored)
	}

	if err := ledger.ClaimGame(ctx, db, "g", 1); err != nil {
		t.Fatal(err)
	}
	c := NewClient(nc, "crash.g.keeper.seed", ClientOptions{Token: 1, Commitment: game.Commitment})
	for i := 0; ; i++ { // the subscription may trail the game's creation
		if _, err := c.Seed(ctx, 1); !errors.Is(err, engine.ErrSeedUnavailable) || i == 100 {
			if err == nil || !strings.Contains(err.Error(), CodeNotOpen) {
				t.Fatalf("round 1 before it opened: %v", err)
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	for round := uint64(1); round <= 3; round++ {
		if err := ledger.OpenRound(ctx, db, "g", round, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Seed(ctx, round); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
	}
	if _, err := c.Seed(ctx, 4); err == nil {
		t.Error("released round 4 before it opened")
	}
	stale := NewClient(nc, "crash.g.keeper.seed", ClientOptions{Token: 1, Commitment: game.Commitment})
	if err := ledger.ClaimGame(ctx, db, "g", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := stale.Seed(ctx, 3); !errors.Is(err, ledger.ErrFenced) {
		t.Errorf("a replaced engine: %v, want ErrFenced", err)
	}
	var n int
	_ = db.QueryRow(ctx, `SELECT count(*) FROM seed_releases WHERE game = 'g' AND token = 1`).Scan(&n)
	if n != 3 {
		t.Errorf("%d releases recorded, want 3", n)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("keeper: %v", err)
	}

	// A keeper with the wrong key, or the wrong KMS, must not start.
	wrong, _ := NewLocalSealer([]byte(strings.Repeat("w", 32)))
	if err := Run(context.Background(), nc, Options{Game: "g", Salt: "salt", ChainLength: 3000, DB: db, Sealer: wrong, Logger: quiet}); err == nil {
		t.Error("started with a key that does not open the game")
	}
	if err := Run(context.Background(), nc, Options{Game: "g", Salt: "other", ChainLength: 3000, DB: db, Sealer: sealer, Logger: quiet}); err == nil {
		t.Error("started with another salt")
	}
}
