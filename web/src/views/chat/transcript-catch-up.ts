// Give the normal echo time to arrive, then space the newest-page reads out over a slow turn.
const DELAYS = [2000, 4000, 8000, 16_000, 30_000, 45_000];
const WINDOW_MS = 120_000;

export function catchUpNewest(
  owner: AbortSignal,
  started: number,
  resolved: () => boolean,
  paused: () => boolean,
  read: (signal: AbortSignal) => Promise<void> | undefined,
): void {
  const expires = started + WINDOW_MS;
  const left = expires - Date.now();
  if (owner.aborted || left <= 0 || resolved()) return;
  // Each target keeps its deadline. The transcript's gate serializes reads for overlapping targets.
  const controller = new AbortController();
  let attempt = 0;
  let timer: number;
  const clearWake = () => {
    document.removeEventListener("visibilitychange", wake);
    window.removeEventListener("online", wake);
  };
  const stop = () => {
    clearTimeout(timer);
    clearTimeout(deadline);
    clearWake();
    owner.removeEventListener("abort", stop);
    controller.abort();
  };
  const wake = () => {
    if (paused()) return;
    clearWake();
    void ask();
  };
  const ask = async () => {
    if (controller.signal.aborted) return;
    if (resolved() || Date.now() >= expires) { stop(); return; }
    if (paused()) {
      document.addEventListener("visibilitychange", wake);
      window.addEventListener("online", wake);
      return;
    }
    // An occupied gate skips this attempt. A failed read leaves the transcript in place.
    await read(controller.signal)?.catch(() => {});
    if (controller.signal.aborted) return;
    const delay = DELAYS[++attempt];
    if (delay === undefined || resolved()) { stop(); return; }
    timer = window.setTimeout(ask, delay);
  };
  const deadline = window.setTimeout(stop, left);
  timer = window.setTimeout(ask, Math.max(0, started + DELAYS[0] - Date.now()));
  owner.addEventListener("abort", stop, { once: true });
}
