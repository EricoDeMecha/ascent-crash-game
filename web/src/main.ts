import '@fontsource-variable/inter';
import './style.css';
import { clientSeed } from './fair';
import { mult, usd } from './format';
import { reloadIfNewBuild } from './version';
import { Connection, type Result } from './net';
import { Scene } from './scene';
import { Game } from './store';
import type { BetStatus, ServerMsg } from './types';
import { UI, type Ctl } from './ui';

const NAME_RE = /^[A-Za-z0-9_-]{1,32}$/;

const game = new Game();
const ctl: Ctl = { queued: null, busy: false };
let conn: Connection | null = null;
let cashoutSeq = 0;

const ui = new UI(game, ctl, {
  bet: (amount, auto) => {
    if (game.phase !== 'betting' || game.bettingEnds - game.now() < 150) {
      ctl.queued = { amount, auto };
      game.touch('bet');
      return;
    }
    void placeBet(amount, auto);
  },
  cashout: () => void cashout(),
  cancelQueued: () => {
    ctl.queued = null;
    game.touch('bet');
  },
  rename: (name) => {
    localStorage.setItem('ascent.user', name);
    const url = new URL(location.href);
    url.searchParams.delete('user');
    location.replace(url);
  },
});

const scene = new Scene(document.getElementById('stage')!, game);
scene.init().catch((err) => {
  console.error('the stage could not start', err);
  ui.toast('error', '!', 'Graphics unavailable', 'The game still works; the stage could not start WebGL.', 8000);
});

// ------------------------------------------------------------------ bets

/**
 * Runs fn and reports what happened to the player's bet because of it: only a
 * change of status of the same bet. Compare game.myBet with itself, not with
 * betNow(): once the next round opens, betNow() is empty while myBet still
 * holds the settled bet, and every message would replay its toast.
 */
function watchBet(fn: () => void): void {
  const before = game.myBet;
  const prev: { id: string; status: BetStatus } | null = before ? { id: before.id, status: before.status } : null;
  fn();
  const b = game.myBet;
  // A bet first seen already settled (a resync after a reload) is old news.
  if (!b || !prev || prev.id !== b.id || prev.status === b.status) return;
  if (b.status === 'cashed_out') {
    const profit = (b.payout ?? 0) - b.amount;
    ui.toast('win', '✓', `<span class="big">+${usd(profit)}</span>`, `Cashed out at ${mult(b.cashout ?? 0)}${b.reason === 'auto' ? ' (auto)' : b.reason === 'limit' ? ' (round limit)' : ''}`);
  } else if (b.status === 'refunded') {
    ui.toast('info', '↺', 'Bet refunded', `${usd(b.amount)} is back in your balance.`);
  }
}

const friendly: Record<string, string> = {
  insufficient_funds: 'Not enough balance for that bet.',
  betting_closed: 'Betting just closed.',
  already_bet: 'You already have a bet in this round.',
  invalid_bet: 'That bet is outside the limits.',
  round_not_running: 'Too late: the round is over.',
  bet_not_active: 'Too late: the round crashed first.',
  rate_limited: 'Slow down a little.',
  too_many_requests: 'Slow down a little.',
  unavailable: 'The game server is not answering.',
  timeout: 'No answer from the server.',
};

async function placeBet(amount: number, auto: number): Promise<void> {
  if (!conn) return;
  ctl.busy = true;
  game.touch('bet');
  const id = `r${game.round}-${Math.random().toString(36).slice(2, 8)}`;
  const msg = { type: 'bet' as const, id, amount, client_seed: clientSeed(), ...(auto ? { auto_cashout: auto } : {}) };
  let res: Result = await conn.request(msg);
  // The bet id is the idempotency key: resending it can never bet twice.
  if (!res.ok && res.error?.code === 'timeout' && conn.open) res = await conn.request(msg);
  ctl.busy = false;
  if (res.ok && res.bet) {
    watchBet(() => game.setMyBet(res.bet!));
  } else if (res.error?.code === 'betting_closed') {
    ctl.queued = { amount, auto };
    ui.toast('info', '⏱', 'Betting just closed', 'Your bet is queued for the next round.');
  } else {
    ui.toast('error', '!', friendly[res.error?.code ?? ''] ?? 'The bet was not placed.', res.error?.message ?? '');
  }
  game.touch('bet');
}

async function cashout(): Promise<void> {
  const bet = game.betNow();
  if (!conn || !bet || bet.status !== 'active') return;
  ctl.busy = true;
  game.touch('bet');
  const res = await conn.request({ type: 'cashout', id: `c${++cashoutSeq}`, bet: bet.id });
  ctl.busy = false;
  if (res.ok && res.bet) {
    watchBet(() => game.setMyBet(res.bet!));
  } else if (res.error && !(res.error.code === 'bet_not_active' && game.betNow()?.status === 'cashed_out')) {
    ui.toast('error', '!', friendly[res.error.code] ?? 'Cash-out failed.', res.error.code === 'timeout' ? 'Check your bet in a moment.' : '');
  }
  game.touch('bet');
}

// ------------------------------------------------------------------ connection

function onMessage(m: ServerMsg): void {
  watchBet(() => game.apply(m));
  switch (m.type) {
    case 'round_opened':
      if (ctl.queued) {
        const q = ctl.queued;
        ctl.queued = null;
        void placeBet(q.amount, q.auto);
      }
      break;
    case 'error':
      ui.toast('error', '!', friendly[m.error.code] ?? 'Server error', m.error.message);
      break;
  }
}

function start(user: string): void {
  game.setUser(user);
  conn = new Connection(user);
  conn.onMessage = onMessage;
  conn.onClock = (offset) => (game.clockOffset = offset);
  let wasUp = false;
  conn.onStatus = (up) => {
    // Back after losing the server: it may have restarted with a new build.
    if (up && wasUp) void reloadIfNewBuild();
    wasUp ||= up;
    game.connected = up;
    if (!up) game.synced = false;
    game.touch('conn', 'bet');
  };
  conn.connect();
  game.touch('conn', 'balance', 'board', 'mine', 'players', 'history');
}

const fromURL = new URLSearchParams(location.search).get('user');
const stored = localStorage.getItem('ascent.user');
if (fromURL && NAME_RE.test(fromURL)) {
  start(fromURL);
} else if (stored && NAME_RE.test(stored)) {
  start(stored);
} else {
  // First visit: the name dialog's submit stores the name and reloads.
  const dlg = document.getElementById('name-dialog') as HTMLDialogElement;
  dlg.addEventListener('cancel', (ev) => ev.preventDefault());
  ui.askName('');
}
