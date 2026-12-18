// Deterministic avatars: two hues and a pattern derived from the name, with
// the player's initials. Rendered once per name to a data URL and cached.

const cache = new Map<string, string>();

function hash(s: string): number {
  let h = 2166136261;
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 16777619);
  }
  return h >>> 0;
}

/** Up to two letters: "lucky_falcon" → "LF", "neonOtter42" → "NO". */
export function initials(name: string): string {
  const parts = name
    .replace(/([a-z])([A-Z])/g, '$1 $2')
    .split(/[\s_\-0-9]+/)
    .filter(Boolean);
  const letters = parts.length >= 2 ? parts[0][0] + parts[1][0] : (parts[0] ?? name).slice(0, 2);
  return letters.toUpperCase();
}

export function avatarURL(name: string): string {
  const hit = cache.get(name);
  if (hit) return hit;
  const h = hash(name);
  const hue1 = h % 360;
  const hue2 = (hue1 + 40 + ((h >> 9) % 140)) % 360;
  const angle = (h >> 17) % 360;
  const shape = (h >> 25) % 3;
  const deco =
    shape === 0
      ? `<circle cx="${20 + ((h >> 3) % 24)}" cy="${18 + ((h >> 6) % 20)}" r="16" fill="#fff" fill-opacity=".14"/>`
      : shape === 1
        ? `<path d="M0 ${40 + ((h >> 4) % 16)} L64 ${22 + ((h >> 8) % 18)} L64 64 L0 64Z" fill="#000" fill-opacity=".18"/>`
        : `<rect x="${(h >> 5) % 30}" y="-10" width="18" height="90" transform="rotate(30 32 32)" fill="#fff" fill-opacity=".12"/>`;
  const svg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64">
<defs><linearGradient id="g" gradientTransform="rotate(${angle} .5 .5)">
<stop offset="0" stop-color="hsl(${hue1} 78% 58%)"/><stop offset="1" stop-color="hsl(${hue2} 72% 42%)"/>
</linearGradient><clipPath id="c"><circle cx="32" cy="32" r="32"/></clipPath></defs>
<g clip-path="url(#c)"><rect width="64" height="64" fill="url(#g)"/>${deco}</g>
<text x="32" y="33" dy=".35em" text-anchor="middle" font-family="Inter Variable, Inter, system-ui, sans-serif" font-size="24" font-weight="700" fill="#fff" fill-opacity=".95">${initials(name)}</text>
</svg>`;
  const url = 'data:image/svg+xml;charset=utf-8,' + encodeURIComponent(svg);
  cache.set(name, url);
  return url;
}
