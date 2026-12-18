/**
 * A tab keeps running the code it loaded, even after the server restarts with a
 * new build: the socket just reconnects. After a reconnect, compare the page's
 * entry script with the one the server serves now, and reload when it changed,
 * so a fix never waits on someone remembering to refresh.
 */
export async function reloadIfNewBuild(): Promise<void> {
  const mine = document.querySelector<HTMLScriptElement>('script[type="module"][src]');
  if (!mine) return;
  try {
    const r = await fetch(location.pathname + location.search, { cache: 'no-store' });
    if (!r.ok) return;
    const doc = new DOMParser().parseFromString(await r.text(), 'text/html');
    const src = doc.querySelector('script[type="module"][src]')?.getAttribute('src');
    if (src && new URL(src, location.href).pathname !== new URL(mine.src).pathname) location.reload();
  } catch {
    /* offline again: the next reconnect checks */
  }
}
