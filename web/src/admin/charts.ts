// Small SVG charts for the house dashboard, with hover tooltips. No chart
// library: three forms are all it needs. Colours come from CSS custom
// properties (--series-won, --series-lost, --text-*, --grid) so the palette
// lives in one place, admin.css.

const NS = 'http://www.w3.org/2000/svg';

function el<K extends keyof SVGElementTagNameMap>(tag: K, attrs: Record<string, string | number> = {}): SVGElementTagNameMap[K] {
  const e = document.createElementNS(NS, tag);
  for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, String(v));
  return e;
}

/** About n round tick values covering [lo, hi]. */
function ticks(lo: number, hi: number, n = 4): number[] {
  if (hi === lo) hi = lo + 1;
  const raw = (hi - lo) / n;
  const mag = Math.pow(10, Math.floor(Math.log10(raw)));
  const step = [1, 2, 2.5, 5, 10].map((m) => m * mag).find((s) => s >= raw) ?? raw;
  const out: number[] = [];
  for (let v = Math.ceil(lo / step) * step; v <= hi + step * 1e-9; v += step) out.push(Math.round(v / step) * step);
  return out;
}

interface Frame {
  svg: SVGSVGElement;
  tip: HTMLDivElement;
  w: number;
  h: number;
}

/** Clears host and gives it a sized SVG and a tooltip. */
function frame(host: HTMLElement): Frame {
  host.replaceChildren();
  const w = Math.max(200, host.clientWidth);
  const h = Math.max(120, host.clientHeight);
  const svg = el('svg', { width: w, height: h, viewBox: `0 0 ${w} ${h}`, role: 'img' });
  const tip = document.createElement('div');
  tip.className = 'tip';
  tip.hidden = true;
  host.append(svg, tip);
  return { svg, tip, w, h };
}

function showTip(f: Frame, html: string, x: number, y: number): void {
  f.tip.innerHTML = html;
  f.tip.hidden = false;
  const tw = f.tip.offsetWidth;
  const th = f.tip.offsetHeight;
  const left = x + 14 + tw > f.w ? x - 14 - tw : x + 14;
  f.tip.style.left = `${Math.max(0, left)}px`;
  f.tip.style.top = `${Math.min(Math.max(0, y - th / 2), f.h - th)}px`;
}

function axisLabel(svg: SVGSVGElement, text: string, x: number, y: number, anchor: 'start' | 'middle' | 'end'): void {
  const t = el('text', { x, y, 'text-anchor': anchor, class: 'ax' });
  t.textContent = text;
  svg.append(t);
}

/** A rect with 4px rounded corners on the data end only (up or down). */
function bar(x: number, y0: number, y1: number, w: number, up: boolean): string {
  const r = Math.min(4, w / 2, Math.abs(y1 - y0));
  if (up) {
    // baseline y0 (bottom), data end y1 (top)
    return `M${x},${y0}V${y1 + r}Q${x},${y1} ${x + r},${y1}H${x + w - r}Q${x + w},${y1} ${x + w},${y1 + r}V${y0}Z`;
  }
  return `M${x},${y0}V${y1 - r}Q${x},${y1} ${x + r},${y1}H${x + w - r}Q${x + w},${y1} ${x + w},${y1 - r}V${y0}Z`;
}

const PAD = { l: 64, r: 14, t: 12, b: 26 };

// ---------------------------------------------------------------- line

export interface LinePoint {
  x: number; // round
  y: number; // cumulative value
  tip: string; // tooltip HTML
}

/** One series over rounds, with an area to zero and a hover crosshair. */
export function lineChart(host: HTMLElement, pts: LinePoint[], fmtY: (v: number) => string, empty: string): void {
  const f = frame(host);
  if (pts.length < 2) {
    host.insertAdjacentHTML('beforeend', `<div class="empty">${empty}</div>`);
    return;
  }
  const { svg, w, h } = f;
  const x0 = pts[0].x;
  const x1 = pts[pts.length - 1].x;
  let lo = Math.min(0, ...pts.map((p) => p.y));
  let hi = Math.max(0, ...pts.map((p) => p.y));
  const padY = (hi - lo || 1) * 0.08;
  lo -= lo < 0 ? padY : 0;
  hi += padY;
  const X = (v: number) => PAD.l + ((v - x0) / Math.max(1, x1 - x0)) * (w - PAD.l - PAD.r);
  const Y = (v: number) => PAD.t + (1 - (v - lo) / (hi - lo)) * (h - PAD.t - PAD.b);

  for (const v of ticks(lo, hi)) {
    svg.append(el('line', { x1: PAD.l, x2: w - PAD.r, y1: Y(v), y2: Y(v), class: v === 0 ? 'zero' : 'grid' }));
    axisLabel(svg, fmtY(v), PAD.l - 8, Y(v) + 4, 'end');
  }
  if (lo < 0 && !ticks(lo, hi).includes(0)) svg.append(el('line', { x1: PAD.l, x2: w - PAD.r, y1: Y(0), y2: Y(0), class: 'zero' }));
  for (const v of ticks(x0, x1, 5).filter(Number.isInteger)) {
    if (v < x0 || v > x1) continue;
    axisLabel(svg, `#${v}`, X(v), h - 8, 'middle');
  }

  const line = pts.map((p, i) => `${i ? 'L' : 'M'}${X(p.x).toFixed(1)},${Y(p.y).toFixed(1)}`).join('');
  svg.append(el('path', { d: `${line}L${X(x1)},${Y(0)}L${X(x0)},${Y(0)}Z`, class: 'area' }));
  svg.append(el('path', { d: line, class: 'line' }));
  const last = pts[pts.length - 1];
  svg.append(el('circle', { cx: X(last.x), cy: Y(last.y), r: 4, class: 'dot' }));

  const cross = el('line', { y1: PAD.t, y2: h - PAD.b, class: 'cross', visibility: 'hidden' });
  const hover = el('circle', { r: 5, class: 'dot ring', visibility: 'hidden' });
  const hit = el('rect', { x: PAD.l, y: 0, width: w - PAD.l - PAD.r, height: h, fill: 'transparent' });
  svg.append(cross, hover, hit);
  hit.addEventListener('pointermove', (ev) => {
    const r = svg.getBoundingClientRect();
    const mx = ev.clientX - r.left;
    const xv = x0 + ((mx - PAD.l) / (w - PAD.l - PAD.r)) * (x1 - x0);
    let best = pts[0];
    for (const p of pts) if (Math.abs(p.x - xv) < Math.abs(best.x - xv)) best = p;
    const px = X(best.x);
    const py = Y(best.y);
    cross.setAttribute('x1', String(px));
    cross.setAttribute('x2', String(px));
    hover.setAttribute('cx', String(px));
    hover.setAttribute('cy', String(py));
    cross.setAttribute('visibility', 'visible');
    hover.setAttribute('visibility', 'visible');
    showTip(f, best.tip, px, py);
  });
  hit.addEventListener('pointerleave', () => {
    cross.setAttribute('visibility', 'hidden');
    hover.setAttribute('visibility', 'hidden');
    f.tip.hidden = true;
  });
}

// ---------------------------------------------------------------- diverging bars

export interface BarDatum {
  x: number; // round
  y: number; // house result: positive won, negative lost
  tip: string;
}

/** Bars above and below zero: the house's result in each round. */
export function divergingBars(host: HTMLElement, data: BarDatum[], fmtY: (v: number) => string, empty: string): void {
  const f = frame(host);
  if (!data.length) {
    host.insertAdjacentHTML('beforeend', `<div class="empty">${empty}</div>`);
    return;
  }
  const { svg, w, h } = f;
  const max = Math.max(1, ...data.map((d) => Math.abs(d.y)));
  const lo = Math.min(0, ...data.map((d) => d.y)) * 1.08;
  const hi = Math.max(0, ...data.map((d) => d.y)) * 1.08 || max * 0.1;
  const Y = (v: number) => PAD.t + (1 - (v - lo) / (hi - lo || 1)) * (h - PAD.t - PAD.b);
  for (const v of ticks(lo, hi)) {
    svg.append(el('line', { x1: PAD.l, x2: w - PAD.r, y1: Y(v), y2: Y(v), class: v === 0 ? 'zero' : 'grid' }));
    axisLabel(svg, fmtY(v), PAD.l - 8, Y(v) + 4, 'end');
  }
  // A short history fills from the left at a readable width, not stretched.
  const slot = Math.min(36, (w - PAD.l - PAD.r) / data.length);
  const gap = slot > 4 ? 2 : 0; // the 2px surface gap between bars
  const bw = Math.max(1, slot - gap);
  const base = Y(0);
  data.forEach((d, i) => {
    const x = PAD.l + i * slot + gap / 2;
    const y = Y(d.y);
    if (d.y !== 0) svg.append(el('path', { d: bar(x, base, y, bw, d.y > 0), class: d.y > 0 ? 'won' : 'lost' }));
  });
  for (const i of ticks(0, data.length - 1, 5).filter(Number.isInteger)) {
    const d = data[i];
    if (d) axisLabel(svg, `#${d.x}`, PAD.l + i * slot + slot / 2, h - 8, 'middle');
  }
  svg.append(el('line', { x1: PAD.l, x2: w - PAD.r, y1: base, y2: base, class: 'zero' }));

  const mark = el('rect', { y: PAD.t, height: h - PAD.t - PAD.b, class: 'hover-band', visibility: 'hidden' });
  const hit = el('rect', { x: PAD.l, y: 0, width: slot * data.length, height: h, fill: 'transparent' });
  svg.insertBefore(mark, svg.firstChild);
  svg.append(hit);
  hit.addEventListener('pointermove', (ev) => {
    const r = svg.getBoundingClientRect();
    const i = Math.min(data.length - 1, Math.max(0, Math.floor((ev.clientX - r.left - PAD.l) / slot)));
    const x = PAD.l + i * slot;
    mark.setAttribute('x', String(x));
    mark.setAttribute('width', String(slot));
    mark.setAttribute('visibility', 'visible');
    showTip(f, data[i].tip, x + slot / 2, Y(data[i].y));
  });
  hit.addEventListener('pointerleave', () => {
    mark.setAttribute('visibility', 'hidden');
    f.tip.hidden = true;
  });
}

// ---------------------------------------------------------------- distribution

export interface Bin {
  label: string;
  observed: number;
  expected: number;
  tip: string;
}

/** Observed counts per bin as bars, with the expected count as a tick. */
export function distribution(host: HTMLElement, bins: Bin[], empty: string): void {
  const f = frame(host);
  const total = bins.reduce((s, b) => s + b.observed, 0);
  if (!total) {
    host.insertAdjacentHTML('beforeend', `<div class="empty">${empty}</div>`);
    return;
  }
  const { svg, w, h } = f;
  const pad = { ...PAD, l: 40 };
  const hi = Math.max(...bins.map((b) => Math.max(b.observed, b.expected))) * 1.1;
  const Y = (v: number) => pad.t + (1 - v / hi) * (h - pad.t - pad.b);
  for (const v of ticks(0, hi, 3).filter(Number.isInteger)) { // counts: whole rounds only
    svg.append(el('line', { x1: pad.l, x2: w - pad.r, y1: Y(v), y2: Y(v), class: v === 0 ? 'zero' : 'grid' }));
    axisLabel(svg, String(v), pad.l - 8, Y(v) + 4, 'end');
  }
  const slot = (w - pad.l - pad.r) / bins.length;
  const bw = Math.min(40, slot - 8);
  bins.forEach((b, i) => {
    const cx = pad.l + i * slot + slot / 2;
    if (b.observed > 0) svg.append(el('path', { d: bar(cx - bw / 2, Y(0), Y(b.observed), bw, true), class: 'obs' }));
    svg.append(el('line', { x1: cx - bw / 2 - 4, x2: cx + bw / 2 + 4, y1: Y(b.expected), y2: Y(b.expected), class: 'exp' }));
    // Narrow: label each bin by its lower bound alone ("1.2" for "1.2–1.5").
    axisLabel(svg, slot < 48 ? b.label.split('–')[0] : b.label, cx, h - 8, 'middle');
  });
  const mark = el('rect', { y: pad.t, height: h - pad.t - pad.b, class: 'hover-band', visibility: 'hidden' });
  const hit = el('rect', { x: pad.l, y: 0, width: w - pad.l - pad.r, height: h, fill: 'transparent' });
  svg.insertBefore(mark, svg.firstChild);
  svg.append(hit);
  hit.addEventListener('pointermove', (ev) => {
    const r = svg.getBoundingClientRect();
    const i = Math.min(bins.length - 1, Math.max(0, Math.floor((ev.clientX - r.left - pad.l) / slot)));
    mark.setAttribute('x', String(pad.l + i * slot));
    mark.setAttribute('width', String(slot));
    mark.setAttribute('visibility', 'visible');
    showTip(f, bins[i].tip, pad.l + i * slot + slot / 2, Y(Math.max(bins[i].observed, bins[i].expected)));
  });
  hit.addEventListener('pointerleave', () => {
    mark.setAttribute('visibility', 'hidden');
    f.tip.hidden = true;
  });
}
