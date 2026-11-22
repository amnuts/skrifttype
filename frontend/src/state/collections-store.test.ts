import { describe, it, expect, vi, afterEach } from 'vitest';
import { CollectionsStore } from './collections-store';
import { dataSource } from '../data';
import type { Collection } from '../data/types';

function deferred<T>() {
  let resolve!: (v: T) => void; let reject!: (e: unknown) => void;
  const promise = new Promise<T>((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}
const col = (id: number, active: boolean): Collection => ({ id, name: `C${id}`, color: '#000', fontIds: [], active });

afterEach(() => { vi.restoreAllMocks(); });

describe('CollectionsStore.setActive', () => {
  it('flips at once, survives a refresh while in flight, and rolls back on failure', async () => {
    const s = new CollectionsStore();
    const list = vi.spyOn(dataSource, 'listCollections').mockResolvedValue([col(1, false)]);
    await s.refresh();

    const call = deferred<void>();
    const done = s.setActive(1, true, () => call.promise);
    expect(s.collections[0].active).toBe(true);
    await s.refresh(); // backend still says off
    expect(s.collections[0].active).toBe(true);

    call.reject(new Error('nope'));
    await expect(done).rejects.toThrow('nope');
    expect(s.collections[0].active).toBe(false);
    expect(list).toHaveBeenCalledTimes(2);
  });

  it('ignores a second flip while the first is in flight', async () => {
    const s = new CollectionsStore();
    vi.spyOn(dataSource, 'listCollections').mockResolvedValue([col(1, false)]);
    await s.refresh();
    const call = deferred<void>();
    const apply = vi.fn(() => call.promise);
    const first = s.setActive(1, true, apply);
    await s.setActive(1, false, apply);
    expect(apply).toHaveBeenCalledTimes(1);
    call.resolve();
    await first;
    expect(s.collections[0].active).toBe(true);
  });
});
