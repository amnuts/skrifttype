import { describe, it, expect, vi, afterEach } from 'vitest';
import { LibraryStore, SEARCH_DEBOUNCE_MS } from './library-store';
import { dataSource } from '../data';
import type { FontRecord } from '../data/types';

function deferred<T>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((res) => { resolve = res; });
  return { promise, resolve };
}
const font = (id: number, family: string) => ({ id, family }) as FontRecord;
const counts = { system: 0, available: 0, activatable: 0 };

afterEach(() => { vi.restoreAllMocks(); vi.useRealTimers(); });

describe('LibraryStore', () => {
  it('loads fonts and supports multi-select capped at 4', async () => {
    const s = new LibraryStore();
    await s.refresh();
    expect(s.fonts.length).toBeGreaterThan(0);
    const ids = s.fonts.slice(0, 6).map((f) => f.id);
    ids.forEach((id) => s.toggleMulti(id));
    expect(s.selectedIds.length).toBe(4);
  });
  it('filters by search', async () => {
    const s = new LibraryStore();
    s.setSearch('arial'); await s.refresh();
    expect(s.fonts.every((f) => f.family.toLowerCase().includes('arial'))).toBe(true);
  });

  it('is not loaded until the first load completes', async () => {
    const s = new LibraryStore();
    vi.spyOn(dataSource, 'scopeCounts').mockResolvedValue(counts);
    const call = deferred<FontRecord[]>();
    vi.spyOn(dataSource, 'listFonts').mockReturnValue(call.promise);
    const done = s.refresh();
    expect(s.loaded).toBe(false);
    expect(s.loading).toBe(true);
    call.resolve([]);
    await done;
    expect(s.loaded).toBe(true);
    expect(s.loading).toBe(false);
  });

  it('applies only the newest response', async () => {
    const s = new LibraryStore();
    vi.spyOn(dataSource, 'scopeCounts').mockResolvedValue(counts);
    const older = deferred<FontRecord[]>();
    vi.spyOn(dataSource, 'listFonts')
      .mockReturnValueOnce(older.promise)
      .mockResolvedValueOnce([font(2, 'Newer')]);
    const a = s.refresh();
    await s.refresh();
    older.resolve([font(1, 'Older')]);
    await a;
    expect(s.fonts.map((f) => f.id)).toEqual([2]);
    expect(s.loading).toBe(false);
  });

  it('clears loading and flags the failure when a load fails', async () => {
    const s = new LibraryStore();
    vi.spyOn(dataSource, 'scopeCounts').mockResolvedValue(counts);
    vi.spyOn(dataSource, 'listFonts').mockRejectedValue(new Error('down'));
    await expect(s.refresh()).rejects.toThrow('down');
    expect(s.loading).toBe(false);
    expect(s.loaded).toBe(false);
    expect(s.failed).toBe(true);
  });

  it('debounces search typing into one reload', async () => {
    vi.useFakeTimers();
    const s = new LibraryStore();
    vi.spyOn(dataSource, 'scopeCounts').mockResolvedValue(counts);
    const list = vi.spyOn(dataSource, 'listFonts').mockResolvedValue([]);
    for (const q of ['a', 'ar', 'ari', 'aria', 'arial']) { s.setSearch(q); await vi.advanceTimersByTimeAsync(30); }
    expect(list).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(SEARCH_DEBOUNCE_MS);
    expect(list).toHaveBeenCalledTimes(1);
    expect(list.mock.calls[0][0].search).toBe('arial');
  });

  it('reloads at once on an explicit refresh, dropping a pending search reload', async () => {
    vi.useFakeTimers();
    const s = new LibraryStore();
    vi.spyOn(dataSource, 'scopeCounts').mockResolvedValue(counts);
    const list = vi.spyOn(dataSource, 'listFonts').mockResolvedValue([]);
    s.setSearch('inter');
    await s.refresh();
    expect(list).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(SEARCH_DEBOUNCE_MS * 2);
    expect(list).toHaveBeenCalledTimes(1);
  });
});
