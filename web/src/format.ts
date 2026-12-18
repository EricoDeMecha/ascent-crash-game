const dollars = new Intl.NumberFormat('en-US', { minimumFractionDigits: 2, maximumFractionDigits: 2 });
const compact = new Intl.NumberFormat('en-US', { notation: 'compact', maximumFractionDigits: 1 });

/** 123456 cents → "1,234.56" */
export const money = (cents: number): string => dollars.format(cents / 100);

/** 123456 cents → "$1,234.56" */
export const usd = (cents: number): string => (cents < 0 ? '-$' : '$') + money(Math.abs(cents));

/** 123456789 cents → "$1.2M"; small values stay exact. */
export const usdShort = (cents: number): string =>
  Math.abs(cents) < 1_000_000 ? usd(cents) : '$' + compact.format(cents / 100);

/** Hundredths → "2.34x". */
export const mult = (x100: number): string => {
  const x = Math.floor(x100) / 100;
  if (x >= 10_000) return compact.format(x) + 'x';
  if (x >= 1_000) return Math.floor(x).toLocaleString('en-US') + 'x';
  return x.toFixed(2) + 'x';
};

/** Colour tier of a multiplier, for pills and the curve. */
export type Tier = 'low' | 'mid' | 'high' | 'epic';
export const tier = (x100: number): Tier =>
  x100 < 200 ? 'low' : x100 < 1000 ? 'mid' : x100 < 10_000 ? 'high' : 'epic';

/** Parses a dollar amount typed by a player into cents, or NaN. */
export function parseDollars(s: string): number {
  const t = s.replace(/[$,\s]/g, '');
  if (!/^\d*(\.\d{0,2})?$/.test(t) || t === '' || t === '.') return NaN;
  const [w, f = ''] = t.split('.');
  return Number(w || '0') * 100 + Number((f + '00').slice(0, 2));
}

/** Parses "2", "2.5" or "2.50x" into hundredths, or NaN. */
export function parseMult(s: string): number {
  const t = s.replace(/[x×\s]/gi, '');
  if (!/^\d+(\.\d{0,2})?$/.test(t)) return NaN;
  const [w, f = ''] = t.split('.');
  return Number(w) * 100 + Number((f + '00').slice(0, 2));
}
