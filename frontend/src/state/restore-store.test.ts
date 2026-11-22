import { describe, it, expect, vi, afterEach } from 'vitest';
import { RestoreStore } from './restore-store';
import { dataSource } from '../data';
import type { RestoreStatus } from '../data/types';

function deferred<T>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((res) => { resolve = res; });
  return { promise, resolve };
}

afterEach(() => { vi.restoreAllMocks(); });

describe('RestoreStore', () => {
  it('picks up a restore already running when it starts watching', async () => {
    vi.spyOn(dataSource, 'onActivationRestore').mockReturnValue(() => {});
    vi.spyOn(dataSource, 'restoreStatus').mockResolvedValue({ running: true, done: 340, total: 1078 });
    const s = new RestoreStore();
    s.watch();
    await Promise.resolve(); await Promise.resolve();
    expect(s.progress).toEqual({ done: 340, total: 1078 });
  });

  it('subscribes before polling and lets events win over an older poll', async () => {
    let send: (st: RestoreStatus) => void = () => {};
    const order: string[] = [];
    vi.spyOn(dataSource, 'onActivationRestore').mockImplementation((h) => { order.push('on'); send = h; return () => {}; });
    const poll = deferred<RestoreStatus>();
    vi.spyOn(dataSource, 'restoreStatus').mockImplementation(() => { order.push('poll'); return poll.promise; });
    const finished = vi.fn();
    const s = new RestoreStore();
    s.watch(finished);
    expect(order).toEqual(['on', 'poll']);

    send({ running: true, done: 0, total: 10 });
    expect(s.progress).toEqual({ done: 0, total: 10 });
    send({ running: false, done: 10, total: 10 });
    expect(s.progress).toBeNull();
    expect(finished).toHaveBeenCalledTimes(1);

    poll.resolve({ running: true, done: 3, total: 10 }); // stale
    await poll.promise; await Promise.resolve();
    expect(s.progress).toBeNull();
  });

  it('does not report a finish when no restore was seen running', async () => {
    vi.spyOn(dataSource, 'onActivationRestore').mockReturnValue(() => {});
    vi.spyOn(dataSource, 'restoreStatus').mockResolvedValue({ running: false, done: 0, total: 0 });
    const finished = vi.fn();
    const s = new RestoreStore();
    s.watch(finished);
    await Promise.resolve(); await Promise.resolve();
    expect(s.progress).toBeNull();
    expect(finished).not.toHaveBeenCalled();
  });
});
