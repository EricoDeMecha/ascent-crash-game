import { avatarURL } from './avatar';
import { clientSeed, combinedHash, crashFromHash, crashPoint, sha256Hex } from './fair';
import { money, mult, parseDollars, parseMult, tier, usd, usdShort } from './format';
import { tierColor } from './scene';
import type { Game, RoundPlayer, Section } from './store';

/** What the bet button does; implemented in main.ts. */
export interface Actions {
  bet(amount: number, auto: number): void;
  cashout(): void;
  cancelQueued(): void;
  rename(name: string): void;
}

/** Bet controller state the UI shows; owned by main.ts. */
export interface Ctl {
  queued: { amount: number; auto: number } | null;
  busy: boolean;
}

const $ = <T extends HTMLElement = HTMLElement>(id: string) => document.getElementById(id) as T;
const esc = (s: string) => s.replace(/[&<>"']/g, (c) => `&#${c.charCodeAt(0)};`);
const NAME_RE = /^[A-Za-z0-9_-]{1,32}$/;
const ROWS_MAX = 80;

export class UI {
  private els = {
    conn: $('conn'),
    connText: $('conn-text'),
    balance: $('balance'),
    meAvatar: $<HTMLImageElement>('me-avatar'),
    meName: $('me-name'),
    history: $('history'),
    overlay: $('overlay'),
    kicker: $('kicker'),
    mult: $('mult'),
    sub: $('sub'),
    stagePlayers: $('stage-players'),
    stack: $('stack'),
    sumLeft: $('sum-left'),
    sumOf: $('sum-of'),
    sumBets: $('sum-bets'),
    sumLabel: $('sum-label'),
    sumPaid: $('sum-paid'),
    sumBar: $('sum-bar'),
    rows: $('rows'),
    rowsMore: $('rows-more'),
    mineRows: $('mine-rows'),
    boardRows: $('board-rows'),
    youCard: $('you-card'),
    roundLabel: $('round-label'),
    amount: $<HTMLInputElement>('amount'),
    autoOn: $<HTMLInputElement>('auto-on'),
    auto: $<HTMLInputElement>('auto'),
    action: $<HTMLButtonElement>('action'),
    actionTitle: $('action-title'),
    actionAmount: $('action-amount'),
    actionHint: $('action-hint'),
    toasts: $('toasts'),
  };

  /** The stake in cents and the auto cash-out in hundredths (0 = off). */
  amount = 1000;
  auto = 200;
  autoOn = false;

  private shownBalance = 0;
  private balanceFrom = 0;
  private balanceTo = 0;
  private balanceAt = 0;
  private lastHistoryTop = 0;
  private lastSub = '';
  private lastMult = '';
  private lastKicker = '';
  private lastOverlayClass = '';

  constructor(
    private game: Game,
    private ctl: Ctl,
    private actions: Actions,
  ) {
    this.restoreInputs();
    this.wireControls();
    this.wireTabs();
    this.wireDialogs();
    game.subscribe((s) => this.render(s));
    const loop = () => {
      this.frame();
      requestAnimationFrame(loop);
    };
    requestAnimationFrame(loop);
  }

  // -------------------------------------------------------------- inputs

  private restoreInputs(): void {
    const a = Number(localStorage.getItem('ascent.amount'));
    const x = Number(localStorage.getItem('ascent.auto'));
    if (a > 0) this.amount = a;
    if (x >= 101) this.auto = x;
    this.autoOn = localStorage.getItem('ascent.autoOn') === '1';
    this.syncInputs();
  }

  private saveInputs(): void {
    localStorage.setItem('ascent.amount', String(this.amount));
    localStorage.setItem('ascent.auto', String(this.auto));
    localStorage.setItem('ascent.autoOn', this.autoOn ? '1' : '0');
  }

  private syncInputs(): void {
    if (document.activeElement !== this.els.amount) this.els.amount.value = money(this.amount);
    if (document.activeElement !== this.els.auto) this.els.auto.value = (this.auto / 100).toFixed(2);
    this.els.autoOn.checked = this.autoOn;
    this.els.autoOn.closest('.auto-row')!.classList.toggle('off', !this.autoOn);
    this.updateAction();
  }

  private limits() {
    const l = this.game.limits;
    return { min: l?.min_bet ?? 10, max: l?.max_bet ?? 1_000_000, maxX: l?.max_multiplier ?? 100_000_000 };
  }

  private setAmount(cents: number): void {
    const { min, max } = this.limits();
    this.amount = Math.round(Math.min(max, Math.max(min, cents)));
    this.saveInputs();
    this.syncInputs();
  }

  private wireControls(): void {
    const e = this.els;
    const step = () => (this.amount < 1000 ? 50 : this.amount < 10000 ? 500 : this.amount < 100000 ? 5000 : 50000);
    $('minus').onclick = () => this.setAmount(this.amount - step());
    $('plus').onclick = () => this.setAmount(this.amount + step());
    $('chips').onclick = (ev) => {
      const b = (ev.target as HTMLElement).closest('button');
      if (!b) return;
      if (b.dataset.add) this.setAmount(this.amount + Number(b.dataset.add));
      else if (b.dataset.op === 'half') this.setAmount(Math.floor(this.amount / 2));
      else if (b.dataset.op === 'double') this.setAmount(this.amount * 2);
      else if (b.dataset.op === 'max') this.setAmount(Math.min(this.limits().max, this.game.balance || this.limits().max));
    };
    e.amount.onchange = e.amount.onblur = () => {
      const v = parseDollars(e.amount.value);
      this.setAmount(Number.isNaN(v) ? this.amount : v);
    };
    e.auto.onchange = e.auto.onblur = () => {
      const v = parseMult(e.auto.value);
      if (!Number.isNaN(v)) this.auto = Math.min(this.limits().maxX, Math.max(101, v));
      this.autoOn = true;
      this.saveInputs();
      this.syncInputs();
    };
    e.autoOn.onchange = () => {
      this.autoOn = e.autoOn.checked;
      this.saveInputs();
      this.syncInputs();
    };
    for (const input of [e.amount, e.auto]) {
      input.addEventListener('keydown', (ev) => {
        if (ev.key === 'Enter') input.blur();
      });
    }
    e.action.onclick = () => this.press();
    window.addEventListener('keydown', (ev) => {
      const t = ev.target as HTMLElement;
      if (ev.code !== 'Space' || ev.repeat || t.closest('input, dialog, button')) return;
      ev.preventDefault();
      this.press();
    });
  }

  private press(): void {
    const g = this.game;
    if (this.ctl.busy || !g.connected) return;
    const bet = g.betNow();
    if (bet && bet.status === 'active') {
      if (g.phase === 'running') this.actions.cashout();
      return;
    }
    if (this.ctl.queued) {
      this.actions.cancelQueued();
      return;
    }
    if (g.hasBalance && this.amount > g.balance) {
      this.toast('error', '!', 'Not enough balance', `You have ${usd(g.balance)}.`);
      return;
    }
    this.actions.bet(this.amount, this.autoOn ? this.auto : 0);
  }

  // -------------------------------------------------------------- tabs, dialogs

  private wireTabs(): void {
    $('tabs').onclick = (ev) => {
      const b = (ev.target as HTMLElement).closest<HTMLButtonElement>('button[data-tab]');
      if (!b) return;
      document.querySelectorAll('#tabs button').forEach((x) => x.classList.toggle('active', x === b));
      document.querySelectorAll<HTMLElement>('.tab-body').forEach((x) => x.classList.toggle('active', x.dataset.body === b.dataset.tab));
    };
  }

  private wireDialogs(): void {
    const dlg = $<HTMLDialogElement>('name-dialog');
    const input = $<HTMLInputElement>('name-input');
    const err = $('name-error');
    $('user-chip').onclick = () => this.askName(this.game.user);
    $('name-random').onclick = () => {
      input.value = randomName();
      err.textContent = '';
    };
    $('name-form').onsubmit = (ev) => {
      const name = input.value.trim();
      if (!NAME_RE.test(name)) {
        ev.preventDefault();
        err.textContent = 'Use 1–32 letters, digits, _ or -.';
        return;
      }
      dlg.close();
      if (name !== this.game.user) this.actions.rename(name);
    };
    const fair = $<HTMLDialogElement>('fair-dialog');
    const open = (round?: number) => {
      this.renderFair(round);
      if (!fair.open) fair.showModal();
    };
    $('fair-link').onclick = () => open();
    $('history-more').onclick = () => open();
    $('fair-close').onclick = () => fair.close();
    $('seed-new').onclick = () => {
      $('my-seed').textContent = clientSeed(true);
    };
    fair.addEventListener('click', (ev) => {
      if (ev.target === fair) fair.close();
    });
    this.els.history.onclick = (ev) => {
      const p = (ev.target as HTMLElement).closest<HTMLElement>('[data-round]');
      if (p) open(Number(p.dataset.round));
    };
    $('fair-rounds').onclick = (ev) => {
      const p = (ev.target as HTMLElement).closest<HTMLElement>('[data-round]');
      if (p) this.renderFair(Number(p.dataset.round));
    };
  }

  askName(current: string): void {
    const input = $<HTMLInputElement>('name-input');
    input.value = current || randomName();
    $('name-error').textContent = '';
    $<HTMLDialogElement>('name-dialog').showModal();
    input.select();
  }

  private async renderFair(round?: number): Promise<void> {
    const g = this.game;
    const hist = [...g.history].reverse();
    const sel = round ?? hist[0]?.round;
    $('fair-rounds').innerHTML = hist
      .slice(0, 40)
      .map((h) => `<button class="hpill t-${tier(h.crash)} ${h.round === sel ? 'sel' : ''}" data-round="${h.round}">${mult(h.crash)}</button>`)
      .join('');
    $('my-seed').textContent = clientSeed();
    const detail = $('fair-detail');
    const h = g.history.find((x) => x.round === sel);
    if (!h) {
      detail.innerHTML = `<div class="kv"><span>Round</span><span class="muted">No finished rounds yet.</span></div>`;
      return;
    }
    const salt = g.limits?.salt ?? '';
    const edge = g.limits?.edge_bp ?? 100;
    const prev = g.history.find((x) => x.round === h.round - 1);
    const next = g.history.find((x) => x.round === h.round + 1);
    const published = g.published.get(h.round);
    const seeded = h.scheme === 'client_seeds';
    const clients = h.client_seeds ?? [];

    const head = `
      <div class="kv"><span>Round</span><span><b>#${h.round}</b> · crashed at <b class="t-${tier(h.crash)}">${mult(h.crash)}</b></span></div>
      <div class="kv"><span>${seeded ? 'Server seed' : 'Seed'}</span><span><code>${h.seed}</code><br><small class="muted">From the hash chain, revealed when the round ended</small></span></div>
      <div class="kv"><span>SHA-256(seed)</span><span><code id="f-hash">…</code><br><span id="f-chain" class="check"></span></span></div>`;
    const salted = `
      <div class="kv"><span>Public salt</span><code>${esc(salt || '(not published)')}</code></div>
      <div class="kv"><span>Crash point</span><span>HMAC-SHA256(seed, salt), ${edge / 100}% edge → <b id="f-crash">…</b> <span id="f-crash-ok" class="check"></span></span></div>`;
    const seedRows = clients.length
      ? clients.map((c, i) => `<div><span class="muted">Player N${i + 1}</span><b>${esc(c.player)}</b><code>${esc(c.seed)}</code></div>`).join('')
      : `<div class="muted">Nobody bet, so the server seed alone made the result.</div>`;
    const withSeeds = `
      <div class="kv"><span>Client seeds</span><span class="seeds">${seedRows}<small class="muted">Made in the browsers of the first ${clients.length === 1 ? 'player' : 'players'} to bet</small></span></div>
      <div class="kv"><span>Combined SHA-512</span><span><code id="f-combined">…</code><br><small class="muted">SHA-512 of the server seed and the client seeds, joined as text</small></span></div>
      <div class="kv"><span>Result</span><span class="triple">
        <span><small>Hex (13 digits)</small><code id="f-hex">…</code></span>
        <span><small>Decimal</small><code id="f-dec">…</code></span>
        <span><small>${edge / 100}% edge</small><b id="f-crash">…</b> <span id="f-crash-ok" class="check"></span></span>
      </span></div>`;
    detail.innerHTML = head + (seeded ? withSeeds : salted);

    const combined = seeded ? await combinedHash(h.seed, clients.map((c) => c.seed)) : '';
    const [hash, crash] = await Promise.all([
      sha256Hex(h.seed),
      seeded ? Promise.resolve(crashFromHash(combined, edge)) : salt ? crashPoint(h.seed, salt, edge) : Promise.resolve(0),
    ]);
    if (!detail.isConnected || $('f-hash') === null) return;
    $('f-hash').textContent = hash;
    const chain = $('f-chain');
    if (prev) {
      const ok = hash === prev.seed;
      chain.className = 'check ' + (ok ? 'ok' : 'bad');
      chain.textContent = ok ? `✓ equals round #${prev.round}'s seed: the chain links` : `✗ does not match round #${prev.round}'s seed`;
    } else {
      chain.className = 'check muted';
      chain.textContent = `Round #${h.round - 1} is not in view to compare.`;
    }
    const line = (ok: boolean, text: string) =>
      chain.insertAdjacentHTML('beforeend', `<br><span class="check ${ok ? 'ok' : 'bad'}">${ok ? '✓' : '✗'} ${text}</span>`);
    if (published) {
      const ok = hash === published;
      line(ok, ok ? `matches the hash this browser saw published before #${h.round} took bets` : `differs from the hash published before #${h.round} took bets`);
    }
    if (next) {
      const ok = (await sha256Hex(next.seed)) === h.seed;
      line(ok, ok ? `and is itself SHA-256 of round #${next.round}'s seed` : `is not SHA-256 of round #${next.round}'s seed`);
    }
    if (seeded) {
      $('f-combined').textContent = combined;
      $('f-hex').textContent = combined.slice(0, 13);
      $('f-dec').textContent = BigInt('0x' + combined.slice(0, 13)).toString();
    }
    const c = $('f-crash');
    const cok = $('f-crash-ok');
    if (seeded || salt) {
      c.textContent = mult(crash);
      cok.className = 'check ' + (crash === h.crash ? 'ok' : 'bad');
      cok.textContent = crash === h.crash ? '✓ matches' : `✗ server said ${mult(h.crash)}`;
    } else {
      c.textContent = 'needs the salt';
    }
  }

  // -------------------------------------------------------------- toasts

  toast(kind: 'win' | 'error' | 'info', icon: string, title: string, detail = '', ms = 3200): void {
    const el = document.createElement('div');
    el.className = `toast ${kind}`;
    el.innerHTML = `<span class="ico">${icon}</span><div>${title}${detail ? `<small>${detail}</small>` : ''}</div>`;
    this.els.toasts.prepend(el);
    while (this.els.toasts.children.length > 4) this.els.toasts.lastElementChild!.remove();
    setTimeout(() => {
      el.classList.add('out');
      setTimeout(() => el.remove(), 300);
    }, ms);
  }

  // -------------------------------------------------------------- render

  private render(s: Set<Section>): void {
    const g = this.game;
    if (s.has('conn') || s.has('round')) {
      this.els.conn.classList.toggle('on', g.connected && g.synced);
      this.els.connText.textContent = !g.connected ? 'Reconnecting' : g.synced ? 'Live' : 'Syncing';
      this.els.meName.textContent = g.user;
      if (g.user) this.els.meAvatar.src = avatarURL(g.user);
      this.els.roundLabel.textContent = g.round ? `Round #${g.round}` : '';
    }
    if (s.has('balance')) {
      this.balanceFrom = this.shownBalance;
      this.balanceTo = g.balance;
      this.balanceAt = performance.now();
      const el = this.els.balance;
      el.classList.remove('up', 'down');
      if (this.balanceFrom && g.balance !== this.balanceFrom) {
        el.classList.add(g.balance > this.balanceFrom ? 'up' : 'down');
        setTimeout(() => el.classList.remove('up', 'down'), 900);
      }
    }
    if (s.has('history')) this.renderHistory();
    if (s.has('players') || s.has('round')) this.renderPlayers();
    if (s.has('board') || s.has('balance')) this.renderBoard();
    if (s.has('mine')) {
      this.renderMine();
      this.renderSession();
    }
    if (s.has('bet') || s.has('round') || s.has('balance') || s.has('conn')) this.updateAction();
  }

  private renderHistory(): void {
    const hist = this.game.history;
    const top = hist[hist.length - 1]?.round ?? 0;
    const fresh = this.lastHistoryTop !== 0 && top !== this.lastHistoryTop;
    this.lastHistoryTop = top;
    this.els.history.innerHTML = [...hist]
      .reverse()
      .slice(0, 30)
      .map((h, i) => `<button class="hpill t-${tier(h.crash)}${fresh && i === 0 ? ' fresh' : ''}" data-round="${h.round}" title="Round #${h.round}">${mult(h.crash)}</button>`)
      .join('');
  }

  private renderPlayers(): void {
    const g = this.game;
    const e = this.els;
    const list = [...g.roundPlayers.values()];
    list.sort((a, b) => (a.user === g.user ? -1 : b.user === g.user ? 1 : b.amount - a.amount));
    const ended = g.phase === 'ended';
    e.rows.innerHTML = list.length
      ? list.slice(0, ROWS_MAX).map((p) => this.rowHTML(p, ended)).join('')
      : `<div class="empty">${g.phase === 'betting' ? 'Waiting for the first bets…' : 'No bets this round yet.'}</div>`;
    e.rowsMore.textContent = g.players > Math.min(list.length, ROWS_MAX) ? `Showing the ${Math.min(list.length, ROWS_MAX)} largest of ${g.players} bets` : '';
    // Betting: how many bet. Running: how many are still in, of all bets,
    // counting down as players cash out. After the crash those still in lost.
    const left = Math.max(0, g.players - g.cashedOut);
    const betting = g.phase === 'betting' || g.phase === 'connecting';
    e.sumLeft.textContent = String(betting ? g.players : left);
    e.sumOf.hidden = betting;
    e.sumBets.textContent = String(g.players);
    e.sumLabel.textContent = betting ? (g.players === 1 ? 'bet' : 'bets') : ended ? 'lost' : 'still in';
    e.sumPaid.textContent = usdShort(g.paid);
    e.sumBar.style.width = g.players ? `${(100 * (betting ? g.players : left)) / g.players}%` : '0';
    const top3 = list.filter((p) => p.user !== g.user).slice(0, 3);
    const stack = top3.map((p) => `<img src="${avatarURL(p.user)}" alt="">`).join('');
    e.stack.innerHTML = stack;
    // The stage corner: while the round runs, how many are still in (with
    // some of them); otherwise how many bet.
    const running = g.phase === 'running';
    const shown = running ? list.filter((p) => !p.cashout && p.user !== g.user).slice(0, 3) : top3;
    const n = running ? left : g.players;
    const label = running ? 'still in' : n === 1 ? 'bet' : 'bets';
    const avatars = shown.map((p) => `<img src="${avatarURL(p.user)}" alt="">`).join('');
    e.stagePlayers.innerHTML = `<div class="avatar-stack">${avatars}</div><span><b>${n.toLocaleString('en-US')}</b> ${label}</span>`;
    e.stagePlayers.classList.toggle('live', running);
    e.stagePlayers.style.visibility = g.players ? 'visible' : 'hidden';
  }

  private rowHTML(p: RoundPlayer, ended: boolean): string {
    const me = p.user === this.game.user;
    const won = !!p.cashout;
    const cls = `row${won ? ' won' : ended ? ' lost' : ''}${me ? ' me' : ''}`;
    return `<div class="${cls}">
      <span class="who"><img class="avatar" src="${avatarURL(p.user)}" alt=""><span>${me ? 'You' : esc(p.user)}</span></span>
      <span>${money(p.amount)}</span>
      <span>${won ? `<span class="xpill t-${tier(p.cashout!)}">${mult(p.cashout!)}</span>` : ''}</span>
      <span class="win">${won ? money(p.payout ?? 0) : ''}</span>
    </div>`;
  }

  private renderBoard(): void {
    const g = this.game;
    const b = g.board;
    this.els.boardRows.innerHTML = b.top.length
      ? b.top
          .map(
            (s) => `<div class="row top${s.user === g.user ? ' me' : ''}">
        <span class="rank r${s.rank}">${s.rank}</span>
        <span class="who"><img class="avatar" src="${avatarURL(s.user)}" alt=""><span>${s.user === g.user ? 'You' : esc(s.user)}</span></span>
        <span>${usd(s.balance)}</span></div>`,
          )
          .join('')
      : `<div class="empty">Standings appear after the first round.</div>`;
    const you = b.you;
    this.els.youCard.innerHTML = `
      <img class="avatar" src="${avatarURL(g.user || '?')}" alt="">
      <div><b>${esc(g.user)}</b><br><small>${usd(you?.balance ?? g.balance)}</small></div>
      <div class="you-rank"><b>${you ? '#' + you.rank : '—'}</b><small>of ${b.players || '—'} players</small></div>`;
  }

  private renderMine(): void {
    const rows = this.game.myBets;
    this.els.mineRows.innerHTML = rows.length
      ? rows
          .map((b) => {
            const won = b.status === 'cashed_out';
            const time = new Date(b.at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
            return `<div class="row ${won ? 'won' : b.status === 'lost' ? 'lost' : ''}">
          <span class="who"><span>#${b.round} <small class="muted">${time}</small></span></span>
          <span>${money(b.amount)}</span>
          <span>${won ? `<span class="xpill t-${tier(b.cashout!)}">${mult(b.cashout!)}</span>` : b.status === 'refunded' ? '<small class="muted">refund</small>' : ''}</span>
          <span class="win">${won ? money(b.payout ?? 0) : ''}</span></div>`;
          })
          .join('')
      : `<div class="empty">Your settled bets appear here.</div>`;
  }

  /** Totals over the player's recent settled bets. */
  private renderSession(): void {
    const bets = this.game.myBets.filter((b) => b.status !== 'refunded');
    const net = bets.reduce((s, b) => s + (b.payout ?? 0) - b.amount, 0);
    const wins = bets.filter((b) => b.status === 'cashed_out');
    const best = wins.reduce((m, b) => Math.max(m, b.cashout ?? 0), 0);
    const sign = net > 0 ? 'pos' : net < 0 ? 'neg' : '';
    $('session').innerHTML = `
      <div class="field-label">${bets.length === 1 ? 'Your last bet' : bets.length ? `Your last ${bets.length} bets` : 'Your bets'}</div>
      <div class="stat wide"><small>Net result</small><b class="${sign}">${net > 0 ? '+' : ''}${usd(net)}</b></div>
      <div class="stat"><small>Won</small><b>${bets.length ? Math.round((100 * wins.length) / bets.length) + '%' : '—'}</b></div>
      <div class="stat"><small>Best</small><b class="${best ? 't-' + tier(best) : ''}">${best ? mult(best) : '—'}</b></div>`;
  }

  /** Sets the big button from the bet, the queue and the phase. */
  private updateAction(): void {
    const g = this.game;
    const e = this.els;
    const bet = g.betNow();
    let cls = '';
    let title = 'Bet';
    let amount = usd(this.amount);
    let hint = 'Space';
    let disabled = false;
    if (!g.connected) {
      cls = 'waiting';
      title = 'Offline';
      amount = 'Reconnecting…';
      disabled = true;
    } else if (bet && bet.status === 'active') {
      if (g.phase === 'running') {
        cls = 'cashout';
        title = 'Cash out';
        amount = usd(Math.floor((bet.amount * g.current()) / 100));
      } else {
        cls = 'waiting';
        title = 'Bet placed';
        amount = `${usd(bet.amount)}${bet.auto_cashout ? ` · auto ${mult(bet.auto_cashout)}` : ''}`;
        hint = '';
        disabled = true;
      }
    } else if (this.ctl.queued) {
      cls = 'queued';
      title = 'Cancel';
      amount = `Waiting for next round`;
    } else if (bet && bet.status === 'cashed_out' && g.phase !== 'betting') {
      cls = 'won';
      title = `Won ${usd(bet.payout ?? 0)}`;
      amount = `at ${mult(bet.cashout ?? 0)} · bet next round`;
    } else if (bet && bet.status === 'lost' && g.phase !== 'betting') {
      cls = 'lost';
      title = 'Lost';
      amount = `${usd(bet.amount)} · bet next round`;
    } else if (g.phase !== 'betting') {
      title = 'Bet';
      amount = `${usd(this.amount)} · next round`;
    }
    if (this.ctl.busy) cls += ' busy';
    e.action.className = `action ${cls}`.trim();
    e.action.disabled = disabled;
    if (e.actionTitle.textContent !== title) e.actionTitle.textContent = title;
    if (e.actionAmount.textContent !== amount) e.actionAmount.textContent = amount;
    e.actionHint.textContent = hint;
  }

  // -------------------------------------------------------------- per frame

  private frame(): void {
    const g = this.game;
    const e = this.els;

    // Balance counts up or down over 600ms.
    const t = Math.min(1, (performance.now() - this.balanceAt) / 600);
    const ease = 1 - Math.pow(1 - t, 3);
    const shown = Math.round(this.balanceFrom + (this.balanceTo - this.balanceFrom) * ease);
    if (shown !== this.shownBalance || e.balance.textContent === '—') {
      this.shownBalance = shown;
      e.balance.textContent = g.hasBalance ? usd(shown) : '—';
    }

    let cls = '';
    let kicker = '';
    let text = '';
    let sub = '';
    const v = g.view();
    if (!g.connected || v.phase === 'connecting') {
      cls = 'betting';
      kicker = g.connected ? 'Syncing' : 'Connecting';
      text = '···';
    } else if (v.phase === 'betting') {
      cls = 'betting';
      const left = Math.max(0, g.bettingEnds - g.now());
      kicker = left > 0 ? 'Next round in' : 'Starting';
      text = left > 0 ? `${(left / 1000).toFixed(1)}s` : '···';
      sub = g.players ? `${g.players} ${g.players === 1 ? 'player' : 'players'} · ${usdShort(g.wagered)} wagered` : 'Place your bets';
    } else if (v.phase === 'running') {
      const x = g.current();
      text = mult(x);
      e.mult.style.setProperty('--glow', hexA(tierColor(x / 100), 0.45));
      e.mult.style.color = '';
      const bet = g.betNow();
      if (bet && bet.status === 'active') sub = `Your ${usd(bet.amount)} is worth ${usd(Math.floor((bet.amount * x) / 100))}`;
      else if (bet && bet.status === 'cashed_out') sub = `You cashed out at ${mult(bet.cashout ?? 0)}`;
    } else {
      cls = 'crashed';
      kicker = v.aborted ? 'Round cancelled' : 'Crashed';
      text = v.aborted ? '—' : mult(v.end);
      const bet = v.bet;
      sub = v.aborted ? 'All bets refunded' : bet?.status === 'cashed_out' ? `You won ${usd(bet.payout ?? 0)}` : bet?.status === 'lost' ? `You lost ${usd(bet.amount)}` : 'Next round soon';
    }
    if (cls !== this.lastOverlayClass) {
      e.overlay.className = `overlay ${cls}`;
      this.lastOverlayClass = cls;
      if (cls !== '') e.mult.style.removeProperty('--glow');
    }
    if (kicker !== this.lastKicker) e.kicker.textContent = this.lastKicker = kicker;
    if (text !== this.lastMult) e.mult.textContent = this.lastMult = text;
    if (sub !== this.lastSub) e.sub.textContent = this.lastSub = sub;

    // The cash-out button shows the live value.
    if (g.phase === 'running') this.updateAction();
  }
}

function hexA(c: number, a: number): string {
  return `rgba(${c >> 16},${(c >> 8) & 255},${c & 255},${a})`;
}

const ADJ = ['swift', 'lucky', 'cosmic', 'neon', 'silent', 'golden', 'wild', 'polar', 'solar', 'crimson', 'velvet', 'atomic'];
const NOUN = ['comet', 'falcon', 'otter', 'lynx', 'orca', 'nova', 'raven', 'tiger', 'heron', 'koi', 'puma', 'wren'];

export function randomName(): string {
  const r = (n: number) => Math.floor(Math.random() * n);
  return `${ADJ[r(ADJ.length)]}_${NOUN[r(NOUN.length)]}${r(90) + 10}`;
}
