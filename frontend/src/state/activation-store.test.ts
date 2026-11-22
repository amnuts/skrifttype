import { describe, it, expect, vi, afterEach } from 'vitest';
import { ActivationStore } from './activation-store';
import { dataSource } from '../data';
import type { ActivationDiff, ActivationProgress, ActivationState } from '../data/types';

const diff = (d: Partial<ActivationDiff> = {}): ActivationDiff => ({ loaded: [], unloaded: [], noop: [], ...d });
const state = (sources: Record<number, string[]>): ActivationState => ({ sources });

function deferred<T>() {
  let resolve!: (v: T) => void; let reject!: (e: unknown) => void;
  const promise = new Promise<T>((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

/** A store loaded with the given active set. */
async function storeWith(sources: Record<number, string[]>) {
  const s = new ActivationStore();
  vi.spyOn(dataSource, 'getActiveSet').mockResolvedValueOnce(state(sources));
  await s.refresh();
  return s;
}

afterEach(() => { vi.restoreAllMocks(); vi.useRealTimers(); });

describe('ActivationStore', () => {
  it('toggles manual activation and reflects active count', async () => {
    const s = new ActivationStore();
    await s.refresh();
    const start = s.activeCount;
    // pick an id that is not currently active
    let id = 1; while (s.isActive(id)) id++;
    await s.toggleManual(id);
    expect(s.isActive(id)).toBe(true);
    expect(s.activeCount).toBe(start + 1);
    await s.toggleManual(id);
    expect(s.isActive(id)).toBe(false);
  });

  it('shows a toggle at once and applies the diff without refetching the active set', async () => {
    const s = await storeWith({ 2: ['manual'] });
    const get = vi.spyOn(dataSource, 'getActiveSet');
    get.mockClear();
    const call = deferred<ActivationDiff>();
    vi.spyOn(dataSource, 'activateManual').mockReturnValue(call.promise);
    const done = s.toggleManual(1);
    expect(s.isActive(1)).toBe(true); // before the backend answers
    call.resolve(diff({ loaded: [1] }));
    await done;
    expect(s.isActive(1)).toBe(true);
    expect(s.activeCount).toBe(2);

    vi.spyOn(dataSource, 'deactivate').mockResolvedValue(diff({ unloaded: [2] }));
    await s.toggleManual(2);
    expect(s.isActive(2)).toBe(false);
    expect(get).not.toHaveBeenCalled();
  });

  it('after a refused activation shows what the backend really holds, ignoring older refreshes', async () => {
    const s = await storeWith({});
    const get = vi.spyOn(dataSource, 'getActiveSet');
    const stale = deferred<ActivationState>();
    get.mockReturnValueOnce(stale.promise);
    const before = s.refresh(); // in flight across the toggle
    vi.spyOn(dataSource, 'activateManual').mockResolvedValue(diff({ failed: [{ fontId: 1, error: 'web fonts cannot be activated' }] }));
    get.mockResolvedValueOnce(state({})); // nothing of the family could be activated
    await s.toggleManual(1);
    expect(s.isActive(1)).toBe(false);
    stale.resolve(state({ 1: ['manual'] })); // predates the toggle
    await before;
    expect(s.isActive(1)).toBe(false);
  });

  it('keeps a partly refused family on when the backend activated the rest', async () => {
    const s = await storeWith({});
    vi.spyOn(dataSource, 'activateManual').mockResolvedValue(diff({ loaded: [1], failed: [{ fontId: 1, error: 'web fonts cannot be activated' }] }));
    vi.spyOn(dataSource, 'getActiveSet').mockResolvedValueOnce(state({ 1: ['manual'] }));
    await s.toggleManual(1);
    expect(s.isActive(1)).toBe(true);
  });

  it('rolls back when the backend call throws', async () => {
    const s = await storeWith({ 3: ['manual', 'collection:1'] });
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    vi.spyOn(dataSource, 'deactivate').mockRejectedValue(new Error('boom'));
    await s.toggleManual(3);
    expect(s.isActive(3)).toBe(true);
  });

  it('keeps in-flight and just-finished toggles over refreshes that predate them', async () => {
    const s = await storeWith({});
    const get = vi.spyOn(dataSource, 'getActiveSet');
    const call = deferred<ActivationDiff>();
    vi.spyOn(dataSource, 'activateManual').mockReturnValue(call.promise);
    const toggled = s.toggleManual(5);

    // A refresh that lands while the toggle is in flight doesn't undo it.
    get.mockResolvedValueOnce(state({ 9: ['manual'] }));
    await s.refresh();
    expect(s.isActive(5)).toBe(true);
    expect(s.isActive(9)).toBe(true);

    // One that began before the toggle finished, and lands after, doesn't either.
    const stale = deferred<ActivationState>();
    get.mockReturnValueOnce(stale.promise);
    const lagging = s.refresh();
    call.resolve(diff({ loaded: [5] }));
    await toggled;
    stale.resolve(state({}));
    await lagging;
    expect(s.isActive(5)).toBe(true);

    // A refresh that began afterwards is the backend's word again.
    get.mockResolvedValueOnce(state({}));
    await s.refresh();
    expect(s.isActive(5)).toBe(false);
  });

  it('ignores a repeat toggle of a font still in flight', async () => {
    const s = await storeWith({});
    const call = deferred<ActivationDiff>();
    const on = vi.spyOn(dataSource, 'activateManual').mockReturnValue(call.promise);
    const off = vi.spyOn(dataSource, 'deactivate');
    const first = s.toggleManual(4);
    await s.toggleManual(4);
    expect(s.isActive(4)).toBe(true);
    call.resolve(diff({ loaded: [4] }));
    await first;
    expect(on).toHaveBeenCalledTimes(1);
    expect(off).not.toHaveBeenCalled();
  });

  it('applies only the newest refresh when responses arrive out of order', async () => {
    const s = new ActivationStore();
    const get = vi.spyOn(dataSource, 'getActiveSet');
    const older = deferred<ActivationState>();
    get.mockReturnValueOnce(older.promise).mockResolvedValueOnce(state({ 2: ['manual'] }));
    const a = s.refresh();
    await s.refresh();
    older.resolve(state({ 1: ['manual'] }));
    await a;
    expect(s.isActive(2)).toBe(true);
    expect(s.isActive(1)).toBe(false);
  });

  it('throttles refreshes while a bulk change reports progress', async () => {
    vi.useFakeTimers();
    const s = await storeWith({});
    let progress: (p: ActivationProgress) => void = () => {};
    vi.spyOn(dataSource, 'onActivationProgress').mockImplementation((h) => { progress = h; return () => {}; });
    const get = vi.spyOn(dataSource, 'getActiveSet').mockResolvedValue(state({ 1: ['manual'] }));
    const call = deferred<ActivationDiff>();
    vi.spyOn(dataSource, 'activateAllAvailable').mockReturnValue(call.promise);
    const renders = vi.fn();
    s.subscribe(renders);

    const bulk = s.setAllActive(true);
    for (let i = 1; i <= 100; i++) { progress({ done: i, total: 100 }); await vi.advanceTimersByTimeAsync(5); }
    // 500 ms of events at 200/s: a leading refresh plus ~2 throttled ones, not 100.
    expect(get.mock.calls.length).toBeGreaterThanOrEqual(2);
    expect(get.mock.calls.length).toBeLessThanOrEqual(4);
    expect(renders.mock.calls.length).toBeLessThan(20);
    expect(s.bulk).toEqual({ done: 100, total: 100 });

    call.resolve(diff());
    await vi.advanceTimersByTimeAsync(0);
    await bulk;
    expect(s.bulk).toBeNull();
    expect(s.isActive(1)).toBe(true);
  });

  it('switches a collection on at once and rolls it back if the backend fails', async () => {
    const s = await storeWith({ 1: ['manual'] });
    const call = deferred<ActivationDiff>();
    vi.spyOn(dataSource, 'activateCollection').mockReturnValue(call.promise);
    const done = s.setCollectionActive(7, true, [1, 2, 3]);
    expect([1, 2, 3].every((id) => s.isActive(id))).toBe(true);
    call.reject(new Error('nope'));
    await expect(done).rejects.toThrow('nope');
    expect(s.isActive(1)).toBe(true); // still held manually
    expect(s.isActive(2)).toBe(false);
    expect(s.isActive(3)).toBe(false);
  });

  it('drops the collection source from fonts the backend refused', async () => {
    const s = await storeWith({});
    vi.spyOn(dataSource, 'activateCollection').mockResolvedValue(diff({ loaded: [1], failed: [{ fontId: 2, error: 'x' }] }));
    await s.setCollectionActive(7, true, [1, 2]);
    expect(s.isActive(1)).toBe(true);
    expect(s.isActive(2)).toBe(false);
    vi.spyOn(dataSource, 'deactivateCollection').mockResolvedValue(diff({ unloaded: [1] }));
    await s.setCollectionActive(7, false, [1, 2]);
    expect(s.isActive(1)).toBe(false);
  });
});
