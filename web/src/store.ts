import type { ClientBet, FeedItem, Limits, Phase, RoundResult, ServerMsg, Standing, StateMsg } from './types';

/** A player in the current round, built up from the bets and cash-outs feeds. */
export interface RoundPlayer {
  user: string;
  amount: number;
  cashout?: number;
  payout?: number;
}

/** A cash-out to draw on the curve. */
export interface CashoutTag {
  round: number;
  user: string;
  x100: number;
  payout: number;
  mine: boolean;
  at: number; // performance.now() when it arrived
}

/** One of the player's own settled bets, kept across visits. */
export interface MyBet {
  round: number;
  at: number; // Date.now()
  amount: number;
  cashout?: number;
  payout?: number;
  status: ClientBet['status'];
}

/** What the stage shows, which can trail the game by a moment (see Game.view). */
export interface View {
  phase: Phase | 'connecting';
  round: number;
  end: number;
  aborted: boolean;
  held: boolean;
  bet: ClientBet | null;
}

/** How long a crash stays on screen after the next round has opened. */
const HOLD_MS = 2200;

export type Section = 'round' | 'players' | 'history' | 'balance' | 'bet' | 'board' | 'mine' | 'conn';

type Listener = (sections: Set<Section>) => void;

const HISTORY_KEEP = 60;
const MY_BETS_KEEP = 60;

/**
 * Game is the client's model of the game. Network messages go in through
 * apply(); the scene reads it every frame and the panels redraw the sections
 * that changed, at most once per animation frame.
 */
export class Game {
  user = '';
  connected = false;
  synced = false;

  round = 0;
  phase: Phase | 'connecting' = 'connecting';
  seedHash = '';
  bettingEnds = 0; // server ms
  bettingOpened = 0; // server ms, when this client saw betting open
  startedAt = 0; // server ms
  k = 0.00006;
  /** Where the round stopped, in hundredths; 0 until it ends. */
  end = 0;
  aborted = false;

  players = 0;
  wagered = 0;
  cashedOut = 0;
  paid = 0;
  roundPlayers = new Map<string, RoundPlayer>();
  tags: CashoutTag[] = [];

  history: RoundResult[] = []; // oldest first
  /** Each round's seed hash as this client saw it published, before its bets. */
  published = new Map<number, string>();
  limits: Limits | null = null;

  balance = 0;
  balanceVersion = -1;
  hasBalance = false;

  myBet: ClientBet | null = null;
  myBets: MyBet[] = [];

  board: { players: number; top: Standing[]; you?: Standing } = { players: 0, top: [] };

  /** Server clock minus local clock, in ms. */
  clockOffset = 0;

  private hold: (View & { until: number }) | null = null;

  private listeners: Listener[] = [];
  private dirty = new Set<Section>();
  private scheduled = false;
  private storageKey = '';

  subscribe(fn: Listener): void {
    this.listeners.push(fn);
  }

  touch(...sections: Section[]): void {
    for (const s of sections) this.dirty.add(s);
    if (this.scheduled) return;
    this.scheduled = true;
    requestAnimationFrame(() => {
      this.scheduled = false;
      const d = this.dirty;
      this.dirty = new Set();
      for (const fn of this.listeners) fn(d);
    });
  }

  /** The server's clock now, in ms. */
  now(): number {
    return performance.timeOrigin + performance.now() + this.clockOffset;
  }

  /** The live multiplier in hundredths: the curve while running, the end after. */
  current(): number {
    if (this.phase === 'ended') return this.end || 100;
    if (this.phase !== 'running' || !this.startedAt) return 100;
    const t = Math.max(0, this.now() - this.startedAt);
    return Math.max(100, Math.floor(Math.exp(this.k * t) * 100 + 1e-9));
  }

  /** Milliseconds since the round started, or since it started until it ended. */
  elapsed(): number {
    if (this.phase === 'running') return Math.max(0, this.now() - this.startedAt);
    if (this.phase === 'ended' && this.end) return Math.log(this.end / 100) / this.k;
    return 0;
  }

  /**
   * The state to draw. The engine opens betting the instant a round ends,
   * so the crash would vanish at once; for HOLD_MS the view keeps showing
   * it while betting is already open underneath.
   */
  view(): View {
    const h = this.hold;
    if (h && this.phase === 'betting' && performance.now() < h.until) return h;
    return { phase: this.phase, round: this.round, end: this.end, aborted: this.aborted, held: false, bet: this.betNow() };
  }

  /** The player's bet in this round, if any. */
  betNow(): ClientBet | null {
    return this.myBet && this.myBet.round === this.round ? this.myBet : null;
  }

  setUser(user: string): void {
    this.user = user;
    this.storageKey = 'ascent.mybets.' + user;
    try {
      this.myBets = JSON.parse(localStorage.getItem(this.storageKey) ?? '[]');
    } catch {
      this.myBets = [];
    }
    this.touch('mine');
  }

  apply(m: ServerMsg): void {
    switch (m.type) {
      case 'hello':
      case 'state':
        this.applyState(m);
        break;
      case 'round_opened':
        this.newRound(m.round);
        this.phase = 'betting';
        this.bettingEnds = m.betting_ends;
        this.bettingOpened = this.now();
        this.seedHash = m.seed_hash;
        this.published.set(m.round, m.seed_hash);
        this.touch('round', 'players', 'bet');
        break;
      case 'round_started':
        if (m.round !== this.round) this.newRound(m.round);
        this.phase = 'running';
        this.startedAt = m.started_at;
        this.k = m.k;
        this.touch('round', 'bet');
        break;
      case 'round_ended': {
        this.phase = 'ended';
        this.end = m.end;
        this.aborted = false;
        if (!this.history.some((h) => h.round === m.round)) {
          this.history.push({ round: m.round, crash: m.crash, seed: m.seed, scheme: m.scheme, client_seeds: m.client_seeds });
          if (this.history.length > HISTORY_KEEP) this.history.splice(0, this.history.length - HISTORY_KEEP);
        }
        const b = this.betNow();
        if (b && b.status === 'active') this.setMyBet({ ...b, status: 'lost' });
        this.touch('round', 'history', 'players', 'bet');
        break;
      }
      case 'round_aborted':
        this.phase = 'ended';
        this.aborted = true;
        this.end = 100;
        this.touch('round', 'bet', 'players');
        break;
      case 'bets':
        if (m.round !== this.round) break;
        this.players = m.count;
        this.wagered = m.total;
        for (const it of m.recent ?? []) this.mergePlayer(it);
        this.touch('players');
        break;
      case 'cashouts':
        if (m.round !== this.round) break;
        this.cashedOut = m.count;
        this.paid = m.total;
        for (const it of m.recent ?? []) {
          this.mergePlayer(it);
          if (it.cashout && it.user !== this.user) {
            this.tags.push({ round: this.round, user: it.user, x100: it.cashout, payout: it.payout ?? 0, mine: false, at: performance.now() });
          }
        }
        if (this.tags.length > 40) this.tags.splice(0, this.tags.length - 40);
        this.touch('players');
        break;
      case 'bet_update':
        this.setMyBet(m.bet);
        break;
      case 'balance':
        if (m.version >= this.balanceVersion) {
          this.balance = m.balance;
          this.balanceVersion = m.version;
          this.hasBalance = true;
          this.touch('balance', 'bet');
        }
        break;
      case 'leaderboard':
        this.board = { players: m.players, top: m.top ?? [], you: m.you };
        this.touch('board');
        break;
      default:
        break;
    }
  }

  /** Records the player's own bet: from results, updates and hello. */
  setMyBet(b: ClientBet): void {
    const prev = this.myBet && this.myBet.id === b.id ? this.myBet : null;
    // Updates can race the result of the same request; never go backwards.
    if (prev && prev.status !== 'active' && b.status === 'active') return;
    this.myBet = b;
    if (b.round === this.round) {
      this.mergePlayer({ user: this.user, amount: b.amount, cashout: b.cashout, payout: b.payout });
      if (b.status === 'cashed_out' && b.cashout && !(prev && prev.status === 'cashed_out')) {
        this.tags.push({ round: b.round, user: this.user, x100: b.cashout, payout: b.payout ?? 0, mine: true, at: performance.now() });
      }
    }
    if (b.status !== 'active') this.recordMine(b);
    this.touch('bet', 'players');
  }

  private recordMine(b: ClientBet): void {
    const i = this.myBets.findIndex((x) => x.round === b.round);
    const entry: MyBet = { round: b.round, at: Date.now(), amount: b.amount, cashout: b.cashout, payout: b.payout, status: b.status };
    if (i >= 0) {
      if (this.myBets[i].status === b.status) return;
      entry.at = this.myBets[i].at;
      this.myBets[i] = entry;
    } else {
      this.myBets.unshift(entry);
      this.myBets.length = Math.min(this.myBets.length, MY_BETS_KEEP);
    }
    try {
      localStorage.setItem(this.storageKey, JSON.stringify(this.myBets));
    } catch {
      /* private mode: keep it in memory */
    }
    this.touch('mine');
  }

  private mergePlayer(it: FeedItem): void {
    const p = this.roundPlayers.get(it.user);
    if (p) {
      p.amount = it.amount || p.amount;
      if (it.cashout) {
        p.cashout = it.cashout;
        p.payout = it.payout;
      }
    } else {
      this.roundPlayers.set(it.user, { user: it.user, amount: it.amount, cashout: it.cashout, payout: it.payout });
    }
  }

  private newRound(round: number): void {
    this.hold =
      this.phase === 'ended' && this.round
        ? { phase: 'ended', round: this.round, end: this.end, aborted: this.aborted, held: true, bet: this.betNow(), until: performance.now() + HOLD_MS }
        : null;
    this.tags = this.tags.filter((t) => t.round === this.round);
    this.round = round;
    this.end = 0;
    this.aborted = false;
    this.startedAt = 0;
    this.players = this.wagered = this.cashedOut = this.paid = 0;
    this.roundPlayers.clear();
  }

  private applyState(m: StateMsg): void {
    this.user = m.user;
    this.synced = m.synced;
    this.history = (m.history ?? []).slice(-HISTORY_KEEP);
    if (m.limits) this.limits = m.limits;
    if (!m.synced || m.round === undefined) {
      this.phase = 'connecting';
      this.touch('round', 'history', 'players', 'bet', 'conn');
      return;
    }
    if (m.round !== this.round) this.newRound(m.round);
    this.phase = m.phase ?? 'betting';
    this.seedHash = m.seed_hash ?? '';
    if (this.seedHash && this.phase === 'betting') this.published.set(m.round, this.seedHash);
    this.bettingEnds = m.betting_ends ?? 0;
    this.bettingOpened = this.bettingOpened || this.now();
    this.startedAt = m.started_at ?? 0;
    this.k = m.k ?? this.k;
    this.players = m.players;
    this.wagered = m.wagered;
    this.cashedOut = m.cashed_out;
    this.paid = m.paid;
    if (this.phase === 'ended') {
      const last = this.history[this.history.length - 1];
      this.end = last && last.round === this.round ? last.crash : 100;
    }
    if (m.your_bet) this.setMyBet(m.your_bet);
    this.touch('round', 'history', 'players', 'bet', 'conn');
  }
}
