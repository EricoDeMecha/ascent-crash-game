import { Application, Container, FillGradient, Graphics, Sprite, Text, Texture } from 'pixi.js';
import { mult } from './format';
import type { Game } from './store';

// The stage: a drifting starfield, the climbing curve with its glow and
// fill, a comet at its head shedding a trail, and an explosion at the crash.
// Everything is drawn from Game every frame; nothing here holds game state.

const PAD = { l: 60, r: 40, t: 40, b: 40 };
/** The countdown ring's radius; style.css places the stats line below it. */
const RING_R = 104;
const FONT = 'Inter Variable, Inter, system-ui, sans-serif';

const COL = {
  cyan: 0x2de2e6,
  violet: 0x8b5cf6,
  pink: 0xff3ea5,
  gold: 0xffc93c,
  red: 0xff4d5e,
  grid: 0x9aa6e0,
  label: 0x6f7799,
  mine: 0x34d399,
};

function lerpColor(a: number, b: number, t: number): number {
  const ar = a >> 16, ag = (a >> 8) & 255, ab = a & 255;
  const br = b >> 16, bg = (b >> 8) & 255, bb = b & 255;
  return (
    (Math.round(ar + (br - ar) * t) << 16) |
    (Math.round(ag + (bg - ag) * t) << 8) |
    Math.round(ab + (bb - ab) * t)
  );
}

/** Curve colour by multiplier, blended in log space: cyan → violet → pink → gold. */
export function tierColor(m: number): number {
  const stops: [number, number][] = [
    [1, COL.cyan],
    [2, COL.violet],
    [10, COL.pink],
    [100, COL.gold],
  ];
  if (m <= 1) return COL.cyan;
  for (let i = 1; i < stops.length; i++) {
    const [x1, c1] = stops[i];
    if (m <= x1) {
      const [x0, c0] = stops[i - 1];
      return lerpColor(c0, c1, Math.log(m / x0) / Math.log(x1 / x0));
    }
  }
  return COL.gold;
}

function radialTexture(size: number, stops: [number, string][]): Texture {
  const c = document.createElement('canvas');
  c.width = c.height = size;
  const g = c.getContext('2d')!;
  const grd = g.createRadialGradient(size / 2, size / 2, 0, size / 2, size / 2, size / 2);
  for (const [o, col] of stops) grd.addColorStop(o, col);
  g.fillStyle = grd;
  g.fillRect(0, 0, size, size);
  return Texture.from(c);
}

const NICE_Y = [0.1, 0.2, 0.25, 0.5, 1, 2, 2.5, 5, 10, 20, 25, 50, 100, 200, 250, 500, 1000, 2000, 5000, 10000, 20000, 50000, 100000];
const NICE_X = [1, 2, 5, 10, 15, 20, 30, 60, 120, 300, 600, 1200, 1800, 3600];

function niceStep(raw: number, steps: number[]): number {
  return steps.find((s) => s >= raw) ?? steps[steps.length - 1];
}

interface Particle {
  s: Sprite;
  vx: number;
  vy: number;
  life: number;
  max: number;
  size: number;
  grow: number;
  drag: number;
  alpha: number;
}

interface TagView {
  root: Container;
  bg: Graphics;
  text: Text;
  dot: Graphics;
  key: string;
}

export class Scene {
  readonly app = new Application();

  private world = new Container();
  private bg = new Graphics();
  private bgGradient = new FillGradient({
    type: 'linear',
    start: { x: 0, y: 0 },
    end: { x: 0, y: 1 },
    colorStops: [
      { offset: 0, color: '#151a3a' },
      { offset: 0.55, color: '#0e1128' },
      { offset: 1, color: '#090b17' },
    ],
    textureSpace: 'local',
  });
  private areaGradient = new FillGradient({
    type: 'linear',
    start: { x: 0, y: 0 },
    end: { x: 0, y: 1 },
    colorStops: [
      { offset: 0, color: 'rgba(255,255,255,0.30)' },
      { offset: 1, color: 'rgba(255,255,255,0.03)' },
    ],
    textureSpace: 'local',
  });
  private nebula: Sprite[] = [];
  private stars: { s: Sprite; depth: number; tw: number }[] = [];
  private grid = new Graphics();
  private labels: Text[] = [];
  private area = new Graphics();
  private glowWide = new Graphics();
  private glowMid = new Graphics();
  private line = new Graphics();
  private ring = new Graphics();
  private fx = new Container();
  private orbHalo!: Sprite;
  private orbCore!: Sprite;
  private tagLayer = new Container();
  private tags: TagView[] = [];
  private particles: Particle[] = [];
  private spare: Sprite[] = [];

  private dotTex!: Texture;
  private haloTex!: Texture;

  private xMax = 10_000; // ms across the plot
  private yMax = 2; // multiplier at the top of the plot
  private shake = 0;
  private flash = 0;
  private lastRound = -1;
  private lastPhase = '';
  private head = { x: 0, y: 0 };
  private w = 0;
  private h = 0;
  private time = 0;
  private emitCarry = 0;

  constructor(
    private host: HTMLElement,
    private game: Game,
  ) {}

  async init(): Promise<void> {
    await this.app.init({
      resizeTo: this.host,
      antialias: true,
      backgroundAlpha: 0,
      autoDensity: true,
      resolution: Math.min(window.devicePixelRatio || 1, 2),
      preference: 'webgl',
    });
    this.app.canvas.classList.add('stage-canvas');
    this.host.prepend(this.app.canvas);

    this.dotTex = radialTexture(64, [
      [0, 'rgba(255,255,255,1)'],
      [0.25, 'rgba(255,255,255,0.85)'],
      [0.6, 'rgba(255,255,255,0.18)'],
      [1, 'rgba(255,255,255,0)'],
    ]);
    this.haloTex = radialTexture(256, [
      [0, 'rgba(255,255,255,0.9)'],
      [0.15, 'rgba(255,255,255,0.45)'],
      [0.45, 'rgba(255,255,255,0.10)'],
      [1, 'rgba(255,255,255,0)'],
    ]);

    const stage = this.app.stage;
    stage.addChild(this.bg, this.world);

    for (const [tint, alpha] of [
      [0x6d4aff, 0.28],
      [0x14b8c4, 0.2],
    ] as const) {
      const s = new Sprite(this.haloTex);
      s.anchor.set(0.5);
      s.tint = tint;
      s.alpha = alpha;
      s.blendMode = 'add';
      this.nebula.push(s);
      this.world.addChild(s);
    }
    const starLayer = new Container();
    for (let i = 0; i < 160; i++) {
      const s = new Sprite(this.dotTex);
      s.anchor.set(0.5);
      s.blendMode = 'add';
      const depth = 0.2 + Math.random() * 0.8;
      s.scale.set((0.04 + depth * 0.08) * (Math.random() < 0.08 ? 1.8 : 1));
      s.alpha = 0.15 + depth * 0.5;
      s.tint = Math.random() < 0.2 ? 0xb9c6ff : 0xffffff;
      s.position.set(Math.random() * 2000, Math.random() * 1200);
      this.stars.push({ s, depth, tw: Math.random() * Math.PI * 2 });
      starLayer.addChild(s);
    }
    this.world.addChild(starLayer, this.grid);

    for (let i = 0; i < 24; i++) {
      const t = new Text({ text: '', style: { fontFamily: FONT, fontSize: 11, fontWeight: '500', fill: COL.label } });
      t.visible = false;
      this.labels.push(t);
      this.world.addChild(t);
    }

    this.glowWide.blendMode = 'add';
    this.glowMid.blendMode = 'add';
    this.world.addChild(this.area, this.glowWide, this.glowMid, this.line, this.ring, this.tagLayer, this.fx);

    this.orbHalo = new Sprite(this.haloTex);
    this.orbHalo.anchor.set(0.5);
    this.orbHalo.blendMode = 'add';
    this.orbCore = new Sprite(this.dotTex);
    this.orbCore.anchor.set(0.5);
    this.orbCore.blendMode = 'add';
    this.world.addChild(this.orbHalo, this.orbCore);

    for (let i = 0; i < 10; i++) this.tags.push(this.makeTag());

    this.app.ticker.add((tk) => this.frame(Math.min(tk.deltaMS, 100) / 1000));
  }

  // ------------------------------------------------------------ geometry

  /** The time axis a round opens with: 2x lands near the right edge. */
  private openingSpan(): number {
    return Math.max(2500, (Math.log(2) / this.game.k) * 1.2);
  }

  private get plot() {
    return { x0: PAD.l, y0: PAD.t, pw: Math.max(10, this.w - PAD.l - PAD.r), ph: Math.max(10, this.h - PAD.t - PAD.b) };
  }

  private px(tMs: number): number {
    const { x0, pw } = this.plot;
    return x0 + (tMs / this.xMax) * pw;
  }

  private py(m: number): number {
    const { y0, ph } = this.plot;
    return y0 + ph - ((m - 1) / (this.yMax - 1)) * ph;
  }

  // ------------------------------------------------------------ frame

  private frame(dt: number): void {
    const g = this.game;
    this.time += dt;
    const w = this.app.screen.width;
    const h = this.app.screen.height;
    if (w !== this.w || h !== this.h) {
      this.w = w;
      this.h = h;
      this.bg.clear().rect(0, 0, w, h).fill(this.bgGradient);
    }

    // Transitions.
    const v = g.view();
    if (v.round !== this.lastRound || v.phase !== this.lastPhase) {
      if (v.phase === 'ended' && this.lastPhase === 'running' && v.round === this.lastRound && !v.aborted) {
        this.explode();
      }
      if (v.phase === 'running' && (this.lastPhase !== 'running' || v.round !== this.lastRound)) {
        this.xMax = this.openingSpan();
        this.yMax = 2;
      }
      this.lastRound = v.round;
      this.lastPhase = v.phase;
    }

    const running = v.phase === 'running' && g.startedAt > 0;
    const ended = v.phase === 'ended' && !v.aborted && v.end > 0;
    const t = running ? g.elapsed() : ended ? Math.log(v.end / 100) / g.k : 0;
    const m = running ? Math.exp(g.k * t) : ended ? v.end / 100 : 1;

    // Ease the axes so the head sits about three quarters of the way across;
    // between rounds, back to the opening scale.
    if (!running && !ended) {
      const ease = 1 - Math.exp(-dt * 3);
      this.xMax += (this.openingSpan() - this.xMax) * ease;
      this.yMax += (2 - this.yMax) * ease;
    }
    if (running) {
      const ease = 1 - Math.exp(-dt * 4);
      const xT = Math.max(this.openingSpan(), t / 0.76);
      const yT = Math.max(2, 1 + (m - 1) / 0.7);
      this.xMax += (xT - this.xMax) * ease;
      this.yMax += (yT - this.yMax) * ease;
      this.xMax = Math.max(this.xMax, t / 0.93);
      this.yMax = Math.max(this.yMax, 1 + (m - 1) / 0.9);
    }

    this.drawBackdrop(dt, running, m, ended);
    this.drawGrid();
    this.drawCurve(running || ended, t, m, ended);
    this.drawRing(v.phase === 'betting' || v.phase === 'connecting');
    this.drawOrb(dt, running, v.phase === 'betting', m);
    this.drawTags(running || ended ? v.round : -1);
    this.stepParticles(dt);

    // Shake and flash.
    if (this.shake > 0) {
      this.shake = Math.max(0, this.shake - dt);
      const a = this.shake * 18;
      this.world.position.set((Math.random() - 0.5) * a, (Math.random() - 0.5) * a);
    } else {
      this.world.position.set(0, 0);
    }
    this.flash = Math.max(0, this.flash - dt * 2.5);
  }

  private drawBackdrop(dt: number, running: boolean, m: number, ended: boolean): void {
    const { w, h } = this;
    const speed = ended ? 0.15 : running ? 0.6 + Math.log(m) * 1.4 : 0.25;
    for (const st of this.stars) {
      const s = st.s;
      s.x -= speed * st.depth * 70 * dt;
      s.y += speed * st.depth * 32 * dt;
      if (s.x < -10) s.x += w + 20;
      if (s.y > h + 10) s.y -= h + 20;
      if (s.x > w + 10) s.x = Math.random() * w;
      if (s.y < -10) s.y = Math.random() * h;
      st.tw += dt * (1 + st.depth * 2);
      s.alpha = (0.12 + st.depth * 0.45) * (0.75 + 0.25 * Math.sin(st.tw));
    }
    const [a, b] = this.nebula;
    const tt = this.time * 0.05;
    a.position.set(w * (0.68 + 0.08 * Math.cos(tt)), h * (0.3 + 0.06 * Math.sin(tt * 1.3)));
    a.scale.set(Math.max(w, h) / 256 * 1.1);
    b.position.set(w * (0.22 + 0.06 * Math.sin(tt * 0.8)), h * (0.78 + 0.05 * Math.cos(tt)));
    b.scale.set(Math.max(w, h) / 256 * 0.9);
    a.alpha = 0.22 + this.flash * 0.3;
    a.tint = ended ? lerpColor(0x6d4aff, COL.red, 0.5) : 0x6d4aff;
  }

  private drawGrid(): void {
    const { x0, y0, pw, ph } = this.plot;
    const g = this.grid.clear();
    let li = 0;
    const label = (text: string, x: number, y: number, ax: number, ay: number) => {
      const t = this.labels[li++];
      if (!t) return;
      if (t.text !== text) t.text = text;
      t.anchor.set(ax, ay);
      t.position.set(Math.round(x), Math.round(y));
      t.visible = true;
    };

    // Multiplier lines.
    const yStep = niceStep((this.yMax - 1) / 4, NICE_Y);
    const decimals = yStep < 1 ? (yStep * 10) % 1 === 0 ? 1 : 2 : 0;
    for (let v = 1; v <= this.yMax + 1e-9; v += yStep) {
      const y = this.py(v);
      if (y < y0 - 1) break;
      g.moveTo(x0, y).lineTo(x0 + pw, y);
      label(v.toFixed(decimals) + 'x', x0 - 12, y, 1, 0.5);
    }
    // Seconds.
    const xStep = niceStep(this.xMax / 1000 / 5, NICE_X);
    for (let s = xStep; s * 1000 <= this.xMax; s += xStep) {
      const x = this.px(s * 1000);
      g.moveTo(x, y0).lineTo(x, y0 + ph);
      label(s >= 60 && s % 60 === 0 ? `${s / 60}m` : `${s}s`, x, y0 + ph + 12, 0.5, 0);
    }
    g.stroke({ width: 1, color: COL.grid, alpha: 0.07 });
    g.moveTo(x0, y0).lineTo(x0, y0 + ph).lineTo(x0 + pw, y0 + ph).stroke({ width: 1, color: COL.grid, alpha: 0.18 });
    for (; li < this.labels.length; li++) this.labels[li].visible = false;
  }

  private drawCurve(show: boolean, t: number, m: number, ended: boolean): void {
    const layers = [this.area, this.glowWide, this.glowMid, this.line];
    for (const l of layers) l.clear();
    if (!show || t <= 0) {
      this.head = { x: this.px(0), y: this.py(1) };
      return;
    }
    const k = this.game.k;
    const n = 96;
    const pts: number[] = [];
    for (let i = 0; i <= n; i++) {
      const ti = (t * i) / n;
      pts.push(this.px(ti), this.py(Math.exp(k * ti)));
    }
    const color = ended ? COL.red : tierColor(m);
    const base = this.py(1);
    const hx = pts[pts.length - 2];
    const hy = pts[pts.length - 1];
    this.head = { x: hx, y: hy };

    const path = (gr: Graphics) => {
      gr.moveTo(pts[0], pts[1]);
      for (let i = 2; i < pts.length; i += 2) gr.lineTo(pts[i], pts[i + 1]);
    };

    path(this.area);
    this.area.lineTo(hx, base).lineTo(pts[0], base).closePath().fill(this.areaGradient);
    this.area.tint = color;
    this.area.alpha = ended ? 0.45 : 1;

    path(this.glowWide);
    this.glowWide.stroke({ width: 16, color, alpha: ended ? 0.05 : 0.09, cap: 'round', join: 'round' });
    path(this.glowMid);
    this.glowMid.stroke({ width: 7, color, alpha: ended ? 0.12 : 0.22, cap: 'round', join: 'round' });
    path(this.line);
    this.line.stroke({ width: 3.2, color, alpha: ended ? 0.8 : 1, cap: 'round', join: 'round' });
    if (!ended) {
      path(this.line);
      this.line.stroke({ width: 1.1, color: 0xffffff, alpha: 0.55, cap: 'round', join: 'round' });
    }
  }

  private drawRing(betting: boolean): void {
    const g = this.ring.clear();
    if (!betting) return;
    const game = this.game;
    const cx = this.w / 2;
    const cy = this.h / 2;
    const r = RING_R;
    const total = Math.max(1, game.bettingEnds - game.bettingOpened);
    const left = Math.max(0, game.bettingEnds - game.now());
    const p = game.phase === 'connecting' ? 0 : Math.min(1, left / total);
    g.circle(cx, cy, r).stroke({ width: 5, color: 0xffffff, alpha: 0.06 });
    if (p > 0) {
      const a0 = -Math.PI / 2;
      const a1 = a0 + Math.PI * 2 * p;
      // moveTo first: an arc otherwise joins the previous pen position.
      const sx = cx + Math.cos(a0) * r;
      const sy = cy + Math.sin(a0) * r;
      g.moveTo(sx, sy).arc(cx, cy, r, a0, a1).stroke({ width: 5, color: COL.cyan, alpha: 0.9, cap: 'round' });
      g.moveTo(sx, sy).arc(cx, cy, r, a0, a1).stroke({ width: 14, color: COL.cyan, alpha: 0.08, cap: 'round' });
      g.circle(cx + Math.cos(a1) * r, cy + Math.sin(a1) * r, 5).fill({ color: 0xffffff, alpha: 0.95 });
    } else {
      // Waiting: a spinner instead of a countdown.
      const a0 = this.time * 4;
      g.moveTo(cx + Math.cos(a0) * r, cy + Math.sin(a0) * r).arc(cx, cy, r, a0, a0 + 1.2).stroke({ width: 5, color: COL.violet, alpha: 0.8, cap: 'round' });
    }
  }

  private drawOrb(dt: number, running: boolean, betting: boolean, m: number): void {
    const { x, y } = this.head;
    const visible = running || betting;
    this.orbHalo.visible = this.orbCore.visible = visible;
    if (!visible) return;
    const color = tierColor(m);
    const pulse = 1 + 0.08 * Math.sin(this.time * 7);
    this.orbHalo.position.set(x, y);
    this.orbCore.position.set(x, y);
    this.orbHalo.tint = color;
    this.orbHalo.scale.set((running ? 0.5 : 0.32) * pulse);
    this.orbHalo.alpha = running ? 0.9 : 0.5;
    this.orbCore.scale.set(running ? 0.42 : 0.3);
    this.orbCore.tint = 0xffffff;

    if (!running) return;
    // Shed a trail, faster as the curve steepens.
    const rate = 70 + Math.min(160, Math.log(m) * 60);
    this.emitCarry += rate * dt;
    const k = this.game.k;
    const slope = k * m * 100; // dm per 10ms, only for the direction
    const dx = -(this.plot.pw / this.xMax);
    const dy = (slope / 10) * (this.plot.ph / (this.yMax - 1));
    const len = Math.hypot(dx, dy) || 1;
    while (this.emitCarry >= 1) {
      this.emitCarry -= 1;
      const sp = 40 + Math.random() * 90;
      this.spawn({
        x: x + (Math.random() - 0.5) * 4,
        y: y + (Math.random() - 0.5) * 4,
        vx: (dx / len) * sp + (Math.random() - 0.5) * 40,
        vy: (dy / len) * sp + (Math.random() - 0.5) * 40,
        life: 0.45 + Math.random() * 0.6,
        size: 0.08 + Math.random() * 0.16,
        grow: -0.6,
        drag: 1.5,
        tint: Math.random() < 0.3 ? 0xffffff : color,
        alpha: 0.9,
      });
    }
  }

  private explode(): void {
    const { x, y } = this.head;
    this.shake = 0.45;
    this.flash = 1;
    for (let i = 0; i < 110; i++) {
      const a = Math.random() * Math.PI * 2;
      const sp = 60 + Math.random() * Math.random() * 520;
      this.spawn({
        x,
        y,
        vx: Math.cos(a) * sp,
        vy: Math.sin(a) * sp,
        life: 0.5 + Math.random() * 0.9,
        size: 0.06 + Math.random() * 0.22,
        grow: -0.3,
        drag: 2.2,
        tint: [COL.red, 0xff8a3d, 0xffd166, 0xffffff][Math.floor(Math.random() * 4)],
        alpha: 1,
      });
    }
    // A shock ring.
    this.spawn({ x, y, vx: 0, vy: 0, life: 0.6, size: 0.3, grow: 4.5, drag: 0, tint: COL.red, alpha: 0.8, halo: true });
  }

  private spawn(o: {
    x: number;
    y: number;
    vx: number;
    vy: number;
    life: number;
    size: number;
    grow: number;
    drag: number;
    tint: number;
    alpha: number;
    halo?: boolean;
  }): void {
    if (this.particles.length > 700) return;
    const s = this.spare.pop() ?? new Sprite(this.dotTex);
    s.texture = o.halo ? this.haloTex : this.dotTex;
    s.anchor.set(0.5);
    s.blendMode = 'add';
    s.position.set(o.x, o.y);
    s.tint = o.tint;
    s.scale.set(o.size);
    s.alpha = o.alpha;
    s.visible = true;
    this.fx.addChild(s);
    this.particles.push({ s, vx: o.vx, vy: o.vy, life: o.life, max: o.life, size: o.size, grow: o.grow, drag: o.drag, alpha: o.alpha });
  }

  private stepParticles(dt: number): void {
    const ps = this.particles;
    for (let i = ps.length - 1; i >= 0; i--) {
      const p = ps[i];
      p.life -= dt;
      if (p.life <= 0) {
        p.s.visible = false;
        this.fx.removeChild(p.s);
        this.spare.push(p.s);
        ps[i] = ps[ps.length - 1];
        ps.pop();
        continue;
      }
      const f = Math.exp(-p.drag * dt);
      p.vx *= f;
      p.vy *= f;
      p.s.x += p.vx * dt;
      p.s.y += p.vy * dt;
      const life = p.life / p.max;
      p.s.alpha = p.alpha * life;
      p.s.scale.set(Math.max(0.01, p.size * (1 + p.grow * (1 - life))));
    }
  }

  // ------------------------------------------------------------ cash-out tags

  private makeTag(): TagView {
    const root = new Container();
    const bg = new Graphics();
    const dot = new Graphics();
    const text = new Text({ text: '', style: { fontFamily: FONT, fontSize: 11, fontWeight: '600', fill: 0xffffff } });
    text.anchor.set(0, 0.5);
    root.addChild(dot, bg, text);
    root.visible = false;
    this.tagLayer.addChild(root);
    return { root, bg, text, dot, key: '' };
  }

  private drawTags(round: number): void {
    const g = this.game;
    // Only your own cash-out is tagged on the curve; how many are still in
    // is in the stage's corner (ui.ts).
    const items: { key: string; label: string; x100: number; mine: boolean; at: number }[] = [];
    for (const t of g.tags) {
      if (t.round === round && t.mine) items.push({ key: 'mine', label: `You  ${mult(t.x100)}`, x100: t.x100, mine: true, at: t.at });
    }
    // Stack tags that land close together so they do not overlap.
    const placed: { x: number; y: number }[] = [];
    for (let i = 0; i < this.tags.length; i++) {
      const v = this.tags[i];
      const tag = items[i];
      if (!tag) {
        v.root.visible = false;
        continue;
      }
      const key = `${tag.key}|${tag.label}`;
      if (v.key !== key) {
        v.key = key;
        v.text.text = tag.label;
        const tw = v.text.width;
        const color = tag.mine ? COL.mine : 0xffffff;
        v.bg
          .clear()
          .roundRect(-8, -11, tw + 16, 22, 11)
          .fill({ color: tag.mine ? 0x0d3b2c : 0x1a1f3d, alpha: 0.92 })
          .stroke({ width: 1, color, alpha: tag.mine ? 0.9 : 0.25 });
        v.text.style.fill = color;
        v.dot.clear().circle(0, 0, 4).fill({ color }).circle(0, 0, 8).fill({ color, alpha: 0.2 });
      }
      const tMs = Math.log(tag.x100 / 100) / g.k;
      const px = this.px(tMs);
      const py = this.py(tag.x100 / 100);
      let lx = px - v.text.width - 26;
      let ly = Math.max(PAD.t - 18, py - 22);
      // Collisions push a tag down along the curve, never off the top.
      for (const p of placed) if (Math.abs(p.x - lx) < 140 && Math.abs(p.y - ly) < 24) ly = p.y + 26;
      placed.push({ x: lx, y: ly });
      lx = Math.max(PAD.l + 6, lx);
      v.root.visible = true;
      v.root.position.set(0, 0);
      v.dot.position.set(px, py);
      v.bg.position.set(lx, ly);
      v.text.position.set(lx, ly);
      v.dot.visible = tag.mine; // the comet marks the head already
    }
  }
}
