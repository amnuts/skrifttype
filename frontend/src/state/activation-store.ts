import { dataSource } from '../data';
import type { ActivationDiff } from '../data/types';
import { PendingOverlay } from './pending-overlay';
import { throttle } from './throttle';

type Listener = () => void;

/** A local change refresh results must not undo while the backend catches up. */
type Change =
  | { kind: 'font'; id: number; on: boolean }
  | { kind: 'collection'; cid: number; on: boolean; fontIds: number[] };

/** Bulk progress repaints and active-set refreshes per second, at most. */
const BULK_PAINT_MS = 100;
const BULK_REFRESH_MS = 250;

const failedIds = (d: ActivationDiff) => new Set((d.failed ?? []).map((f) => f.fontId));

export class ActivationStore {
  private sources: Record<number, string[]> = {};
  private overlay = new PendingOverlay<string, Change>();
  private listeners = new Set<Listener>();

  subscribe(fn: Listener) { this.listeners.add(fn); return () => this.listeners.delete(fn); }
  private emit() { this.listeners.forEach((l) => l()); }

  /** Progress of a running bulk on/off, or null. */
  bulk: { done: number; total: number } | null = null;

  /**
   * Reloads the active set. Only the newest response is applied, and toggles
   * still in flight (or finished after the request began) are kept.
   */
  async refresh() {
    const ticket = this.overlay.begin();
    const { sources } = await dataSource.getActiveSet();
    if (!this.overlay.accept(ticket, (_k, c) => this.applyChange(sources, c))) return;
    this.sources = sources;
    this.emit();
  }

  isActive(id: number) { return (this.sources[id]?.length ?? 0) > 0; }
  get activeCount() { return Object.values(this.sources).filter((s) => s.length > 0).length; }

  private applyChange(sources: Record<number, string[]>, c: Change) {
    if (c.kind === 'font') {
      if (!c.on) delete sources[c.id];
      else if (!sources[c.id]?.length) sources[c.id] = ['manual'];
      return;
    }
    const key = `collection:${c.cid}`;
    for (const id of c.fontIds) {
      const cur = sources[id] ?? [];
      if (c.on) { if (!cur.includes(key)) sources[id] = [...cur, key]; }
      else {
        const next = cur.filter((k) => k !== key);
        if (next.length) sources[id] = next; else delete sources[id];
      }
    }
  }

  /** Copies the given fonts' sources, to roll them back later. */
  private snapshot(ids: number[]) {
    return new Map(ids.map((id) => [id, this.sources[id]] as const));
  }
  private restore(snap: Map<number, string[] | undefined>) {
    for (const [id, s] of snap) { if (s?.length) this.sources[id] = s; else delete this.sources[id]; }
  }

  /**
   * Switches a font on or off at once, then applies the backend's answer.
   * Turning a font off drops every source holding it, including an active
   * collection; switching the collection off and on again brings it back.
   * A second toggle of the same font while the first is in flight is ignored.
   */
  async toggleManual(id: number) {
    const key = `font:${id}`;
    if (this.overlay.inFlight(key)) return;
    const on = !this.isActive(id);
    const snap = this.snapshot([id]);
    const change: Change = { kind: 'font', id, on };
    this.overlay.set(key, change);
    this.applyChange(this.sources, change);
    this.emit();
    try {
      const diff = on ? await dataSource.activateManual(id) : await dataSource.deactivate(id);
      this.overlay.settle(key);
      if (on && failedIds(diff).has(id)) {
        // Some or all of the family was refused (a web font or missing
        // face, or a file Windows would not load). The backend's active
        // set says what is really on, so take it rather than guessing.
        await this.refresh();
      }
    } catch (err) {
      this.overlay.drop(key);
      this.restore(snap);
      this.emit();
      console.warn('skrifttype: could not toggle font', id, err);
    }
  }

  /** Switches every activatable library font on or off. */
  async setAllActive(active: boolean) {
    // The backend applies the change as one operation and reports progress,
    // so the list follows along instead of jumping at the end. Repaints and
    // refreshes are throttled so a chatty progress stream can't swamp the UI.
    const paint = throttle(() => this.emit(), BULK_PAINT_MS);
    const reload = throttle(() => this.refresh().catch(() => {}), BULK_REFRESH_MS);
    const off = dataSource.onActivationProgress((p) => {
      this.bulk = p;
      paint();
      reload();
    });
    this.bulk = { done: 0, total: 0 };
    this.emit();
    try {
      if (active) await dataSource.activateAllAvailable(); else await dataSource.deactivateAll();
    } finally {
      off();
      paint.cancel();
      reload.cancel();
      this.bulk = null;
      this.emit();
      await this.refresh();
    }
  }

  /**
   * Switches a collection on or off at once: its fonts gain or lose the
   * collection's source straight away, and are rolled back if the backend
   * call fails (the error is rethrown). The caller refreshes afterwards.
   * Ignored while the same collection is still in flight.
   */
  async setCollectionActive(cid: number, active: boolean, fontIds: number[] = []) {
    const key = `collection:${cid}`;
    if (this.overlay.inFlight(key)) return;
    const snap = this.snapshot(fontIds);
    const change: Change = { kind: 'collection', cid, on: active, fontIds };
    this.overlay.set(key, change);
    this.applyChange(this.sources, change);
    this.emit();
    try {
      const diff = active ? await dataSource.activateCollection(cid) : await dataSource.deactivateCollection(cid);
      const failed = active ? failedIds(diff) : new Set<number>();
      if (failed.size) {
        // Fonts the backend refused don't keep the collection's source.
        this.applyChange(this.sources, { kind: 'collection', cid, on: false, fontIds: [...failed] });
        this.overlay.settle(key, { ...change, fontIds: fontIds.filter((id) => !failed.has(id)) });
        this.emit();
      } else {
        this.overlay.settle(key);
      }
    } catch (err) {
      this.overlay.drop(key);
      this.restore(snap);
      this.emit();
      throw err;
    }
  }
}
