/**
 * Orders refresh responses and keeps local changes from being undone by them.
 *
 * Each refresh takes a ticket with begin() before it calls the backend and
 * hands its response to accept(). A response older than one already applied
 * is rejected. Every accepted response gets the local changes laid over it:
 * changes still in flight, and finished ones until a refresh that began after
 * they finished lands (until then the response may predate them).
 */
export class PendingOverlay<K, V> {
  private entries = new Map<K, { value: V; until: number | null }>();
  private started = 0;
  private applied = 0;

  /** True while the change for `key` is still in flight. */
  inFlight(key: K) { return this.entries.get(key)?.until === null; }

  /** Records an in-flight change, moving it to the end of the apply order. */
  set(key: K, value: V) {
    this.entries.delete(key);
    this.entries.set(key, { value, until: null });
  }

  /** Marks the change finished, optionally with the value it actually ended at. */
  settle(key: K, value?: V) {
    const e = this.entries.get(key);
    if (!e) return;
    if (value !== undefined) e.value = value;
    e.until = this.started;
  }

  /** Forgets a change (it failed and was rolled back). */
  drop(key: K) { this.entries.delete(key); }

  /** Call before a refresh asks the backend; returns its ticket. */
  begin() { return ++this.started; }

  /**
   * Returns false when the response is stale and must be ignored. Otherwise
   * calls `apply` for every local change that still has to be laid over it.
   */
  accept(ticket: number, apply: (key: K, value: V) => void): boolean {
    if (ticket <= this.applied) return false;
    this.applied = ticket;
    for (const [k, e] of this.entries) {
      if (e.until !== null && ticket > e.until) { this.entries.delete(k); continue; }
      apply(k, e.value);
    }
    return true;
  }
}
