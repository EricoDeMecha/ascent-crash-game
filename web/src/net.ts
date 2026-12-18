import type { ClientBet, ClientMsg, ErrorBody, ServerMsg } from './types';

export interface Result {
  ok: boolean;
  bet?: ClientBet;
  error?: ErrorBody;
}

interface Pending {
  resolve: (r: Result) => void;
  timer: number;
}

interface ClockSample {
  rtt: number;
  offset: number;
}

/**
 * Connection is the WebSocket to the gateway. It reconnects with backoff,
 * keeps the clock offset from the lowest-latency "time" samples, and turns
 * requests into promises of their "result".
 */
export class Connection {
  onMessage: (m: ServerMsg) => void = () => {};
  onStatus: (connected: boolean) => void = () => {};
  onClock: (offset: number) => void = () => {};

  private ws: WebSocket | null = null;
  private user: string;
  private backoff = 500;
  private pending = new Map<string, Pending>();
  private samples: ClockSample[] = [];
  private clockTimer = 0;
  private closed = false;

  constructor(user: string) {
    this.user = user;
  }

  connect(): void {
    this.closed = false;
    const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
    const ws = new WebSocket(`${proto}//${location.host}/ws?user=${encodeURIComponent(this.user)}`);
    this.ws = ws;
    ws.onopen = () => {
      this.backoff = 500;
      this.onStatus(true);
      this.samples = [];
      // A burst of samples to settle the clock, then one every 15s.
      for (let i = 0; i < 5; i++) setTimeout(() => this.sendTime(), i * 250);
      clearInterval(this.clockTimer);
      this.clockTimer = window.setInterval(() => this.sendTime(), 15_000);
    };
    ws.onmessage = (ev) => {
      let m: ServerMsg;
      try {
        m = JSON.parse(ev.data as string);
      } catch {
        return;
      }
      if (m.type === 'time') return this.clockSample(m.client, m.server);
      if (m.type === 'result') {
        const p = this.pending.get(m.id);
        if (p) {
          clearTimeout(p.timer);
          this.pending.delete(m.id);
          p.resolve({ ok: m.ok, bet: m.bet, error: m.error });
        }
      }
      this.onMessage(m);
    };
    ws.onclose = () => {
      if (this.ws !== ws) return;
      this.ws = null;
      clearInterval(this.clockTimer);
      this.onStatus(false);
      for (const [id, p] of this.pending) {
        clearTimeout(p.timer);
        p.resolve({ ok: false, error: { code: 'timeout', message: 'connection lost' } });
        this.pending.delete(id);
      }
      if (this.closed) return;
      setTimeout(() => this.connect(), this.backoff * (0.75 + Math.random() * 0.5));
      this.backoff = Math.min(this.backoff * 2, 8000);
    };
  }

  close(): void {
    this.closed = true;
    this.ws?.close();
  }

  get open(): boolean {
    return this.ws?.readyState === WebSocket.OPEN;
  }

  /** Sends a request and resolves with its result (or a timeout). */
  request(msg: ClientMsg & { id: string }, timeoutMs = 6000): Promise<Result> {
    return new Promise((resolve) => {
      if (!this.open) {
        resolve({ ok: false, error: { code: 'unavailable', message: 'not connected' } });
        return;
      }
      const timer = window.setTimeout(() => {
        this.pending.delete(msg.id);
        resolve({ ok: false, error: { code: 'timeout', message: 'no answer from the server' } });
      }, timeoutMs);
      this.pending.set(msg.id, { resolve, timer });
      this.ws!.send(JSON.stringify(msg));
    });
  }

  private sendTime(): void {
    if (this.open) this.ws!.send(JSON.stringify({ type: 'time', t: Date.now() } satisfies ClientMsg));
  }

  private clockSample(sent: number, server: number): void {
    const now = Date.now();
    const rtt = now - sent;
    if (rtt < 0 || rtt > 10_000) return;
    this.samples.push({ rtt, offset: server - (sent + rtt / 2) });
    if (this.samples.length > 12) this.samples.shift();
    // The fastest round trips have the least asymmetric delay in them.
    const best = [...this.samples].sort((a, b) => a.rtt - b.rtt).slice(0, 3);
    const offset = best.reduce((s, x) => s + x.offset, 0) / best.length;
    // Date.now() and performance.timeOrigin + now() can drift apart; the
    // game reads the latter, so fold the difference in.
    const perfSkew = Date.now() - (performance.timeOrigin + performance.now());
    this.onClock(offset + perfSkew);
  }
}
