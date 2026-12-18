# crashgame

The engine, network layer, ledger and simulation behind a multiplayer crash game. Each
round a multiplier climbs from 1.00x, players cash out whenever they like, and
anyone still in when it crashes loses their stake.

```
internal/fair     hash chain, crash-point derivation, verification
internal/engine   curve, Round state machine, Engine (live actor), events, snapshots
internal/wallet   Wallet interface with idempotency keys; in-memory and dev faucet wallets
internal/bus      NATS subjects, wire format, engine-side server, gateway-side client
internal/gateway  WebSocket edge: connections, fan-out, feeds, resync
internal/ledger   Postgres double-entry ledger: schema, wallet, event-log writer, balances
internal/lease    leader election per game through a NATS key-value lease, with fencing tokens
internal/config   crash.yaml: one config file for every binary, with flag overrides
internal/app      process wiring shared by the commands
cmd/engined       one game's engine on NATS (run two or more: one leads, the rest stand by)
cmd/gateway       WebSocket gateway on NATS (run many)
cmd/ledger        applies the event log to Postgres, answers balance requests
cmd/dev           everything in one process: embedded NATS, engine, gateway, 600 bots, the
                  game page (and the ledger, with -db)
web/              the browser client and the house dashboard: TypeScript, PixiJS v8, Vite;
                  builds into cmd/dev/web
crash.yaml        configuration, every setting documented
Makefile          start and stop the infrastructure and the game: `make help`
cmd/sim           Monte Carlo: crash distribution, and full rounds through the engine
cmd/demo          engine alone on the real clock with bots, verifying every seed
```

## Play against 600 bots

```sh
make up        # Postgres + NATS in docker, then the game with 600 bots in the background
               # open http://127.0.0.1:8080 and pick a name
make logs      # follow it
make admin     # print the house dashboard link
make down      # stop the game, then docker; balances are kept for next time
```

`make play` runs the same in the foreground, and `make play-mem` runs it with no
database at all. Without make:

```sh
docker compose up -d postgres            # just Postgres: cmd/dev runs its own NATS
go run ./cmd/dev -db postgres://crash:crash@127.0.0.1:5432/crash
```

You and 600 bots play the same rounds. Everyone, you included, gets the same starting
balance the moment they connect: $1,000, or whatever `-deposit` says. The side panel
shows the standings, the top 10 by balance and your rank, every 3 seconds. Since
everyone started equal, the balance is the score.

Without `-db` it runs entirely in memory: nothing to install, but the balances reset
when you stop it. With `-db` they persist, so you can stop and come back with the same
name. A deposit is only ever granted once per name.

| Flag | `crash.yaml` | Default | |
|---|---|---|---|
| `-bots` | `dev.bots` | 600 | bots playing alongside you |
| `-deposit` | `game.starting_balance` | 1000 | starting balance in dollars, the same for everyone |
| `-betting` | `game.betting_window` | 5s | betting window |
| `-fast` | `dev.fast` | off | curve 5× faster: 2x at about 2.3s instead of 11.5s |
| `-db` | `database.url` | in memory | Postgres URL; balances persist |

With make: `make up BOTS=200 ARGS='-fast -deposit 500'`.

Each bot gets a personality at random, then sticks to it. Stakes are a share of its
current balance, so bots that lose bet less and the broke ones sit out.

| Style | Share | Stake | Aims for | Cashes out by hand |
|---|---|---|---|---|
| cautious | 30% | 1–3% | 1.10–1.60x | 20% |
| steady | 30% | 2–4% | 1.5–3x | 40% |
| hunter | 20% | 0.5–2% | 3–30x | 10% |
| gambler | 15% | 5–15% | 1.2–2.5x | 60% |
| whale | 5% | 10–25% | 1.05–1.5x, every other round | 20% |

Bots bet at random moments across the betting window and press cash-out with a human
reaction delay. They use the same WebSocket protocol as the page, and the server
treats them like any other player. In testing, about 480 of the 600 bet in each round.

## The game page

`web/` is the client: TypeScript, PixiJS v8 for the stage, plain DOM for the panels.

- **Stage:** a drifting starfield, the curve with its glow and gradient fill, a comet head
  shedding a particle trail, axes that rescale smoothly as the multiplier climbs,
  cash-out tags on the curve, and an explosion with screen shake at the crash. During
  betting, a countdown ring. The crash stays on screen for about 2s while the next
  round already takes bets.
- **Panels:** the bets list (largest first, highlighted as players cash out), your own
  recent bets, the standings, the crash history, and a session summary.
- **Bet controls:** amount stepper and quick chips, optional auto cash-out, and one button
  whose colour says what it does: bet, cash out with the live value, or cancel a bet
  queued for the next round. A bet pressed after betting closes waits for the next
  round. Space presses it.
- **Provably fair:** click any round in the history. Your browser checks the revealed
  seed with WebCrypto: SHA-256 links it to the previous round, it matches the hash it
  saw published before the round took bets, and HMAC-SHA256 with the public salt gives
  exactly the crash point the server announced.
- Clock sync from the lowest-latency round trips, reconnects with backoff, bet ids
  that make a retried bet safe, and balances that only move forward by version.

The built client is committed in `cmd/dev/web` and embedded in the binary, so
`go run ./cmd/dev` needs no Node. To change it (Node 20 or later):

```sh
make web       # npm ci + build into cmd/dev/web
make web-dev   # hot reload on http://127.0.0.1:5173 (and /admin.html), proxying to the game on :8080
```

The standalone gateway serves the same page with `-web cmd/dev/web` (`gateway.web`).

## The house dashboard

`/admin` is the house's view of the game. `make up` prints the link, and `make admin`
prints it again. cmd/dev makes up a token on each run and logs the link with the token
in it. The token travels in the URL fragment, so it never reaches the server's access
logs, and the page moves it into session storage.

- **Key figures:** the house result (stakes taken minus payouts) all time and over 24h,
  return to players against the expected 97% at the 3% edge (hold is the complement), wagered, bets,
  rounds and aborted rounds, players (online and broke), and what players hold
  against what they were granted.
- **Live round:** the multiplier, players, how many are still in, stake riding, and
  what the house would be at if everyone still in cashed out now. A meter shows that
  against the round loss cap (`game.max_round_loss`), turning amber at 50% and red at 80%.
- **Health:**
  - **Engine:** whether the gateway is in sync with it.
  - **Ledger:** how far it is behind the event stream.
  - **Unplaced stakes:** stakes debited over a minute ago that are not yet in a round.
  - **Books:** whether every entry still sums to zero. This audit runs at most once a minute.
  - **Leadership:** the engine lease token, and any takeover seen while the page is open.
- **Charts:** the cumulative house result, the result of each round as won/lost bars,
  and crash points against the distribution the edge predicts. Every chart has hover
  details, and the distribution chart also has a table.
- **Tables:** recent rounds, the top winners and losers against their deposits, and the
  biggest wins of the last 500 rounds.

The gateway serves the API at `/admin/api/live` and `/admin/api/stats`. It reads the live
figures from its own state and the history from the ledger, over NATS, cached for 3s.
Both endpoints take `Authorization: Bearer <token>`. With no token configured
(`admin.token`, or `$CRASH_ADMIN_TOKEN` through crash.yaml), the standalone gateway
serves no dashboard at all. For `make stack-up`, export `CRASH_ADMIN_TOKEN` first.

Without a database (`make play-mem`) there is no ledger to ask. The dashboard says so
and builds its figures from the rounds the gateway has seen since it started, up to
500. Player and audit figures are then left out.

## Configuration

Every binary reads `crash.yaml` from the working directory, or the file named by
`-config` or `$CRASH_CONFIG`. Flags override it, and anything it leaves out takes the
built-in default. The file in the repository lists every setting with a comment, and a
test keeps it equal to the code's defaults, so it cannot drift.

- Money is in dollars (`min_bet: 0.10`, `max_bet: 10_000`), multipliers have an x
  (`max_multiplier: 1000000x`), the edge is a percentage (`house_edge: 3%`). All are
  parsed exactly, to cents, hundredths and basis points.
- `${VAR}` and `${VAR:-default}` read the environment. The database URL is
  `${CRASH_DATABASE_URL}`, so the password stays out of the file.
- Unknown keys are errors, so a misspelled setting fails at startup.
- `-print-config` prints the effective configuration, flags included, with the
  database password masked. `make config` does the same.

The `game` section is the published rules: edge, curve, bet limits, max profit, round
loss cap. Clients receive the limits and the public salt in `hello`.

## Development

```sh
make test                                # go test -race ./... and the client type check
go run ./cmd/dev -bots 30 -fast          # then open http://127.0.0.1:8080
go run ./cmd/sim                         # both simulation modes, about 3s
```

With `-db`, `cmd/dev` keeps its JetStream store in `~/.cache/crashgame/`, one
directory per database URL, because the ledger's position refers to that stream.

The ledger tests need a Postgres server where the user may create databases. Each
test creates its own database and drops it afterwards. Without the variable, those
tests are skipped:

```sh
docker run -d --rm --name crash-pg-test -e POSTGRES_PASSWORD=test -p 127.0.0.1:5433:5432 \
  --tmpfs /var/lib/postgresql postgres:18-alpine -c fsync=off
CRASH_TEST_DATABASE_URL=postgres://postgres:test@127.0.0.1:5433/postgres go test -race ./...
```

As separate processes, the way they deploy:

```sh
make stack-up     # ledger, two engines (leader + standby) and a gateway with the page
make status
make stack-down   # SIGTERM: the leading engine finishes its round first
```

This mode uses its own database, `crash_stack`, because its event stream (in the
compose NATS) is not the one `make up` uses. By hand:

```sh
docker compose up -d
export CRASH_DATABASE_URL=postgres://crash:crash@127.0.0.1:5432/crash_stack
go run ./cmd/ledger                                   # one or two (a standby)
go run ./cmd/engined -salt my-public-salt -grant 1000    # -grant: play money, in dollars
go run ./cmd/engined -salt my-public-salt -grant 1000    # a standby for the same game
go run ./cmd/gateway -dev-auth -addr :8080 -web cmd/dev/web
go run ./cmd/gateway -dev-auth -addr :8081            # as many as you like
```

Settings these flags leave out come from `crash.yaml`.

`cmd/engined` without `-db` still runs with in-memory balances, as before. It has no
lease in that mode, so run only one.

The module targets Go 1.26. The embedded NATS server used by tests and `cmd/dev` is
pinned to v2.15.3, because v2.15.4 requires Go 1.27.

## Game rules as implemented

Multipliers are fixed-point hundredths (`250` = 2.50x) and money is int64 cents. No
floats touch balances.

| Rule | Behavior |
|---|---|
| Crash point | `floor(100·(1−e)/(1−r))`, at least 1.00x, with `r` taken from 52 bits of `HMAC-SHA256(seed, salt)`. This gives `P(crash ≥ x) = (1−e)/x` |
| Auto cash-out at `T` | Wins iff `T ≤ crash`, and pays exactly `T` |
| Manual cash-out | Wins iff the **server receives it** before the crash instant; pays the curve's value at that moment, rounded down |
| Curve | `m(t) = e^(K·t)`, `K = 0.00006/ms` by default (2x at 11.5s). Clients animate it from `RoundStarted.At` and `K` |
| Max profit per bet | The bet auto cash-outs where its profit would exceed `MaxProfit` |
| Max multiplier | The round stops there and pays everyone still in at the cap |
| Max loss per round | Once paying everyone still in at the current multiplier would make the round's payouts exceed its stakes by `MaxRoundLoss` ($10M by default), everyone still in is cashed out there. In a simulation with a $20k cap, the worst round lost $19,999.94 |
| One bet per user per round | Bet IDs are idempotency keys, unique per player across all games and rounds: an id reused in a later round or another game is refused (`duplicate_request`), so clients should use UUIDs |

Two corrections to the earlier design notes, both confirmed by the simulation:

- **Ties go to the player** (`T ≤ crash`, not `T < crash`). With the strict rule a
  target `T` returns `(1−e)·T/(T+1)`, which is a hidden extra edge of almost 1% at
  1.01x. With `≤`, every target returns exactly `1−e`.
- **Instant busts at 1.00x happen more often than the edge.** At the default 3% edge
  they come ≈3.96% of the time, and at a 1% edge ≈1.98%. They are rounds whose raw value
  falls below 1.01x. The edge itself is still exactly what is configured.

## How the engine is built

**`Round` is a pure state machine.** It has no goroutines, timers or I/O; every method
takes `now`. The live engine drives it from the wall clock and the simulator drives
it with virtual time, so the simulation exercises the same code that runs in
production.

**`Engine` is a single actor per game.** One goroutine owns the current round, and
`PlaceBet` and `Cashout` send it commands over an unbuffered channel. Every decision
is made in one order with no locks, so a bet cannot be cashed out twice.

**Money flow**

- *Bet:* the wallet is debited **before** the command reaches the actor, so the actor
  never waits on the database. If the round rejects the bet (betting closed, second
  bet), the stake is refunded. A retried request never debits twice and is never
  accepted after a refund (`ErrDuplicateRequest`).
- *Payout:* the actor emits `CashedOut` to the `Sink`. With the ledger, the sink is
  the JetStream log and the ledger writer credits the payout (see below). Without
  it, `WalletSettler` credits the in-memory wallet using the key `payout:<round>:<bet>`.
- *Shutdown:* a cancel during betting aborts the round and refunds every bet, and the
  unrevealed seed is reused when the round is replayed. A cancel during a running
  round lets it finish, because aborting it would let players escape a losing round.

**Provable fairness.** `RoundOpened.SeedHash` is the previous link of the chain.
`RoundEnded.Seed` reveals this round's seed, which anyone can hash back to the
published commitment and feed to `fair.CrashPoint` to get the same crash. The demo
does this check after every round.

## Network layer

```
browser ──WebSocket──► gateway ×N ──NATS request/reply──► engine (one leader per game)
        ◄──────────── gateway ×N ◄──NATS crash.G.events── engine
```

**Bus (`internal/bus`).** Commands are NATS request/reply on `crash.<game>.cmd.{bet,
cashout,snapshot}`. The engine-side server handles each request in its own
goroutine, up to 1,024 at a time; beyond that it answers "busy" at once rather than
queue. NATS runs one subscription's handlers serially, and bets wait on the wallet,
so handling them inline would cap the game at one wallet round trip at a time.
Events go out on `crash.<game>.events`, each in an envelope with the engine instance
and a sequence number.

**Gateway (`internal/gateway`).**
- *One hub goroutine* owns a mirror of the current round and the set of connections,
  so nothing is locked. Each connection has its own reader, writer and a send queue
  of 256 messages. A client whose queue fills is disconnected ("slow consumer")
  rather than allowed to stall the hub.
- *Resync.* Core NATS is at-most-once. If the gateway sees a sequence gap or a new
  engine instance, it fetches a snapshot, replays the events that arrived meanwhile,
  and sends every client a fresh `state`. A gateway started before the engine just
  keeps retrying until the engine appears.
- *Batched feeds.* Bets and cash-outs go out every 100ms as running totals plus the
  20 largest new entries, so 20,000 simultaneous cash-outs cost each client one small
  message rather than 20,000. Owners get their own `bet_update` immediately.
- *No ticks.* Clients draw the curve from `started_at` and `k`, correcting their
  clock with `time` messages. The server alone decides cash-outs.
- *Abuse limits.* Messages are capped at 4 KB, 10 per second with a burst of 20, and
  4 requests in flight per connection.
- *Bet ids.* Clients choose them; the gateway prefixes the user (`alice/r42-a`), so
  ids can't collide across users and a retry with the same id is idempotent end to end.

### Client protocol

JSON text frames. Multipliers are hundredths, money is cents, and times are server
Unix milliseconds.

| Direction | Message |
|---|---|
| → | `{"type":"bet","id":"r42-a","amount":500,"auto_cashout":200}` (auto is optional) |
| → | `{"type":"cashout","id":"c1","bet":"r42-a"}` |
| → | `{"type":"time","t":<client ms>}` |
| ← | `hello` / `state`: full picture, including your bet and the last 20 crashes |
| ← | `round_opened`, `round_started` (`started_at`, `k`), `round_ended` (`crash`, `seed`), `round_aborted` |
| ← | `bets` / `cashouts`: `count` and `total` for the round, plus `recent` (largest new entries) |
| ← | `bet_update`: your bet changed (placed, cashed out, lost, refunded) |
| ← | `balance` (`balance`, `version`): sent on connect and after every change; keep the highest version |
| ← | `leaderboard` (`players`, `top`, `you`): standings by balance every 3s; each entry has `user`, `balance`, `rank` |
| ← | `result` for every request: `ok`, `bet`, `error{code,message}` |

Error codes: `invalid_bet`, `betting_closed`, `already_bet`, `bet_id_conflict`,
`no_such_bet`, `round_not_running`, `bet_not_active`, `duplicate_request` (a bet id
already used, and that bet is not in this round), `insufficient_funds`,
`unavailable`, `timeout` (the outcome is unknown; resend the same id), `internal`,
`bad_request`, `rate_limited`, `too_many_requests`.

## Ledger

```
engine ──debit (SQL, synchronous)──────────────────────────► Postgres
engine ──events──► JetStream CRASH_EVENTS ──► ledger writer ──► Postgres
                                                     └──balance──► NATS ──► gateways ──► client
```

**Double entry.** Every movement of money is one `transfers` row with a unique
idempotency key and two `entries` rows that sum to zero. Each game has its own
house account. Only the player's row in `accounts` is updated in place, and locked
for it; the house balance is the sum of its entries. That way thousands of bets a
second never queue on one hot house row, and two transfers can't deadlock. A check
constraint stops a player's balance from going below zero, so a race can't overdraw
an account. All of this is in one plpgsql function, `ledger_transfer`, which returns
`ok`, `duplicate`, `already_settled`, `insufficient_funds` or `no_stake`.

**No money back without a stake.** A payout or refund is refused (`no_stake`) unless
the same player's stake for that bet was debited in the same game, and a refund must
equal the stake. Neither a bug nor old events replayed into a new database can
create money.

**Who writes what.**
- *Stakes* are debited by the engine, synchronously, before the bet reaches the round.
  The player must not be able to bet money they don't have, so this can't wait for a log.
- *Everything else* comes from the event log. The engine publishes each event to the
  `CRASH_EVENTS` JetStream stream with a message id for deduplication. It replies
  "accepted" or "cashed out" only once that event is stored. A single writer applies
  the stream in order:
  - `BetPlaced` tags the stake with its round.
  - `CashedOut` pays out.
  - `RoundAborted` refunds.
  - `RoundEnded` closes the round.
- *Rounds* are recorded by the engine before each one opens. That is how a restarted
  engine knows to continue at the next round.
- *The hash chain* is created once per game and stored in `games`. A restart
  continues the same chain and the same public commitment.

**At most one settlement per bet.** The `settlements` table holds one row per bet,
written by its payout or its refund, whichever comes first. The other one returns
`already_settled`. Unlike idempotency keys, this works across different kinds of
transfer, so a bet cannot be both paid out and refunded.

**Exactly once.** The writer saves its stream position in the same transaction as the
money, and resumes from it after a crash. Two writers can run at once: the position
row is locked, and the one that finds it moved drops its batch and catches up. That
makes a hot standby safe.

**The position belongs to one stream.** The writer records which stream its
position counts in. It stops with an error, rather than skipping payouts, in three
cases:
- the stream was deleted and created again (its numbering restarts at 1);
- events after the position expired (`MaxAge` is 7 days) or were deleted;
- there is a gap in the sequence.

To resume, an operator first accounts for the missing events, then runs
`ledger -adopt-stream` once to apply the stream as it is now. Replaying is safe
because every transfer is keyed.

**Crashes.**
- *Engine dies mid-round.* A standby takes over (see Failover below). When it opens
  its first round, every earlier round still `open` is voided, and every stake in it
  that was not already paid out is refunded. A player who cashed out keeps the
  payout; everyone else gets the stake back. No one loses to a round that never
  finished.
- *Engine dies between the debit and `BetPlaced`.* The stake has no round. The ledger
  refunds it automatically once it can prove the stake will never be placed. That
  takes three things: the stake is at least five minutes old; a round that opened more
  than a minute after the debit has been closed by the writer; and the engine always
  refunds a bet that can't reach its round within the 5-second request timeout. Both
  times come from the database clock. Stakes it can't yet prove (usually because the
  writer is behind) are logged as an error.
- *JetStream unavailable.* The engine can't make its events durable. Requests answer
  `timeout`, and nothing is confirmed to a player that isn't in the log.

**Balances to clients.** Each change to a player's balance gets a version and is
published on `crash.balance`. Gateways forward it to that player's connections. On
connect, the gateway asks `crash.balance.get`. Clients keep the balance with the
highest version, so pushes that arrive out of order don't matter.

**Verified.**
- Tests run against real Postgres and an embedded JetStream:
  - 50 concurrent bets against one balance: exactly the 14 it covers go through;
  - each event is applied once, even with two writers and republished duplicates;
  - interrupted rounds are voided and refunded;
  - the writer carries on across a NATS restart;
  - it stops on a replaced stream or a missing event, and adopts on request.
- One test runs the whole system end to end over WebSockets: ledger, engine,
  gateway and clients. After every test, the books are checked: entries sum to zero
  overall and per transfer, and every balance matches its entries.
- `cmd/dev -db` with 30 bots: run, stopped, run, `kill -9` mid-round, run. Every
  stake ended up placed, paid, lost or refunded, and the books balanced.

## Failover

Run two or more `engined` per game. They compete for the game's key in the
`CRASH_LEADERS` key-value bucket; one leads and the rest stand by.

**The lease.**
- The leader rewrites its key every TTL/4 (default TTL 6s). Each write only succeeds
  if the key is still at the revision the leader last wrote.
- The bucket expires a key TTL after its last write. A leader that dies, or loses
  NATS, gives the game up within the TTL.
- A standby tries to create the key every TTL/12. That only succeeds once the key is
  gone.
- A leader that can't renew for 2/3 of the TTL stops itself. That is a third of the
  TTL before the server could let a standby in.

**Fencing.** A leader that *stalls* (a long GC pause, a frozen VM) can wake up after
its key expired and before it notices. The lease can't stop that, so every lease
carries a fencing token: the key's revision when it was acquired, which grows with
every new leader. The new leader first claims the game in Postgres with its token.
From then on:

| What the old leader tries | What happens |
|---|---|
| Debit a stake | Refused: a shared advisory lock and a token check in the same statement. The claim takes that lock exclusively, so it waits for debits already past their check. |
| Open a round | Refused, the same way |
| Publish events | They reach the log, but can't move money wrongly. Its round was voided when the new leader opened one. A late `BetPlaced` is refunded on the spot, a late cash-out finds the stake already refunded, and a late `RoundEnded` leaves the round `void`. |
| Reach players | Gateways ignore events and snapshots with an epoch (token) below the newest they have seen |

The engine also stops at once when its lease is lost (`engine.Config.Halt`). It
doesn't finish or abort the round and publishes nothing more; its successor voids
the round.

**Handover.**
- *Leader dies:* the game is down for about the TTL. In the smoke test, with the
  default 6s TTL, a standby was running 6.2s after a `kill -9`. Interrupted stakes
  are refunded.
- *Leader gets SIGTERM:* it finishes the running round (or aborts one still taking
  bets), then deletes its key. A standby starts within a poll interval; it took about
  0.2s in testing. A round can run for minutes at high multipliers, so give the
  process a long shutdown grace period (Kubernetes `terminationGracePeriodSeconds`).
- *Gateways:* they notice the new engine instance from its first event and resync.
  Clients get a fresh `state`.

**Verified.**
- The lease, against real NATS: one leader at a time; release hands over in
  milliseconds; a leader cut off from NATS gave up 0.4–0.6s before a standby got
  in (TTL 1s); a refused renewal loses the lease; tokens grow across keys.
- The fence, against Postgres:
  - a replaced engine can't take stakes, open rounds or claim back;
  - a claim waits for a stake already in flight;
  - late events from a replaced engine move no money wrongly.
- End to end (`TestEngineFailover`), five runs in a row:
  - engine A is cut off from NATS with a bet in play; B takes over in about
    1.7s (TTL 1.5s);
  - the round is voided and the stake refunded;
  - a forged late event with A's epoch is ignored by the gateway and leaves the
    round void;
  - B shuts down gracefully and C leads about 110ms later.
- Real processes (`ledger`, two `engined`, `gateway`, Postgres and NATS in Docker, a
  WebSocket player):
  - `kill -9` on the leader with a stake in play: the standby took over and the
    stake was refunded;
  - the old leader, restarted, stood by;
  - SIGTERM on the new leader: it finished its round, and the standby took over
    0.2s after it exited;
  - the books balanced.

## Simulation results (seed `abab…ab`, at a 1% edge)

These runs used the earlier default 1% edge (`go run ./cmd/sim -edge 100`). At the
current 3% every figure is two points lower.

5,000,000 crash points: every target from 1.01x to 1000x returns 99.0% within its
95% interval, and the distribution matches `(1−e)/x`.

5,000,000 bets through `engine.Round` (50,000 rounds × 100 bots, $1–$100):

| Strategy | RTP | ±95% |
|---|---|---|
| auto 1.01–1.50x | 99.10% | 0.36% |
| auto 1.50–5x | 98.81% | 1.03% |
| auto 5–100x | 99.12% | 3.67% |
| manual, 80–400ms reaction lag | 98.65% | 1.21% |
| all players | 98.92% | 1.30% |

What this means for running the game:

- **No strategy beats the edge.** Every strategy sits at 99% within its interval,
  including manual players with human reaction lag.
- **Profit is noisy.** All players in a round share one crash point, so outcomes are
  correlated. The intervals above are computed per round, and 50,000 rounds still only
  pin the house edge to ±1.3%. Plan the bankroll for weeks of variance.
- **The house loses about 28% of rounds.** The worst round lost $68.7k on about
  $5k of stakes, roughly 14× what came in. `MaxProfit` and `MaxMultiplier` are the
  levers that bound this.

## Next steps

1. **Real authentication.** For example, an `Authenticator` that verifies a signed
   token from your login service. Until then `cmd/gateway` refuses to start without
   `-dev-auth`.
2. **Deposits and withdrawals.** These need a payment provider. `Wallet.Deposit`
   and the `external` account are there for it; `-grant` is a stand-in.
3. **The chain secret in a KMS** rather than in the `games` table. Anyone who can
   read that table can compute every future crash point.
4. Public display names instead of raw user ids in feeds and standings.
5. `loadtest/`: a k6 script with 50k WebSocket bettors, to size gateways and the ledger.
6. Binary encoding (protobuf or msgpack) if bandwidth matters; only `internal/bus`
   and the gateway's protocol file would change.

If this ever takes real money, it needs a gambling license in the jurisdictions it
serves, plus KYC, age checks and responsible-gambling controls.
