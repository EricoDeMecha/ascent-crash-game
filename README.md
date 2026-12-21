# Ascent: a multiplayer crash game

> [!NOTE]
> **This project is a study in scaling a near-real-time system.** A crash game is the
> test case: thousands of players act within milliseconds of one shared moment, every
> decision must happen in one agreed order, and every cent must still balance after
> crashes and failovers. The project is not a gambling product. See the
> [disclaimer](#disclaimer).

A real-time multiplayer crash game. Each round a multiplier climbs from 1.00x and
players cash out whenever they like; anyone still in when it crashes loses their stake.
The crash point of every round is fixed in advance by a published hash chain, and any
player can verify it in the browser.

The backend is written in Go, on NATS and JetStream, with a Postgres double-entry
ledger. The client is TypeScript with PixiJS. A single command starts the whole game
with 600 bots to play against.

![A round in progress: a player has just cashed out at 2.60x while 89 players are still in](docs/screenshots/game.jpg)

## Contents

- [Features](#features)
- [Screenshots](#screenshots)
- [Quick start](#quick-start)
- [Architecture](#architecture)
- [How it scales](#how-it-scales)
- [Game rules and fairness](#game-rules-and-fairness)
- [Configuration](#configuration)
- [Client protocol](#client-protocol)
- [Development](#development)
- [Project layout](#project-layout)
- [Disclaimer](#disclaimer)
- [License](#license)

## Features

### Gameplay

- [x] Live rounds on an exponential curve, `m(t) = e^(k·t)`, with a 5-second betting window
- [x] Manual cash-out at any moment, or automatic cash-out at a chosen multiplier
- [x] One bet per player per round. A bet made after betting closes waits for the next round.
- [x] Published rules: a 3% house edge, bet limits, a maximum profit per bet, a maximum
      multiplier and a cap on what the house can lose in one round
- [x] 600 bots with five playing styles, all starting with the same balance as you
- [x] Live standings by balance, with your rank among all players

### Provably fair

- [x] Server seeds come from a reverse SHA-256 hash chain, committed before the first round
- [x] Each round's seed hash is published before betting opens, and the seed is revealed when the round ends
- [x] Players' client seeds: the crash point is SHA-512 of the server seed and the first three
      bettors' seeds, as in Spribe's games, so nobody knows it until those bets are in.
      The older salted scheme remains a setting.
- [x] Verification in the browser with WebCrypto: it checks the chain link, the published
      hash and the crash point, without trusting the server
- [x] The chain secret is held by one process, the keeper, and stored only sealed by Vault
      Transit or a local key. Engines get one round's seed at a time and check it against the commitment.

### Game client

- [x] PixiJS v8 stage: starfield, glowing curve, comet trail, an explosion at the crash,
      and a countdown ring while betting is open
- [x] All bets with a live "still in" count, your own bets, standings, crash history and session results
- [x] Bet controls with quick amounts and auto cash-out; one button that bets, cashes out
      or cancels, also on the Space key
- [x] Responsive layout for phones
- [x] Clock sync, reconnects with backoff, retry-safe bet ids, versioned balances, and
      reloads itself when the server is updated

### Backend

- [x] An engine per game that runs rounds in memory and makes every decision in one place
- [x] WebSocket gateways that scale out horizontally behind a load balancer
- [x] A Postgres double-entry ledger, fed exactly once from a JetStream event log
- [x] Engine failover: leader election with fencing tokens. A standby takes over and
      interrupted rounds are refunded.
- [x] Stakes that never reached a round are refunded automatically
- [x] Rate limits, message size limits and slow-client protection at the edge

### Operations

- [x] A house dashboard: the live round and the house's exposure, profit, return to players,
      crash-point distribution, players and system health
- [x] One configuration file for every service, with environment variables and validation at startup
- [x] A Makefile to start and stop the infrastructure and the services
- [x] A Monte Carlo simulator for the crash distribution and full rounds

### Not yet included

- [ ] Production authentication. Players are identified by name, for development only.
- [ ] Deposits and withdrawals. Balances are play money.
- [ ] NATS authentication. The bus is trusted: anyone on it could send commands or read
      the keeper's replies, so production needs per-service NATS credentials.
- [ ] Load testing at production scale

## Screenshots

| | |
|---|---|
| ![Betting: countdown to the next round](docs/screenshots/betting.jpg) | ![The crash](docs/screenshots/crash.jpg) |
| **Betting.** Players place bets during the countdown. | **The crash.** Everyone still in loses their stake. |
| ![Standings](docs/screenshots/standings.jpg) | ![Provably fair verification](docs/screenshots/fairness.jpg) |
| **Standings.** Players are ranked by balance, since everyone starts equal. | **Provably fair.** The browser verifies every round. |
| ![House dashboard](docs/screenshots/dashboard.jpg) | <img src="docs/screenshots/mobile.jpg" alt="Phone layout" width="260"> |
| **House dashboard.** The live round, profit, return to players and system health. | **Phone layout** |

## Quick start

You need Go 1.26 and Docker.

```sh
make up        # Postgres and NATS in Docker, then the game with 600 bots
               # play at http://127.0.0.1:8080
make admin     # print the house dashboard link
make logs      # follow the logs
make down      # stop everything; balances are kept
```

`make up` runs a keeper inside the game process, sealing with a local key it keeps in
`~/.cache/crashgame` (one per database). Use `make up KMS=vault` to seal with the Vault in
docker compose instead. A game stays with the KMS it was sealed with.

To try it without Docker, run `make play-mem` or `go run ./cmd/dev`. Balances are then
kept in memory and reset on restart.

| Option | Default | |
|---|---|---|
| `BOTS=200` | 600 | number of bots |
| `ARGS='-fast'` | off | a curve five times faster, for quick testing |
| `ARGS='-deposit 500'` | 1000 | starting balance, in dollars |

`make help` lists every target.

## Architecture

```
                 ┌──────────────┐
 browsers ──WS──►│ gateway  × N │◄─── crash.<game>.events ───┐
                 └──────┬───────┘                            │
                        │ NATS request/reply                 │
                        ▼                                    │
                 ┌──────────────┐  lease (NATS KV)    ┌──────┴───────┐
                 │ engine       │────────────────────►│ JetStream    │
                 │ leader       │  publish events     │ CRASH_EVENTS │
                 │ + standbys   │────────────────────►└──────┬───────┘
                 └──┬───────┬───┘                            │ applied exactly once
     round's seed   │       │ stake debit (SQL)              ▼
     (request/reply)▼       │                         ┌──────────────┐
                 ┌──────────┴───┐                     │              │
                 │ keeper       │─── may I release? ─►│ Postgres     │◄── ledger service
                 └──────┬───────┘                     │              │
                        │ seal / open                 └──────────────┘
                        ▼
                 ┌──────────────┐
                 │ Vault Transit│
                 └──────────────┘
```

| Service | Role |
|---|---|
| **Engine** (`cmd/engined`) | Runs the rounds of one game. A single goroutine owns the current round, so cash-outs and the crash are decided in one order, with no locks. Rounds are a pure state machine that takes the time as input; the simulator uses the same code. Two or more run per game: one leads and the rest stand by. |
| **Gateway** (`cmd/gateway`) | Holds the players' WebSocket connections, forwards bets and cash-outs to the engine, and fans out round events. Clients draw the curve themselves from the round's start time and growth rate; only the server decides cash-outs. |
| **Keeper** (`cmd/keeper`) | Holds the hash-chain secret, the one value that reveals every future crash point. It is stored in Postgres only sealed by Vault Transit (or a local key in development), and only the keeper can open it. It creates the game, and hands each round's seed to the leading engine once the round is recorded open. See [Keeping the chain secret](#keeping-the-chain-secret). |
| **Ledger** (`cmd/ledger`) | Applies the event log to Postgres: payouts, refunds, round results. It answers balance requests and pushes balance changes to gateways. It also serves the dashboard's statistics. |
| **NATS + JetStream** | Commands are request/reply; round events are pub/sub. Money-moving events are made durable in JetStream before the player is told the outcome. A NATS key-value bucket holds the engine leases. |
| **Postgres** | Double-entry books: every transfer is two entries that sum to zero, with an idempotency key and at most one settlement per bet. |

**A bet, end to end**

1. The gateway forwards the bet to the engine.
2. The engine debits the stake in Postgres before the bet reaches the round, so the
   round itself never waits on the database.
3. The engine records `BetPlaced` in JetStream, then confirms the bet.
4. On a cash-out, the engine records `CashedOut` in JetStream and answers. The ledger
   credits the payout from the log, and gateways push the new balance.
5. When the round ends, its seed is revealed and the next round opens.

**Failure handling**

- **Engine crash:** a standby takes the lease within its TTL, 6 seconds by default.
  The round that was interrupted is voided and its unpaid stakes are refunded.
- **Stalled leader:** a leader that comes back after losing its lease is fenced. Its
  stake debits and round openings are refused by token in Postgres, and gateways
  ignore its events.
- **Keeper down:** the game pauses between rounds: the engine retries every second and
  continues when the keeper is back. No round is skipped or voided.
- **Graceful shutdown:** the leader finishes the running round, then hands over within
  about 0.2 seconds.
- **Missed events:** a gateway that detects a gap in the event sequence, or a new engine,
  fetches a snapshot and resyncs its clients.
- **Ledger:** the ledger saves its stream position in the same transaction as the money.
  After a crash it resumes exactly where it stopped, and a second ledger can run as a hot
  standby.

## How it scales

The design keeps the hot path in memory and in NATS, and puts no shared lock or hot row
on the path of a bet.

**Players: add gateways.** Any gateway can serve any player, and every gateway receives
the same round events from NATS, so connections scale by adding gateways behind a load
balancer. A gateway's work per client doesn't grow with the number of bets:

- Bets and cash-outs go out every 100 ms as running totals plus the 20 largest new
  entries. Twenty thousand simultaneous cash-outs cost each client one small message,
  not twenty thousand.
- No multiplier ticks are sent. Clients animate the curve locally, with a corrected clock.
- Each connection has its own reader, writer and bounded send queue. A client that falls
  behind is disconnected rather than allowed to stall the others.
- Per-connection rate limits, a 4 KB message limit and at most 4 requests in flight
  bound what one client can cost.

**Games: add engines.** One engine leads each game. Games are independent and their
NATS subjects are namespaced by game, so more games means more engines. Within a game,
the round runs in memory on a single goroutine. The engine serves up to 1,024 requests
at a time and answers "busy" immediately beyond that, rather than queueing.

**Money: Postgres.** Each bet is one synchronous debit, and each cash-out one credit
applied from the log, so bets per second are ultimately bounded by Postgres write
throughput. The schema keeps that throughput high:

- Only the player's own balance row is locked, so different players never contend.
- The house balance is the sum of its entries, not a single row that every bet would
  update.
- Every transfer is idempotent, so retries and replays are safe without coordination.
- The ledger applies the event log in batches, and a standby ledger can run beside it.

**Messaging: NATS.** NATS clusters horizontally. The event stream's replication factor
is a setting: `nats.replicas`, which should be 3 in production.

**Bounded risk.** The per-round loss cap, the maximum profit per bet and the maximum
multiplier bound what any single round can cost the house, however many players are in it.

## Game rules and fairness

Money is stored as integer cents and multipliers as integer hundredths (`250` = 2.50x).
No floating point touches a balance.

| Rule | Behaviour |
|---|---|
| Crash point | `floor(100·(1−e)/(1−r))`, at least 1.00x, where `r` is 52 bits divided by 2⁵². This gives `P(crash ≥ x) = (1−e)/x`. The 52 bits are the first 13 hex digits of `SHA-512(seed ‖ client seed 1 ‖ client seed 2 ‖ client seed 3)`, or with `fairness: salted`, the top bits of `HMAC-SHA256(seed, salt)`. |
| Client seeds | Each browser makes its own and sends it with every bet. The first three bets of a round that carry one count, in the order the engine received them. They are fixed when betting closes, and so is the crash point. |
| Return to players | Exactly `1 − e` for every cash-out target: 97% at the default 3% edge |
| Auto cash-out at `T` | Wins if `T ≤ crash`, and pays exactly `T` |
| Manual cash-out | Wins if the server receives it before the crash. It pays the curve's value at that moment, rounded down. |
| Curve | `m(t) = e^(k·t)`, `k = 0.00006/ms` by default: 2x after about 11.5 seconds |
| Max profit per bet | The bet cashes out automatically where its profit would exceed the limit |
| Max multiplier | The round stops there and pays everyone still in |
| Max loss per round | Once the round's payouts would exceed its stakes by this amount, everyone still in is cashed out |
| Instant crash | About 3.96% of rounds crash at 1.00x at the default edge |

**Verification.** Seeds form a chain where `sha256(seed[n]) = seed[n−1]`. Before a
round takes bets, the server publishes the hash of its seed. When the round ends it
reveals the seed and the client seeds that counted, with their players' names masked.
Anyone can then check three things: the seed hashes to the published value, it links to
the previous round's seed, and with the client seeds it produces exactly the announced
crash point. The game page runs these checks for any round in the history, and shows
the combined hash, its first 13 hex digits and their decimal value, as Spribe's panel does.
Each round records its scheme, so rounds played under the salted scheme still verify.

**Trade-off.** With client seeds, nobody can know a round's outcome before its bets are
in, not even with the keeper's secret. But the server decides which bets come first. If
the house controls one of the first three bettors, such as a bot account, it can try
seeds for that account until it gets the outcome it wants, because it knows its own
server seed. The salted scheme leaves the house no such choice: every outcome is fixed
before round 1. In this game the 600 bots are usually the first three bettors.

### Keeping the chain secret

The chain's last link is the secret behind every server seed. Under the salted scheme,
whoever has it can see every round's outcome in advance. With client seeds they need the
round's first three bets too, but anyone who can see bets arrive, such as an insider on
the bus, learns the outcome before the round runs. Either way nobody could tell, because
every round still verifies. So:

- **One holder.** Only the keeper can open the secret. Engines, the ledger and the
  gateways never see it, and the keeper needs nothing but its database and its KMS.
- **Sealed at rest.** The `games` table stores the secret sealed by Vault's Transit
  engine, whose key never leaves Vault. Dumps, backups and replicas hold only ciphertext,
  and the keeper's Vault token may do nothing but encrypt and decrypt with that key.
- **One round at a time.** Postgres decides each release (`ledger_release_seed`): only the
  leading engine, by its fencing token, and only for the newest round, once it is
  recorded open. An engine that has been broken into therefore learns the round in
  play, which it must know anyway, and nothing more. To get a later seed it would have to
  open that round, and a round once opened is never played again. Every release is
  recorded in `seed_releases`.
- **Checked by the engine.** The engine hashes each seed it receives back to the
  published commitment before playing it, so a wrong or tampered keeper stops the game
  rather than playing rounds that players could not verify.

The keeper keeps a checkpoint every 1,024 links (31 KB for a million rounds), so no seed
costs more than 1,024 hashes. A game created before the keeper, with its secret in plain
text, is sealed when the keeper first starts. Backups taken before then still hold the
secret, so if those could have leaked, start a new game with a new chain.

Still trusted: the NATS bus (see [Not yet included](#not-yet-included)) and whoever can
use the keeper's Vault token. Running the keeper in a hardware enclave, such as Nitro
Enclaves with a key policy tied to its attestation, would take even its own host out of
the trust boundary.

## Configuration

Every service reads `crash.yaml`. That file documents each setting, and a test keeps it
in step with the built-in defaults. Flags override the file, and values may read the
environment as `${VAR}` or `${VAR:-default}`. Unknown keys are errors, so a misspelled
setting fails at startup.

| Section | Highlights |
|---|---|
| `game` | `house_edge` (3%), `betting_window` (5s), `curve_k`, `min_bet`, `max_bet`, `max_profit`, `max_round_loss`, `max_multiplier`, `starting_balance`, `fairness` (`client_seeds` or `salted`), `salt` |
| `engine` | `lease_ttl` (6s): how long a game is down before a standby takes over |
| `keeper` | `kms`: `local` (`local_key`, from `$CRASH_SEAL_KEY`) or `vault` (`vault.addr`, `vault.token` from `$VAULT_ADDR` and `$VAULT_TOKEN`, `vault.mount`, `vault.key`) |
| `gateway` | `flush_interval`, `feed_size`, `send_buffer`, rate limits, `origins` |
| `nats` | `url`, `replicas`, `retention` |
| `database` | `url`, from `$CRASH_DATABASE_URL` |
| `admin` | `token`, from `$CRASH_ADMIN_TOKEN`. The dashboard is off without one. |

Money is written in dollars (`max_bet: 10_000`), multipliers with an x (`1000000x`) and
the edge as a percentage. All are parsed exactly. `make config` prints the effective
configuration, with the database password masked.

## Client protocol

JSON over WebSocket. Multipliers are hundredths, money is cents, and times are server
Unix milliseconds.

| Direction | Message |
|---|---|
| → | `{"type":"bet","id":"r42-a","amount":500,"auto_cashout":200,"client_seed":"f124500528e61b756426"}` (`auto_cashout` is optional; `client_seed` is 1–64 letters or digits) |
| → | `{"type":"cashout","id":"c1","bet":"r42-a"}` |
| → | `{"type":"time","t":<client ms>}` (clock sync) |
| ← | `hello` / `state`: the full picture, including the rules, your bet and recent crashes |
| ← | `round_opened` (`seed_hash`), `round_started` (`started_at`, `k`), `round_ended` (`crash`, `seed`, `scheme`, `client_seeds`), `round_aborted` |
| ← | `bets` / `cashouts`: the round's `count` and `total`, plus the largest new entries |
| ← | `bet_update`: your bet changed (placed, cashed out, lost or refunded) |
| ← | `balance` (`balance`, `version`): keep the highest version |
| ← | `leaderboard`: the top players by balance, and your rank |
| ← | `result`: the answer to each request, with `ok`, `bet` and `error{code,message}` |

Bet ids are idempotency keys: resending a bet with the same id never places it twice.
A `timeout` error means the outcome is unknown, so resend the same id.

## Development

```sh
make test         # Go tests with the race detector, and the client type check
make web          # build the client into cmd/dev/web (needs Node 20 or later)
make web-dev      # client with hot reload on :5173, against a running game
go run ./cmd/sim  # Monte Carlo: crash distribution and full rounds
```

The Postgres tests run when `CRASH_TEST_DATABASE_URL` points to a server where they may
create databases, and the Vault test when `CRASH_TEST_VAULT_ADDR` and
`CRASH_TEST_VAULT_TOKEN` are set (`http://127.0.0.1:8200` and `dev-keeper-token` with
docker compose):

```sh
docker run -d --rm --name crash-pg-test -e POSTGRES_PASSWORD=test -p 127.0.0.1:5433:5432 \
  --tmpfs /var/lib/postgresql postgres:18-alpine -c fsync=off
CRASH_TEST_DATABASE_URL=postgres://postgres:test@127.0.0.1:5433/postgres make test
```

To run the services as separate processes, the way they deploy:

```sh
export CRASH_ADMIN_TOKEN=$(openssl rand -hex 16)   # optional: enables the dashboard
make stack-up     # ledger, keeper (sealing with Vault), two engines (leader and standby) and a gateway
make status
make stack-down   # the leading engine finishes its round first
```

The built client is committed in `cmd/dev/web` and embedded in the dev binary, so
running the game needs no Node.

## Project layout

```
cmd/dev           everything in one process: embedded NATS, engine, gateway, ledger, bots
cmd/engined       the engine for one game
cmd/gateway       the WebSocket gateway
cmd/ledger        the ledger service
cmd/keeper        the keeper: the chain secret, sealed, released one round at a time
cmd/sim           Monte Carlo simulator
cmd/demo          the engine alone, verifying every seed
internal/fair     hash chain, crash points, verification
internal/engine   curve, round state machine, engine actor, events
internal/gateway  connections, fan-out, feeds, resync, dashboard API
internal/bus      NATS subjects, wire format, engine server and client
internal/ledger   Postgres schema, wallet, event-log writer, statistics
internal/keeper   the keeper, its KMS sealers (Vault Transit, local key) and the engine's client
internal/lease    leader election with fencing tokens
internal/wallet   wallet interface and in-memory wallet
internal/config   crash.yaml loading and validation
internal/app      service wiring shared by the commands
web/              game client and house dashboard (TypeScript, PixiJS, Vite)
vault/            the development Vault that docker compose runs
crash.yaml        configuration
Makefile          infrastructure and service control
```

## Disclaimer

This is a study project on how to design and scale a near-real-time system. It is
shared for learning and research, not as a product.

- **Not for gambling.** It is not intended to be operated as a gambling service. It uses
  play money only, and it has no real authentication, payments, identity checks or
  responsible-gambling controls.
- **Real money needs more than code.** Taking real money would require a gambling
  licence in every jurisdiction served, and the controls those licences demand.
- **No warranty.** The code is provided as is. The scaling design has not been load
  tested at production scale, so treat its claims as design intent, not measured results.

## License

Released under the [MIT License](LICENSE).
