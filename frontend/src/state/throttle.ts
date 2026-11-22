export interface Throttled {
  (): void;
  /** Drops any scheduled run; one already running is left to finish. */
  cancel(): void;
}

/**
 * Runs `run` at most once per `intervalMs`, with at most one run in flight.
 * Calls made while a run is pending or in flight collapse into one trailing
 * run, so the last call is always followed by a run. `run` may be async.
 */
export function throttle(run: () => unknown, intervalMs: number): Throttled {
  let inFlight = false;
  let trailing = false;
  let last = -Infinity;
  let timer: ReturnType<typeof setTimeout> | undefined;

  const fire = () => {
    timer = undefined;
    trailing = false;
    inFlight = true;
    last = Date.now();
    let result: unknown;
    try { result = run(); } catch { /* reported by run itself */ }
    void Promise.resolve(result).catch(() => {}).finally(() => {
      inFlight = false;
      if (trailing) call();
    });
  };

  const call = (() => {
    if (inFlight || timer !== undefined) { trailing = true; return; }
    const wait = last + intervalMs - Date.now();
    if (wait <= 0) fire(); else timer = setTimeout(fire, wait);
  }) as Throttled;

  call.cancel = () => {
    if (timer !== undefined) clearTimeout(timer);
    timer = undefined;
    trailing = false;
  };
  return call;
}
