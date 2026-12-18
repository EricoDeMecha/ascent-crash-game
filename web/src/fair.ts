// Provably fair checks, done in the browser with WebCrypto:
//
//   1. SHA-256(seed) equals the hash published when the round opened, which
//      is also the previous round's seed: the chain links.
//   2. The crash point is HMAC-SHA256(key = seed, msg = salt): its top 52
//      bits h give floor((10000 − edge) · 2^52 / (100 · (2^52 − h))),
//      at least 1.00x. This is internal/fair.CrashPoint, line for line.

const enc = new TextEncoder();

export function hexToBytes(hex: string): Uint8Array<ArrayBuffer> {
  const out = new Uint8Array(new ArrayBuffer(hex.length / 2));
  for (let i = 0; i < out.length; i++) out[i] = parseInt(hex.substr(i * 2, 2), 16);
  return out;
}

export function bytesToHex(b: ArrayBuffer): string {
  return [...new Uint8Array(b)].map((x) => x.toString(16).padStart(2, '0')).join('');
}

export async function sha256Hex(seedHex: string): Promise<string> {
  return bytesToHex(await crypto.subtle.digest('SHA-256', hexToBytes(seedHex)));
}

export async function crashPoint(seedHex: string, salt: string, edgeBP: number): Promise<number> {
  const key = await crypto.subtle.importKey('raw', hexToBytes(seedHex), { name: 'HMAC', hash: 'SHA-256' }, false, ['sign']);
  const sum = new Uint8Array(await crypto.subtle.sign('HMAC', key, enc.encode(salt)));
  let top = 0n;
  for (let i = 0; i < 8; i++) top = (top << 8n) | BigInt(sum[i]);
  const span = 1n << 52n;
  const h = top >> 12n;
  const q = (BigInt(10000 - edgeBP) * span) / (100n * (span - h));
  return Number(q < 100n ? 100n : q);
}
