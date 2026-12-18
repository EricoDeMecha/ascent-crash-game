import '@fontsource-variable/inter';
import '../style.css';
import './admin.css';
import { type Bin, distribution, divergingBars, lineChart } from './charts';

// ------------------------------------------------------------------ wire types (internal/gateway/admin.go, internal/bus/admin.go)

interface Round {
  round: number;
  ended_at?: string;
  status: 'ended' | 'aborted';
  crash: number;
  bets: number;
  wagered: number;
  paid: number;
}

interface Live {
  server_time: number;
  synced: boolean;
  instance: string;
  epoch: number;
  connections: number;
  users: number;
  round: number;
  phase: 'betting' | 'running' | 'ended' | '';
  betting_ends?: number;
  started_at?: number;
  k: number;
  players: number;
  still_in: number;
  wagered: number;
  paid: number;
  active: number;
  largest_active: number;
  limits?: { min_bet: number; max_bet: number; max_multiplier: number; max_profit: number; edge_bp: number };
  round_loss_cap: number;
  recent: Round[]; // oldest first
}

interface Totals {
  rounds: number;
  aborted: number;
  bets: number;
  wagered: number;
  paid: number;
}

interface Player {
  user: string;
  balance: number;
  deposited: number;
}

interface Stats {
  at: string;
  all: Totals;
  day: Totals;
  rounds: Round[] | null; // newest first
  players: { total: number; broke: number; balances: number; deposited: number };
  winners: Player[] | null;
  losers: Player[] | null;
  big_wins: { user: string; round: number; stake: number; payout: number }[] | null;
  health: { ledger_seq: number; stream_seq: number; engine_token: number; unplaced: number };
  audit: { at: string; house_account: number; books_sum: number };
}

// ------------------------------------------------------------------ formatting

const fmt2 = new Intl.NumberFormat('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 });
const fmtInt = new Intl.NumberFormat('en-US');
const fmtCompact = new Intl.NumberFormat('en-US', { notation: 'compact', maximumFractionDigits: 1 });
const usd = (c: number) => (c < 0 ? '−$' : '$') + fmt2.format(Math.abs(c) / 100);
const usdShort = (c: number) => (Math.abs(c) < 100_000 ? usd(c) : (c < 0 ? '−$' : '$') + fmtCompact.format(Math.abs(c) / 100));
const signed = (c: number) => (c > 0 ? '+' : '') + usd(c);
const signedShort = (c: number) => (c > 0 ? '+' : '') + usdShort(c);
const mult = (x100: number) => (x100 / 100).toFixed(2) + 'x';
const pct = (v: number, digits = 2) => (v * 100).toFixed(digits) + '%';
const esc = (s: string) => s.replace(/[&<>"']/g, (c) => `&#${c.charCodeAt(0)};`);
const ago = (t: number) => {
  const s = Math.max(0, Math.round((Date.now() - t) / 1000));
  return s < 60 ? `${s}s ago` : `${Math.round(s / 60)}m ago`;
};
const $ = <T extends HTMLElement = HTMLElement>(id: string) => document.getElementById(id) as T;

type Status = 'good' | 'warning' | 'critical' | 'info';
const ICON: Record<Status, string> = { good: '✓', warning: '!', critical: '✕', info: 'i' };
const badge = (s: Status, label: string) => `<span class="st st-${s}"><i>${ICON[s]}</i>${label}</span>`;

// ------------------------------------------------------------------ state

const TOKEN_KEY = 'ascent.admin.token';
let token = '';
let live: Live | null = null;
let liveAt = 0;
let clockOffset = 0;
let stats: Stats | null = null;
let noLedger = false;
let statsAt = 0;
let lastChartsKey = '';
let lastEpoch = 0;
/** When the engine lease changed hands, seen while this page is open. */
const takeovers: number[] = [];

class Unauthorized extends Error {}

async function get<T>(path: string): Promise<{ status: number; body: T }> {
  const r = await fetch(path, { headers: { Authorization: `Bearer ${token}` }, cache: 'no-store' });
  if (r.status === 401) throw new Unauthorized();
  return { status: r.status, body: (await r.json()) as T };
}

// ------------------------------------------------------------------ login

function signIn(err = ''): void {
  $('dash').hidden = true;
  $('signout').hidden = true;
  $('login-error').textContent = err;
  const d = $<HTMLDialogElement>('login');
  if (!d.open) d.showModal();
  $<HTMLInputElement>('token').focus();
}

$('login').addEventListener('cancel', (e) => e.preventDefault());
$('login-form').addEventListener('submit', (e) => {
  const v = $<HTMLInputElement>('token').value.trim();
  if (!v) {
    e.preventDefault();
    return;
  }
  token = v;
  sessionStorage.setItem(TOKEN_KEY, token);
  void start();
});
$('signout').onclick = () => {
  sessionStorage.removeItem(TOKEN_KEY);
  token = '';
  stop();
  signIn();
};

// ------------------------------------------------------------------ polling

let timers: number[] = [];
function stop(): void {
  timers.forEach(clearInterval);
  timers = [];
}

async function pollLive(): Promise<void> {
  try {
    const sent = Date.now();
    const { status, body } = await get<Live>('/admin/api/live');
    if (status !== 200) throw new Error();
    live = body;
    liveAt = Date.now();
    if (body.epoch) {
      if (lastEpoch && body.epoch !== lastEpoch) takeovers.push(liveAt);
      lastEpoch = body.epoch;
    }
    clockOffset = body.server_time - (sent + liveAt) / 2;
    renderLive();
    renderHealth();
    if (noLedger) renderFromRounds();
  } catch (e) {
    if (e instanceof Unauthorized) return fail();
    setStatus('critical', 'Gateway unreachable');
  }
}

async function pollStats(): Promise<void> {
  try {
    const { status, body } = await get<Stats | { error: string; message: string }>('/admin/api/stats');
    if (status === 200) {
      stats = body as Stats;
      statsAt = Date.now();
      noLedger = false;
    } else if ((body as { error: string }).error === 'no_ledger') {
      noLedger = true;
      stats = null;
    }
    renderNotice();
    renderFromRounds();
    renderHealth();
  } catch (e) {
    if (e instanceof Unauthorized) return fail();
  }
}

function fail(): void {
  stop();
  sessionStorage.removeItem(TOKEN_KEY);
  signIn('That token was not accepted.');
}

async function start(): Promise<void> {
  stop();
  try {
    const { status } = await get<Live>('/admin/api/live');
    if (status !== 200) throw new Error();
  } catch (e) {
    if (e instanceof Unauthorized) return fail();
  }
  $<HTMLDialogElement>('login').close();
  $('dash').hidden = false;
  $('signout').hidden = false;
  await Promise.all([pollLive(), pollStats()]);
  timers.push(window.setInterval(pollLive, 1000), window.setInterval(pollStats, 5000));
}

// ------------------------------------------------------------------ rendering

function setStatus(s: Status, text: string): void {
  $('status').className = `a-status st-${s}`;
  $('status-text').textContent = text;
}

function renderNotice(): void {
  const n = $('notice');
  n.hidden = !noLedger;
  if (noLedger) {
    n.innerHTML = `${badge('info', 'No ledger')}<span>Balances live in memory, so there is no history to read. The figures cover the
      rounds since this gateway started; player and audit figures need a database (<code>make up</code> runs with one).</span>`;
  }
}

/** Rounds oldest first, from the ledger or, without one, from the gateway. */
function rounds(): Round[] {
  if (stats?.rounds) return [...stats.rounds].reverse();
  return live?.recent ?? [];
}

function totals(): { all: Totals; day: Totals | null } {
  if (stats) return { all: stats.all, day: stats.day };
  const all: Totals = { rounds: 0, aborted: 0, bets: 0, wagered: 0, paid: 0 };
  for (const r of rounds()) {
    if (r.status === 'aborted') {
      all.aborted++;
      continue;
    }
    all.rounds++;
    all.bets += r.bets;
    all.wagered += r.wagered;
    all.paid += r.paid;
  }
  return { all, day: null };
}

function edge(): number {
  return (live?.limits?.edge_bp ?? 100) / 10_000;
}

function renderFromRounds(): void {
  const rs = rounds();
  const key = `${stats?.at ?? ''}|${rs.length}|${rs[rs.length - 1]?.round ?? 0}|${noLedger}|${document.body.clientWidth}`;
  renderKpis();
  if (key === lastChartsKey) return;
  lastChartsKey = key;
  renderCharts(rs);
  renderTables(rs);
}

function tile(label: string, value: string, sub: string, title = ''): string {
  return `<div class="kpi" title="${esc(title)}"><small>${label}</small><b>${value}</b><span>${sub}</span></div>`;
}

function renderKpis(): void {
  const { all, day } = totals();
  const house = all.wagered - all.paid;
  const rtp = all.wagered ? all.paid / all.wagered : 0;
  const scope = stats ? 'all time' : 'this run';
  const tiles = [
    tile(
      `House result · ${scope}`,
      signedShort(house),
      day ? `${signedShort(day.wagered - day.paid)} in the last 24h` : `${all.rounds} rounds`,
      'Stakes taken minus payouts, over ended rounds',
    ),
    tile(
      'Return to players',
      all.wagered ? pct(rtp) : '—',
      `expected ${pct(1 - edge())} · hold ${all.wagered ? pct(1 - rtp) : '—'}`,
      'Payouts ÷ stakes. Close to the expected value over many rounds; short runs swing widely.',
    ),
    tile('Wagered', usdShort(all.wagered), `${fmtInt.format(all.bets)} bets · paid ${usdShort(all.paid)}`),
    tile(
      'Rounds',
      fmtInt.format(all.rounds),
      day ? `${fmtInt.format(day.rounds)} in 24h · ${all.aborted} aborted` : `${all.aborted} aborted`,
    ),
    tile(
      'Players',
      stats ? fmtInt.format(stats.players.total) : fmtInt.format(live?.users ?? 0),
      stats
        ? `${fmtInt.format(live?.users ?? 0)} online · ${fmtInt.format(stats.players.broke)} broke`
        : 'online now',
    ),
    stats
      ? tile(
          'Player balances',
          usdShort(stats.players.balances),
          `of ${usdShort(stats.players.deposited)} granted`,
          'Everything players hold, against everything they were given',
        )
      : tile('Player balances', '—', 'needs the ledger'),
  ];
  $('kpis').innerHTML = tiles.join('');
}

function renderCharts(rs: Round[]): void {
  const ended = rs.filter((r) => r.status === 'ended');
  const { all } = totals();
  // The ledger's window is the latest rounds: start the line where the
  // rounds before it left the house.
  const windowHouse = ended.reduce((s, r) => s + r.wagered - r.paid, 0);
  let cum = stats ? all.wagered - all.paid - windowHouse : 0;
  const pts = ended.map((r) => {
    const h = r.wagered - r.paid;
    cum += h;
    return {
      x: r.round,
      y: cum,
      tip: `<b>Round #${r.round}</b><br>House total <b>${signed(cum)}</b><br>This round ${signed(h)} · crash ${mult(r.crash)}`,
    };
  });
  $('cum-sub').textContent = ended.length ? `last ${ended.length} rounds` : '';
  lineChart($('chart-cum'), pts, usdShort, 'Waiting for the first rounds to end…');

  const lastN = rs.slice(-120);
  divergingBars(
    $('chart-bars'),
    lastN.map((r) => {
      const h = r.status === 'ended' ? r.wagered - r.paid : 0;
      return {
        x: r.round,
        y: h,
        tip:
          r.status === 'aborted'
            ? `<b>Round #${r.round}</b><br>Aborted: ${r.bets} bets refunded`
            : `<b>Round #${r.round}</b> · crash ${mult(r.crash)}<br>${r.bets} bets · wagered ${usd(r.wagered)} · paid ${usd(r.paid)}<br>House <b>${signed(h)}</b>`,
      };
    }),
    usdShort,
    'Waiting for the first rounds to end…',
  );

  // Crash points against P(crash ≥ x) = (1 − edge) / x.
  const edges = [100, 120, 150, 200, 300, 500, 1000, 10000, Infinity];
  const labels = ['1–1.2', '1.2–1.5', '1.5–2', '2–3', '3–5', '5–10', '10–100', '100+'];
  const S = (x: number) => (x <= 100 ? 1 : x === Infinity ? 0 : (1 - edge()) / (x / 100));
  const n = ended.length;
  const bins: Bin[] = labels.map((label, i) => {
    const observed = ended.filter((r) => r.crash >= edges[i] && r.crash < edges[i + 1]).length;
    const p = S(edges[i]) - S(edges[i + 1]);
    return {
      label,
      observed,
      expected: n * p,
      tip: `<b>${label}x</b><br>${observed} rounds (${n ? pct(observed / n, 1) : '—'})<br>expected ${(n * p).toFixed(1)} (${pct(p, 1)})`,
    };
  });
  $('dist-sub').textContent = n ? `${n} rounds` : '';
  distribution($('chart-dist'), bins, 'No rounds yet.');
  $('dist-table').innerHTML =
    '<tr><th>Crash</th><th>Rounds</th><th>Share</th><th>Expected</th></tr>' +
    bins.map((b) => `<tr><td>${b.label}x</td><td>${b.observed}</td><td>${n ? pct(b.observed / n, 1) : '—'}</td><td>${b.expected.toFixed(1)}</td></tr>`).join('');
}

function renderTables(rs: Round[]): void {
  const recent = [...rs].reverse().slice(0, 60);
  $('rounds-sub').textContent = noLedger ? 'since gateway start' : '';
  $('rounds-table').innerHTML =
    '<thead><tr><th>Round</th><th>Time</th><th>Crash</th><th>Bets</th><th>Wagered</th><th>House</th></tr></thead><tbody>' +
    (recent
      .map((r) => {
        const t = r.ended_at ? new Date(r.ended_at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' }) : '';
        if (r.status === 'aborted') return `<tr class="dim"><td>#${r.round}</td><td>${t}</td><td colspan="4">aborted, ${r.bets} refunded</td></tr>`;
        return `<tr><td>#${r.round}</td><td>${t}</td><td>${mult(r.crash)}</td><td>${r.bets}</td><td>${usdShort(r.wagered)}</td><td>${signedShort(r.wagered - r.paid)}</td></tr>`;
      })
      .join('') || '<tr><td colspan="6" class="muted">No rounds yet.</td></tr>') +
    '</tbody>';

  const players = (list: Player[] | null | undefined) =>
    '<thead><tr><th>Player</th><th>Balance</th><th>Net</th></tr></thead><tbody>' +
    (stats
      ? (list ?? []).map((p) => `<tr><td>${esc(p.user)}</td><td>${usd(p.balance)}</td><td>${signed(p.balance - p.deposited)}</td></tr>`).join('') ||
        '<tr><td colspan="3" class="muted">No players yet.</td></tr>'
      : '<tr><td colspan="3" class="muted">Needs the ledger.</td></tr>') +
    '</tbody>';
  $('winners').innerHTML = players(stats?.winners);
  $('losers').innerHTML = players(stats?.losers);
  $('bigwins').innerHTML =
    '<thead><tr><th>Player</th><th>Round</th><th>Mult.</th><th>Profit</th></tr></thead><tbody>' +
    (stats
      ? (stats.big_wins ?? [])
          .map((w) => `<tr><td>${esc(w.user)}</td><td>#${w.round}</td><td>${mult(Math.floor((w.payout * 100) / w.stake))}</td><td>${signed(w.payout - w.stake)}</td></tr>`)
          .join('') || '<tr><td colspan="4" class="muted">No wins yet.</td></tr>'
      : '<tr><td colspan="4" class="muted">Needs the ledger.</td></tr>') +
    '</tbody>';
}

function renderHealth(): void {
  const rows: string[] = [];
  const row = (name: string, st: string, detail: string) =>
    rows.push(`<div class="h-row"><span class="h-name">${name}</span>${st}<span class="h-detail">${detail}</span></div>`);
  if (live) {
    row(
      'Engine',
      live.synced ? badge('good', 'In sync') : badge('critical', 'Not synced'),
      `instance ${esc(live.instance.slice(0, 8)) || '—'} · lease ${live.epoch || '—'}`,
    );
  }
  if (stats) {
    const h = stats.health;
    const lag = Math.max(0, h.stream_seq - h.ledger_seq);
    row(
      'Ledger',
      !h.stream_seq ? badge('info', 'Unknown') : lag <= 200 ? badge('good', 'Up to date') : lag <= 5000 ? badge('warning', 'Behind') : badge('critical', 'Far behind'),
      `${fmtInt.format(lag)} events to apply · ${fmtInt.format(h.ledger_seq)} applied`,
    );
    row(
      'Unplaced stakes',
      h.unplaced === 0 ? badge('good', 'None') : badge('warning', `${h.unplaced} waiting`),
      'debited over a minute ago, not yet in a round; refunded once provably orphaned',
    );
    const a = stats.audit;
    row(
      'Books',
      a.books_sum === 0 ? badge('good', 'Balanced') : badge('critical', `Off by ${usd(a.books_sum)}`),
      `house account ${signed(a.house_account)} · checked ${ago(Date.parse(a.at))}`,
    );
    row(
      'Leadership',
      takeovers.length === 0 ? badge('good', 'Stable') : badge('warning', `Taken over ${ago(takeovers[takeovers.length - 1])}`),
      `lease token ${h.engine_token} · ${takeovers.length ? `${takeovers.length} takeover${takeovers.length > 1 ? 's' : ''}` : 'no takeover'} since this page opened`,
    );
  } else if (noLedger) {
    row('Ledger', badge('info', 'None'), 'in-memory balances; run with a database for the books');
  }
  if (live) {
    row('Gateway', badge('info', `${fmtInt.format(live.connections)} sockets`), `${fmtInt.format(live.users)} players connected to this gateway`);
  }
  $('health').innerHTML = rows.join('');
  $('health-at').textContent = statsAt ? `ledger ${ago(statsAt)}` : '';
}

/** The live round's static parts; the per-frame parts are in frame(). */
function renderLive(): void {
  if (!live) return;
  const l = live;
  setStatus(l.synced ? 'good' : 'warning', l.synced ? 'Live' : 'Syncing');
  const cap = l.round_loss_cap;
  $('live').innerHTML = `
    <div class="card-head">
      <h2>Round #${l.round || '—'}</h2>
      <span class="phase phase-${l.phase || 'none'}" id="lv-phase"></span>
    </div>
    <div class="live-grid">
      <div class="live-mult"><small>Multiplier</small><b id="lv-mult">—</b></div>
      <div class="live-stats">
        <div><small>Players</small><b>${fmtInt.format(l.players)}</b></div>
        <div><small>Still in</small><b>${fmtInt.format(l.still_in)}</b></div>
        <div><small>Wagered</small><b>${usdShort(l.wagered)}</b></div>
        <div><small>Paid so far</small><b>${usdShort(l.paid)}</b></div>
        <div><small>Stake riding</small><b>${usdShort(l.active)}</b></div>
        <div><small>Largest stake riding</small><b>${usdShort(l.largest_active)}</b></div>
      </div>
    </div>
    <div class="exposure">
      <div class="exp-line">
        <span>If everyone still in cashed out now, the house would be at</span>
        <b id="lv-house">—</b>
      </div>
      <div class="meter" role="meter" aria-label="Round loss against the cap" aria-valuemin="0" aria-valuemax="100" id="lv-meter"><i id="lv-fill"></i></div>
      <div class="exp-foot">
        <span id="lv-exp-status"></span>
        <span class="muted">${cap ? `round loss cap ${usdShort(cap)}: at the cap everyone still in is paid out and the round stops climbing` : 'no round loss cap'}</span>
      </div>
    </div>`;
}

/** Per animation frame: the multiplier, countdown and live exposure. */
function frame(): void {
  requestAnimationFrame(frame);
  const l = live;
  if (!l || !document.getElementById('lv-mult')) return;
  const now = Date.now() + clockOffset;
  let m = 1;
  let phaseText = '';
  if (l.phase === 'running' && l.started_at) {
    m = Math.exp(l.k * Math.max(0, now - l.started_at));
    phaseText = 'Running';
  } else if (l.phase === 'betting') {
    phaseText = `Betting · ${Math.max(0, ((l.betting_ends ?? now) - now) / 1000).toFixed(1)}s`;
  } else if (l.phase === 'ended') {
    phaseText = 'Ended';
  }
  if (Date.now() - liveAt > 4000) phaseText = 'Stale';
  $('lv-phase').textContent = phaseText;
  $('lv-mult').textContent = l.phase === 'running' ? (Math.floor(m * 100) / 100).toFixed(2) + 'x' : '—';
  const house = l.wagered - l.paid - Math.floor(l.active * (l.phase === 'running' ? m : 1));
  $('lv-house').textContent = signed(house);
  const loss = Math.max(0, -house);
  const cap = l.round_loss_cap;
  const frac = cap ? Math.min(1, loss / cap) : 0;
  const st: Status = frac < 0.5 ? 'good' : frac < 0.8 ? 'warning' : 'critical';
  const fill = $('lv-fill');
  fill.style.width = `${(frac * 100).toFixed(2)}%`;
  fill.className = `fill-${st}`;
  $('lv-meter').setAttribute('aria-valuenow', (frac * 100).toFixed(0));
  $('lv-exp-status').innerHTML = cap
    ? badge(st, loss === 0 ? 'House ahead' : `${pct(frac, 1)} of the cap`)
    : badge('info', loss === 0 ? 'House ahead' : `${usdShort(loss)} down`);
}

// ------------------------------------------------------------------ boot

window.addEventListener('resize', () => {
  lastChartsKey = '';
  renderFromRounds();
});
setInterval(() => renderHealth(), 5000);
requestAnimationFrame(frame);

const fromHash = new URLSearchParams(location.hash.slice(1)).get('token');
if (fromHash) {
  sessionStorage.setItem(TOKEN_KEY, fromHash);
  history.replaceState(null, '', location.pathname + location.search);
}
token = sessionStorage.getItem(TOKEN_KEY) ?? '';
if (token) void start();
else signIn();
