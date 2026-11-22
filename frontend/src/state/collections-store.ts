import { dataSource } from '../data';
import type { Collection, NewCollection } from '../data/types';
import { PendingOverlay } from './pending-overlay';

type Listener = () => void;

export class CollectionsStore {
  collections: Collection[] = [];
  /** On/off flips not yet confirmed by a refresh, laid over refresh results. */
  private overlay = new PendingOverlay<number, boolean>();
  private listeners = new Set<Listener>();
  subscribe(fn: Listener) { this.listeners.add(fn); return () => this.listeners.delete(fn); }
  private emit() { this.listeners.forEach((l) => l()); }

  async refresh() {
    const ticket = this.overlay.begin();
    const list = await dataSource.listCollections();
    const active = new Map<number, boolean>();
    if (!this.overlay.accept(ticket, (cid, on) => active.set(cid, on))) return;
    this.collections = active.size ? list.map((c) => (active.has(c.id) ? { ...c, active: active.get(c.id)! } : c)) : list;
    this.emit();
  }

  private setFlag(cid: number, on: boolean) {
    this.collections = this.collections.map((c) => (c.id === cid ? { ...c, active: on } : c));
  }

  /**
   * Flips a collection's on/off at once and runs `apply` (the backend call),
   * rolling the flip back and rethrowing if it fails. A flip of a collection
   * still in flight is ignored.
   */
  async setActive(cid: number, on: boolean, apply: () => Promise<unknown>) {
    if (this.overlay.inFlight(cid)) return;
    const was = this.collections.find((c) => c.id === cid)?.active ?? !on;
    this.overlay.set(cid, on);
    this.setFlag(cid, on);
    this.emit();
    try {
      await apply();
      this.overlay.settle(cid);
    } catch (err) {
      this.overlay.drop(cid);
      this.setFlag(cid, was);
      this.emit();
      throw err;
    }
  }

  async create(input: NewCollection) { await dataSource.createCollection(input); await this.refresh(); }
  async addFonts(cid: number, ids: number[]) { await dataSource.addToCollection(cid, ids); await this.refresh(); }
  async removeFonts(cid: number, ids: number[]) { await dataSource.removeFromCollection(cid, ids); await this.refresh(); }
  async rename(cid: number, name: string) { await dataSource.renameCollection(cid, name); await this.refresh(); }
  async update(c: Collection, patch: { name: string; color: string }) {
    const writes: Promise<void>[] = [];
    if (patch.name !== c.name) writes.push(dataSource.renameCollection(c.id, patch.name));
    if (patch.color !== c.color) writes.push(dataSource.setCollectionColor(c.id, patch.color));
    await Promise.all(writes);
    await this.refresh();
  }
  async remove(cid: number) { await dataSource.deleteCollection(cid); await this.refresh(); }
}
