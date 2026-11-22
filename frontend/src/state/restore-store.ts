import { dataSource } from '../data';
import type { RestoreStatus } from '../data/types';
import { throttle } from './throttle';

type Listener = () => void;

/** Repaints per second, at most, while the restore reports progress. */
const PAINT_MS = 100;

/**
 * Progress of the background restore of active fonts after startup. Kept
 * apart from ActivationStore so its progress ticks only repaint the status
 * bar, not every view of the active set. The active set itself already shows
 * the restored fonts as on: it reflects intent, not what has loaded yet.
 */
export class RestoreStore {
  /** Font files restored so far while the restore runs, else null. */
  progress: { done: number; total: number } | null = null;
  private listeners = new Set<Listener>();
  private paint = throttle(() => this.emit(), PAINT_MS);

  subscribe(fn: Listener) { this.listeners.add(fn); return () => this.listeners.delete(fn); }
  private emit() { this.listeners.forEach((l) => l()); }

  /**
   * Follows the restore: subscribes to its events, then asks for its current
   * state, since events sent before the webview subscribed are lost. Once an
   * event has arrived the (possibly older) polled state is ignored.
   * `onFinish` runs when a restore seen running ends. Returns an unsubscribe.
   */
  watch(onFinish?: () => void): () => void {
    let heard = false;
    let live = true;
    const off = dataSource.onActivationRestore((s) => { heard = true; this.set(s, onFinish); });
    dataSource.restoreStatus().then(
      (s) => { if (live && !heard) this.set(s, onFinish); },
      (err) => console.warn('skrifttype: could not read restore status', err),
    );
    return () => { live = false; off(); this.paint.cancel(); };
  }

  private set(s: RestoreStatus, onFinish?: () => void) {
    const was = this.progress !== null;
    if (s.running) {
      this.progress = { done: s.done, total: s.total };
      this.paint(); // the first tick shows at once, later ones are throttled
      return;
    }
    this.paint.cancel();
    this.progress = null;
    this.emit();
    if (was) onFinish?.();
  }
}
