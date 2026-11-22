import { dataSource } from '../data';
import type { FontRecord, FilterClass, FontQuery } from '../data/types';

type Listener = () => void;
export type Scope = 'all' | 'system' | 'active' | number;

/** How long typing in the search box pauses before the list reloads. */
export const SEARCH_DEBOUNCE_MS = 120;

export class LibraryStore {
  fonts: FontRecord[] = [];
  /** Family counts for the System and Available scopes (unfiltered). */
  scopeCounts = { system: 0, available: 0, activatable: 0 };
  loading = false;
  /** True once a load has completed, so an empty list really means "no fonts". */
  loaded = false;
  /** True when the latest load failed. */
  failed = false;
  search = '';
  classifications: FilterClass[] = [];
  scope: Scope = 'all';
  selectedIds: number[] = [];     // first entry = primary selection
  private listeners = new Set<Listener>();
  private seq = 0;
  private searchTimer: ReturnType<typeof setTimeout> | undefined;

  subscribe(fn: Listener) { this.listeners.add(fn); return () => this.listeners.delete(fn); }
  private emit() { this.listeners.forEach((l) => l()); }

  private query(): FontQuery { return { search: this.search, classifications: this.classifications, scope: this.scope, sort: 'family' }; }

  /** Reloads the list now. Only the newest request's response is applied. */
  async refresh() {
    this.cancelSearch();
    const seq = ++this.seq;
    this.loading = true; this.emit();
    try {
      const [fonts, counts] = await Promise.all([dataSource.listFonts(this.query()), dataSource.scopeCounts()]);
      if (seq !== this.seq) return;
      this.fonts = fonts;
      this.scopeCounts = counts;
      // Drop selections no longer in view.
      const ids = new Set(this.fonts.map((f) => f.id));
      this.selectedIds = this.selectedIds.filter((id) => ids.has(id));
      this.loaded = true;
      this.failed = false;
    } catch (err) {
      if (seq === this.seq) this.failed = true;
      throw err;
    } finally {
      if (seq === this.seq) { this.loading = false; this.emit(); }
    }
  }

  private cancelSearch() {
    if (this.searchTimer !== undefined) clearTimeout(this.searchTimer);
    this.searchTimer = undefined;
  }
  private reload() { this.refresh().catch((err) => console.warn('skrifttype: could not load fonts', err)); }

  /** Updates the search; the list reloads once typing pauses. */
  setSearch(s: string) {
    this.search = s;
    this.cancelSearch();
    this.searchTimer = setTimeout(() => { this.searchTimer = undefined; this.reload(); }, SEARCH_DEBOUNCE_MS);
  }
  setScope(s: Scope) { this.scope = s; this.reload(); }
  toggleClass(c: FilterClass) {
    this.classifications = this.classifications.includes(c)
      ? this.classifications.filter((x) => x !== c) : [...this.classifications, c];
    this.reload();
  }

  get primary(): FontRecord | undefined { return this.fonts.find((f) => f.id === this.selectedIds[0]); }
  selectSingle(id: number) { this.selectedIds = [id]; this.emit(); }
  toggleMulti(id: number) {
    this.selectedIds = this.selectedIds.includes(id)
      ? this.selectedIds.filter((x) => x !== id) : [...this.selectedIds, id].slice(-4);
    this.emit();
  }
}
