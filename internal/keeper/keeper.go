// Package keeper holds a game's hash-chain secret and releases each round's
// seed to the game's engine, one round at a time.
//
// Whoever knows the chain's last link knows every crash point to come, and
// nobody could tell from the outside, since the game stays verifiably fair.
// So the secret lives in one small process, the keeper, and nowhere else:
//
//   - At rest it is sealed by a KMS (Vault Transit, or a local key for
//     development) and stored sealed in the games table. Database dumps,
//     backups and replicas hold only ciphertext.
//   - Engines never hold it. An engine asks for a round's seed after
//     recording the round open, and Postgres decides whether the keeper may
//     answer (ledger_release_seed): only the leading engine, by fencing token,
//     and only for the newest open round. A compromised engine therefore
//     learns at most the round being played, which it must know anyway to
//     run it. A seed for a later round needs that round opened first, and an
//     opened round is never played again.
//   - Every release is recorded in seed_releases.
//
// The hash chain runs backwards: SHA-256 of round i's seed is round i−1's.
// A seed reveals every earlier round and none after it, so handing one out
// gives nothing away beyond its own round.
//
// The keeper also creates the game: it generates the secret, seals it, and
// stores it with the public commitment. A row from before the keeper, with
// the secret in plain text, is sealed when the keeper first starts.
package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"

	"crashgame/internal/bus"
	"crashgame/internal/fair"
	"crashgame/internal/ledger"
)

// SeedRequest asks the keeper for a round's seed.
type SeedRequest struct {
	Round  uint64 `json:"round"`
	Token  uint64 `json:"token"`            // the engine's fencing token
	Holder string `json:"holder,omitempty"` // the engine's name, recorded with the release
}

// SeedReply is the keeper's answer: the seed, or an error.
type SeedReply struct {
	Seed  *fair.Seed `json:"seed,omitempty"`
	Error *Error     `json:"error,omitempty"`
}

// Error is a refusal.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Error codes.
const (
	CodeFenced      = "fenced"      // not the game's engine
	CodeNotOpen     = "not_open"    // not the newest open round
	CodeReleased    = "released"    // given to another engine already
	CodeExhausted   = "exhausted"   // past the end of the chain
	CodeUnavailable = "unavailable" // the keeper cannot reach Postgres; retry
	CodeBadRequest  = "bad_request"
)

// Options configures Run.
type Options struct {
	Game        string
	Salt        string // the game's public salt; fixed when the game is created
	ChainLength int    // rounds in the chain of a game created here
	DB          *pgxpool.Pool
	Sealer      Sealer
	Logger      *slog.Logger
}

// Run serves seed requests for o.Game until ctx is canceled. It first opens
// the game's sealed secret, creating the game if it does not exist yet, and
// waits while the KMS is unavailable. Two keepers may run for one game: they
// share the requests, and Postgres keeps their releases consistent.
func Run(ctx context.Context, nc *nats.Conn, o Options) error {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	log := o.Logger.With("game", o.Game)
	if o.DB == nil || o.Sealer == nil {
		return errors.New("keeper: a database and a sealer are required")
	}
	if o.Salt == "" {
		return errors.New("keeper: the game's salt is required")
	}
	subjects, err := bus.SubjectsFor(o.Game)
	if err != nil {
		return err
	}
	if err := ledger.Migrate(ctx, o.DB); err != nil {
		return err
	}
	var chain *checkpoints
	for {
		chain, err = openGame(ctx, o, log)
		if err == nil {
			break
		}
		if !errors.Is(err, ErrUnavailable) || ctx.Err() != nil {
			return err
		}
		log.Warn("the KMS is unavailable; retrying", "kms", o.Sealer.String(), "err", err)
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return nil
		}
	}

	k := &server{db: o.DB, game: o.Game, chain: chain, log: log}
	sub, err := nc.QueueSubscribe(subjects.Seed, "keeper", k.handle)
	if err != nil {
		return err
	}
	defer func() { _ = sub.Unsubscribe() }()
	log.Info("keeper running", "kms", o.Sealer.String(), "rounds", chain.Len(), "commitment", chain.Commitment().String())
	<-ctx.Done()
	return nil
}

// record is what gets sealed: the secret, bound to its game, so a sealed
// value copied to another game's row does not open there.
type record struct {
	V      int       `json:"v"`
	Game   string    `json:"game"`
	Secret fair.Seed `json:"secret"`
}

func seal(ctx context.Context, s Sealer, game string, secret fair.Seed) (string, error) {
	b, _ := json.Marshal(record{V: 1, Game: game, Secret: secret})
	return s.Seal(ctx, b)
}

func unseal(ctx context.Context, s Sealer, game, sealed string) (fair.Seed, error) {
	b, err := s.Open(ctx, sealed)
	if err != nil {
		return fair.Seed{}, err
	}
	var r record
	if err := json.Unmarshal(b, &r); err != nil || r.V != 1 {
		return fair.Seed{}, errors.New("keeper: the sealed secret is not a chain secret")
	}
	if r.Game != game {
		return fair.Seed{}, fmt.Errorf("keeper: the sealed secret belongs to game %q, not %q", r.Game, game)
	}
	return r.Secret, nil
}

// openGame loads the game's secret, creating the game or sealing a legacy
// plain-text secret first, and checks it against the public commitment.
func openGame(ctx context.Context, o Options, log *slog.Logger) (*checkpoints, error) {
	g, err := ledger.LoadGame(ctx, o.DB, o.Game)
	if errors.Is(err, ledger.ErrNoGame) {
		g, err = createGame(ctx, o, log)
	}
	if err != nil {
		return nil, err
	}
	if g.Salt != o.Salt {
		return nil, fmt.Errorf("keeper: game %q was created with a different salt; the salt cannot change", o.Game)
	}
	if g.Sealed == "" {
		sealed, err := seal(ctx, o.Sealer, o.Game, *g.Plain)
		if err != nil {
			return nil, err
		}
		ok, err := ledger.SealGame(ctx, o.DB, o.Game, *g.Plain, sealed)
		if err != nil {
			return nil, err
		}
		if ok {
			log.Warn("sealed the chain secret, which was stored in plain text. Database backups and "+
				"WAL archives from before now still hold it, and anyone who has them can compute every "+
				"future crash point: if they may have leaked, start a new game with a new chain",
				"kms", o.Sealer.String())
		}
		if g, err = ledger.LoadGame(ctx, o.DB, o.Game); err != nil {
			return nil, err
		}
	}
	secret, err := unseal(ctx, o.Sealer, o.Game, g.Sealed)
	if err != nil {
		return nil, err
	}
	chain := newCheckpoints(secret, g.Length, stride)
	if chain.Commitment() != g.Commitment {
		return nil, fmt.Errorf("keeper: game %q: the sealed secret does not lead to the published commitment", o.Game)
	}
	return chain, nil
}

// createGame makes the game's chain: a fresh secret, sealed, stored with its
// commitment. If another keeper creates the game first, its chain stands.
func createGame(ctx context.Context, o Options, log *slog.Logger) (ledger.Game, error) {
	if o.ChainLength < 1 {
		return ledger.Game{}, errors.New("keeper: chain length must be positive")
	}
	secret := fair.RandomSeed()
	fresh := newCheckpoints(secret, o.ChainLength, stride)
	sealed, err := seal(ctx, o.Sealer, o.Game, secret)
	if err != nil {
		return ledger.Game{}, err
	}
	err = ledger.CreateGame(ctx, o.DB, ledger.Game{
		Name: o.Game, Salt: o.Salt, Length: o.ChainLength, Commitment: fresh.Commitment(), Sealed: sealed,
	})
	if err != nil {
		return ledger.Game{}, err
	}
	g, err := ledger.LoadGame(ctx, o.DB, o.Game)
	if err == nil && g.Commitment == fresh.Commitment() {
		log.Info("created the game's hash chain: publish its commitment before round 1",
			"rounds", o.ChainLength, "commitment", g.Commitment.String())
	}
	return g, err
}

type server struct {
	db    *pgxpool.Pool
	game  string
	chain *checkpoints
	log   *slog.Logger
}

func (k *server) handle(m *nats.Msg) {
	reply := func(r SeedReply) {
		b, _ := json.Marshal(r)
		_ = m.Respond(b)
	}
	refuse := func(code, msg string) { reply(SeedReply{Error: &Error{Code: code, Message: msg}}) }

	var req SeedRequest
	if err := json.Unmarshal(m.Data, &req); err != nil || req.Round == 0 || req.Token == 0 {
		refuse(CodeBadRequest, "want a round and a fencing token")
		return
	}
	if req.Round > k.chain.Len() {
		refuse(CodeExhausted, fmt.Sprintf("the chain has %d rounds", k.chain.Len()))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	status, err := ledger.ReleaseSeed(ctx, k.db, k.game, req.Round, req.Token, req.Holder)
	if err != nil {
		k.log.Warn("could not check a seed request", "round", req.Round, "token", req.Token, "err", err)
		refuse(CodeUnavailable, "the keeper cannot reach its database")
		return
	}
	if status != "ok" {
		k.log.Warn("refused a seed request", "round", req.Round, "token", req.Token, "holder", req.Holder, "status", status)
		refuse(status, refusals[status])
		return
	}
	seed, err := k.chain.Seed(req.Round)
	if err != nil {
		refuse(CodeExhausted, err.Error())
		return
	}
	k.log.Debug("released a seed", "round", req.Round, "token", req.Token, "holder", req.Holder)
	reply(SeedReply{Seed: &seed})
}

var refusals = map[string]string{
	CodeFenced:   "this engine is not the game's engine",
	CodeNotOpen:  "the round is not the game's newest open round",
	CodeReleased: "the round's seed went to another engine",
}
