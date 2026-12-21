// Provably fair checks, done in the browser with WebCrypto:
//
//   1. SHA-256(seed) equals the hash published when the round opened, which
//      is also the previous round's seed: the chain links.
//   2. The crash point, from 52 bits h: floor((10000 − edge) · 2^52 /
//      (100 · (2^52 − h))), at least 1.00x. Where h comes from depends on
//      the round's scheme (internal/fair):
//        salted        the top 52 bits of HMAC-SHA256(key = seed, msg = salt)
//        client_seeds  the first 13 hex digits of SHA-512 of the seed (hex)
//                      and the first three bettors' client seeds, joined as
//                      text: Spribe's scheme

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
  return crashFromUniform(top >> 12n, edgeBP);
}

/** The crash point for h, uniform in [0, 2^52): internal/fair.CrashFromUniform. */
export function crashFromUniform(h: bigint, edgeBP: number): number {
  const span = 1n << 52n;
  const q = (BigInt(10000 - edgeBP) * span) / (100n * (span - h));
  return Number(q < 100n ? 100n : q);
}

/** SHA-512 of the server seed and the client seeds, joined as text, in hex. */
export async function combinedHash(server: string, clients: string[]): Promise<string> {
  return bytesToHex(await crypto.subtle.digest('SHA-512', enc.encode(server + clients.join(''))));
}

/** A client-seeded round's crash point from its combined hash's first 13 hex digits. */
export function crashFromHash(hash: string, edgeBP: number): number {
  return crashFromUniform(BigInt('0x' + hash.slice(0, 13)), edgeBP);
}

/**
 * This browser's client seed: 20 hex digits it made itself and keeps, sent
 * with every bet. Making a new one is up to the player.
 */
export function clientSeed(renew = false): string {
  let s = localStorage.getItem('ascent.clientSeed');
  if (renew || !s || !/^[0-9A-Za-z]{1,64}$/.test(s)) {
    s = bytesToHex(crypto.getRandomValues(new Uint8Array(10)).buffer);
    localStorage.setItem('ascent.clientSeed', s);
  }
  return s;
}
