-- Ledger schema. Idempotent: Migrate runs it on every start.
--
-- Double entry: every transfer has two entries that sum to zero, one on the
-- player's account and one on the house's (or, for deposits, 'external').
-- Player balances are also kept on the accounts row, so a bet locks exactly
-- one row: the player's. House balances are derived from entries instead,
-- because a single house row updated by every bet would serialize the game.

CREATE TABLE IF NOT EXISTS games (
    game         text PRIMARY KEY,
    chain_secret text,           -- legacy plain-text secret: the keeper seals it and clears this
    chain_length integer NOT NULL,
    commitment   text NOT NULL,  -- published before round 1
    salt         text NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now()
);
-- The chain's last link, sealed by the keeper's KMS (Vault Transit, or a
-- local key). Only the keeper can open it; nothing else needs the secret.
ALTER TABLE games ADD COLUMN IF NOT EXISTS chain_sealed text;
ALTER TABLE games ALTER COLUMN chain_secret DROP NOT NULL;
-- The fencing token of the engine allowed to run the game (see the engine
-- fence functions below).
ALTER TABLE games ADD COLUMN IF NOT EXISTS engine_token bigint NOT NULL DEFAULT 0;

CREATE TABLE IF NOT EXISTS rounds (
    game      text NOT NULL REFERENCES games (game),
    round     bigint NOT NULL,
    status    text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'ended', 'aborted', 'void')),
    opened_at timestamptz NOT NULL DEFAULT now(),
    ended_at  timestamptz,
    crash     bigint,  -- hundredths
    seed      text,    -- revealed seed
    bets      integer,
    wagered   bigint,
    paid      bigint,
    PRIMARY KEY (game, round)
);
-- How the crash point was made ('salted' or 'client_seeds'), and for
-- client-seeded rounds the players and seeds that made it.
ALTER TABLE rounds ADD COLUMN IF NOT EXISTS scheme text;
ALTER TABLE rounds ADD COLUMN IF NOT EXISTS client_seeds jsonb;

CREATE TABLE IF NOT EXISTS accounts (
    id      text PRIMARY KEY,  -- 'user:<id>', 'house:<game>' or 'external'
    kind    text NOT NULL CHECK (kind IN ('user', 'house', 'external')),
    balance bigint NOT NULL DEFAULT 0,  -- maintained for users only
    version bigint NOT NULL DEFAULT 0,  -- bumped on every change; clients keep the highest
    CONSTRAINT user_balance_not_negative CHECK (kind <> 'user' OR balance >= 0)
);
INSERT INTO accounts (id, kind) VALUES ('external', 'external') ON CONFLICT DO NOTHING;

CREATE TABLE IF NOT EXISTS transfers (
    id         bigserial PRIMARY KEY,
    key        text NOT NULL UNIQUE,  -- idempotency key
    kind       text NOT NULL CHECK (kind IN ('deposit', 'bet', 'payout', 'refund')),
    user_id    text NOT NULL,
    amount     bigint NOT NULL CHECK (amount > 0),
    game       text,
    round      bigint,  -- for bets, stamped when the engine's BetPlaced event arrives
    bet_id     text,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS transfers_bets_by_round ON transfers (game, round) WHERE kind = 'bet';
CREATE INDEX IF NOT EXISTS transfers_stakes ON transfers (user_id, bet_id) WHERE kind = 'bet';
-- For the admin dashboard's biggest wins in recent rounds.
CREATE INDEX IF NOT EXISTS transfers_payouts_by_round ON transfers (game, round) WHERE kind = 'payout';
CREATE INDEX IF NOT EXISTS transfers_unplaced_bets ON transfers (created_at) WHERE kind = 'bet' AND round IS NULL;

CREATE TABLE IF NOT EXISTS entries (
    transfer_id bigint NOT NULL REFERENCES transfers (id),
    account_id  text NOT NULL REFERENCES accounts (id),
    amount      bigint NOT NULL,
    PRIMARY KEY (transfer_id, account_id)
);
CREATE INDEX IF NOT EXISTS entries_by_account ON entries (account_id);

-- A bet is settled at most once: by a payout or by a refund, never both.
CREATE TABLE IF NOT EXISTS settlements (
    user_id     text NOT NULL,
    bet_id      text NOT NULL,
    transfer_id bigint NOT NULL REFERENCES transfers (id),
    PRIMARY KEY (user_id, bet_id)
);

-- How far the ledger writer has applied the event stream. It moves in the
-- same transaction as the money, so events are applied exactly once.
-- stream_created names the stream the position counts in: a sequence number
-- means nothing in a stream that was deleted and created again.
CREATE TABLE IF NOT EXISTS ledger_position (
    consumer       text PRIMARY KEY,
    stream_seq     bigint NOT NULL,
    stream_created timestamptz
);
ALTER TABLE ledger_position ADD COLUMN IF NOT EXISTS stream_created timestamptz;

-- ledger_transfer moves money between a player and the house (or, for a
-- deposit, the outside world). It returns one row:
--   ok                  applied; balance and version are the player's new ones
--   duplicate           this key was applied before; nothing changed
--   already_settled     the bet was already paid or refunded; nothing changed
--   insufficient_funds  a bet the balance does not cover; nothing changed
--   no_stake            a payout or refund for a bet this game never debited,
--                       or a refund that is not the stake; nothing changed
-- It locks only the player's row, so concurrent calls cannot deadlock.
CREATE OR REPLACE FUNCTION ledger_transfer(
    p_key text, p_kind text, p_user text, p_amount bigint,
    p_game text, p_round bigint, p_bet text)
RETURNS TABLE (status text, balance bigint, version bigint)
LANGUAGE plpgsql AS $$
#variable_conflict use_column
DECLARE
    v_account text := 'user:' || p_user;
    v_other   text := CASE WHEN p_kind = 'deposit' THEN 'external' ELSE 'house:' || p_game END;
    v_id      bigint;
    v_balance bigint;
    v_version bigint;
    v_stake   bigint;
BEGIN
    IF p_amount <= 0 THEN
        RAISE EXCEPTION 'ledger: amount must be positive, got %', p_amount;
    END IF;

    INSERT INTO accounts (id, kind) VALUES (v_account, 'user') ON CONFLICT (id) DO NOTHING;
    SELECT a.balance, a.version INTO v_balance, v_version
      FROM accounts a WHERE a.id = v_account FOR UPDATE;

    IF EXISTS (SELECT 1 FROM transfers t WHERE t.key = p_key) THEN
        RETURN QUERY SELECT 'duplicate'::text, v_balance, v_version;
        RETURN;
    END IF;
    IF p_kind IN ('payout', 'refund') AND p_bet IS NOT NULL AND EXISTS (
        SELECT 1 FROM settlements s WHERE s.user_id = p_user AND s.bet_id = p_bet) THEN
        RETURN QUERY SELECT 'already_settled'::text, v_balance, v_version;
        RETURN;
    END IF;
    -- Money only comes back for a stake that went in: a payout or refund
    -- needs the bet's debit, in the same game, and a refund returns exactly
    -- the stake. Events replayed into the wrong database cannot mint money.
    IF p_kind IN ('payout', 'refund') THEN
        SELECT t.amount INTO v_stake FROM transfers t
         WHERE t.kind = 'bet' AND t.user_id = p_user AND t.bet_id = p_bet AND t.game = p_game;
        IF v_stake IS NULL OR (p_kind = 'refund' AND p_amount <> v_stake) THEN
            RETURN QUERY SELECT 'no_stake'::text, v_balance, v_version;
            RETURN;
        END IF;
    END IF;
    IF p_kind = 'bet' AND v_balance < p_amount THEN
        RETURN QUERY SELECT 'insufficient_funds'::text, v_balance, v_version;
        RETURN;
    END IF;

    INSERT INTO transfers (key, kind, user_id, amount, game, round, bet_id)
    VALUES (p_key, p_kind, p_user, p_amount, p_game, p_round, p_bet)
    RETURNING id INTO v_id;
    IF p_kind IN ('payout', 'refund') AND p_bet IS NOT NULL THEN
        INSERT INTO settlements (user_id, bet_id, transfer_id) VALUES (p_user, p_bet, v_id);
    END IF;

    IF p_kind = 'bet' THEN
        INSERT INTO entries (transfer_id, account_id, amount)
        VALUES (v_id, v_account, -p_amount), (v_id, v_other, p_amount);
        v_balance := v_balance - p_amount;
    ELSE
        INSERT INTO entries (transfer_id, account_id, amount)
        VALUES (v_id, v_account, p_amount), (v_id, v_other, -p_amount);
        v_balance := v_balance + p_amount;
    END IF;
    UPDATE accounts a SET balance = v_balance, version = a.version + 1
     WHERE a.id = v_account
    RETURNING a.version INTO v_version;

    RETURN QUERY SELECT 'ok'::text, v_balance, v_version;
END $$;

-- ledger_void_rounds voids every round of p_game still open below p_before
-- (rounds an engine crash interrupted) and refunds each of their bets that
-- was not already paid. It returns one row per refund.
CREATE OR REPLACE FUNCTION ledger_void_rounds(p_game text, p_before bigint)
RETURNS TABLE (round bigint, user_id text, status text, balance bigint, version bigint)
LANGUAGE plpgsql AS $$
#variable_conflict use_column
DECLARE
    r record;
    b record;
    t record;
BEGIN
    FOR r IN
        UPDATE rounds SET status = 'void', ended_at = now()
         WHERE rounds.game = p_game AND rounds.status = 'open' AND rounds.round < p_before
        RETURNING rounds.round AS n
    LOOP
        FOR b IN
            SELECT tr.user_id AS u, tr.bet_id AS bet, tr.amount AS amt
              FROM transfers tr
             WHERE tr.game = p_game AND tr.round = r.n AND tr.kind = 'bet'
               AND NOT EXISTS (SELECT 1 FROM settlements s
                                WHERE s.user_id = tr.user_id AND s.bet_id = tr.bet_id)
             ORDER BY tr.id
        LOOP
            SELECT * INTO t FROM ledger_transfer(
                'refund:' || b.u || ':' || b.bet, 'refund', b.u, b.amt, p_game, r.n, b.bet);
            round := r.n;
            user_id := b.u;
            status := t.status;
            balance := t.balance;
            version := t.version;
            RETURN NEXT;
        END LOOP;
    END LOOP;
END $$;

-- Engine fence. One engine runs a game at a time, chosen by a lease in NATS
-- whose fencing token grows with every new leader. A leader that stalls and
-- resumes after losing its lease must not take stakes or open rounds, so
-- both check the token here.
--
-- Each check takes a shared advisory lock on the game; a claim takes it
-- exclusively. So a claim waits for debits already past their check, and
-- every debit after the claim sees the new token. Shared advisory locks do
-- not conflict with each other and touch no rows, so bets do not queue on
-- one another.
CREATE OR REPLACE FUNCTION ledger_engine_lock(p_game text) RETURNS bigint
LANGUAGE sql IMMUTABLE AS $$ SELECT hashtextextended('crash-engine:' || p_game, 0) $$;

-- ledger_claim_game makes p_token the game's engine. It returns false if a
-- newer engine has claimed the game already.
CREATE OR REPLACE FUNCTION ledger_claim_game(p_game text, p_token bigint) RETURNS boolean
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(ledger_engine_lock(p_game));
    UPDATE games SET engine_token = p_token WHERE game = p_game AND engine_token <= p_token;
    RETURN FOUND;
END $$;

-- ledger_engine_holds reports whether p_token is the game's engine. It holds
-- the shared lock until the caller's transaction ends.
CREATE OR REPLACE FUNCTION ledger_engine_holds(p_game text, p_token bigint) RETURNS boolean
LANGUAGE plpgsql AS $$
DECLARE
    v_token bigint;
BEGIN
    PERFORM pg_advisory_xact_lock_shared(ledger_engine_lock(p_game));
    SELECT g.engine_token INTO v_token FROM games g WHERE g.game = p_game;
    RETURN v_token IS NOT DISTINCT FROM p_token;
END $$;

-- ledger_engine_bet is ledger_transfer for a stake, from the engine holding
-- p_token. It returns status 'fenced' for any other engine.
CREATE OR REPLACE FUNCTION ledger_engine_bet(
    p_token bigint, p_key text, p_user text, p_amount bigint, p_game text, p_bet text)
RETURNS TABLE (status text, balance bigint, version bigint)
LANGUAGE plpgsql AS $$
BEGIN
    IF NOT ledger_engine_holds(p_game, p_token) THEN
        RETURN QUERY SELECT 'fenced'::text, 0::bigint, 0::bigint;
        RETURN;
    END IF;
    RETURN QUERY SELECT * FROM ledger_transfer(p_key, 'bet', p_user, p_amount, p_game, NULL, p_bet);
END $$;

-- ledger_engine_open_round records a round opening, for the engine holding
-- p_token only. It returns false for any other engine.
CREATE OR REPLACE FUNCTION ledger_engine_open_round(p_game text, p_round bigint, p_token bigint) RETURNS boolean
LANGUAGE plpgsql AS $$
BEGIN
    IF NOT ledger_engine_holds(p_game, p_token) THEN
        RETURN false;
    END IF;
    INSERT INTO rounds (game, round) VALUES (p_game, p_round) ON CONFLICT DO NOTHING;
    RETURN true;
END $$;

-- Seed releases: the keeper hands each round's seed to the game's engine
-- only through ledger_release_seed, and records every release here.
CREATE TABLE IF NOT EXISTS seed_releases (
    game        text NOT NULL REFERENCES games (game),
    round       bigint NOT NULL,
    token       bigint NOT NULL,  -- the engine's fencing token
    holder      text NOT NULL DEFAULT '',  -- the engine's name, for operators
    released_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (game, round)
);

-- ledger_release_seed decides whether the keeper may give round p_round's
-- seed to the engine holding p_token. Only the newest round, recorded open by
-- that engine, qualifies, and each round is released to one engine only (a
-- retry by the same engine is fine). Any other round is refused, so whoever
-- holds an engine's credentials learns at most the round being played: a
-- later round must be opened first, and an opened round is never replayed.
-- It returns 'ok', 'fenced' (not the game's engine), 'not_open' (not the
-- newest open round) or 'released' (given to another engine already).
CREATE OR REPLACE FUNCTION ledger_release_seed(p_game text, p_round bigint, p_token bigint, p_holder text)
RETURNS text
LANGUAGE plpgsql AS $$
DECLARE
    v_token bigint;
BEGIN
    IF NOT ledger_engine_holds(p_game, p_token) THEN
        RETURN 'fenced';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM rounds r WHERE r.game = p_game AND r.round = p_round AND r.status = 'open')
       OR EXISTS (SELECT 1 FROM rounds r WHERE r.game = p_game AND r.round > p_round) THEN
        RETURN 'not_open';
    END IF;
    INSERT INTO seed_releases (game, round, token, holder) VALUES (p_game, p_round, p_token, p_holder)
        ON CONFLICT DO NOTHING;
    SELECT s.token INTO v_token FROM seed_releases s WHERE s.game = p_game AND s.round = p_round;
    IF v_token <> p_token THEN
        RETURN 'released';
    END IF;
    RETURN 'ok';
END $$;

-- ledger_place_bet records which round a stake is in (the writer calls it
-- for BetPlaced). A replaced engine's BetPlaced can reach the log after its
-- successor voided the round; that stake is refunded here, because the void
-- has already run. It returns no row if the stake is unknown, else one row:
-- status 'placed', or the refund's ledger_transfer status.
CREATE OR REPLACE FUNCTION ledger_place_bet(p_game text, p_round bigint, p_key text)
RETURNS TABLE (user_id text, status text, balance bigint, version bigint)
LANGUAGE plpgsql AS $$
#variable_conflict use_column
DECLARE
    v_user   text;
    v_bet    text;
    v_amount bigint;
    v_status text;
    t        record;
BEGIN
    UPDATE transfers tr SET round = p_round
     WHERE tr.key = p_key AND tr.kind = 'bet'
    RETURNING tr.user_id, tr.bet_id, tr.amount INTO v_user, v_bet, v_amount;
    IF NOT FOUND THEN
        RETURN;
    END IF;
    SELECT r.status INTO v_status FROM rounds r WHERE r.game = p_game AND r.round = p_round;
    user_id := v_user;
    IF v_status = 'void' THEN
        SELECT * INTO t FROM ledger_transfer(
            'refund:' || v_user || ':' || v_bet, 'refund', v_user, v_amount, p_game, p_round, v_bet);
        status := t.status;
        balance := t.balance;
        version := t.version;
    ELSE
        status := 'placed';
        balance := 0;
        version := 0;
    END IF;
    RETURN NEXT;
END $$;

-- ledger_refund_orphans refunds stakes that were debited but will never be
-- placed: the engine stopped between the debit and the bet. A stake
-- qualifies when it is older than p_older_than, unsettled, has no round, and
-- a later round of its game, opened more than p_margin after the debit, has
-- already been closed by the writer.
--
-- That last condition is the proof. The engine gives a bet request a few
-- seconds to reach the round and refunds it itself otherwise, so a placed
-- bet sits in a round opened at most that long after its debit; the round's
-- BetPlaced precedes the round's end in the log; and only the writer closes
-- rounds. So once a round opened well after the debit is closed, the writer
-- is past every event that could have placed the stake. Both times come from
-- this database's clock. If a replaced engine's BetPlaced still turns up, the
-- refund key and the settlements table make it a no-op.
CREATE OR REPLACE FUNCTION ledger_refund_orphans(p_older_than interval, p_margin interval)
RETURNS TABLE (user_id text, bet_id text, amount bigint, status text, balance bigint, version bigint)
LANGUAGE plpgsql AS $$
#variable_conflict use_column
DECLARE
    s record;
    t record;
BEGIN
    FOR s IN
        SELECT tr.user_id AS u, tr.bet_id AS bet, tr.amount AS amt, tr.game AS g
          FROM transfers tr
         WHERE tr.kind = 'bet' AND tr.round IS NULL AND tr.created_at < now() - p_older_than
           AND NOT EXISTS (SELECT 1 FROM settlements st WHERE st.user_id = tr.user_id AND st.bet_id = tr.bet_id)
           AND EXISTS (SELECT 1 FROM rounds r
                        WHERE r.game = tr.game AND r.status <> 'open'
                          AND r.opened_at > tr.created_at + p_margin)
         ORDER BY tr.id
    LOOP
        SELECT * INTO t FROM ledger_transfer(
            'refund:' || s.u || ':' || s.bet, 'refund', s.u, s.amt, s.g, NULL, s.bet);
        user_id := s.u;
        bet_id := s.bet;
        amount := s.amt;
        status := t.status;
        balance := t.balance;
        version := t.version;
        RETURN NEXT;
    END LOOP;
END $$;
