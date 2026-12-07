import { afterEach, describe, expect, it, vi } from 'vitest';
import { Api, withBrowserCookieLock } from './api';

function gate() {
  let release!: () => void;
  const waiting = new Promise<void>((resolve) => {
    release = resolve;
  });
  return { waiting, release };
}

function installOriginLock() {
  let last = Promise.resolve();
  const request = vi.fn((_name: string, options: LockOptions, callback: () => Promise<unknown>) => {
    const done = last.then(() => {
      if (options.signal?.aborted) throw options.signal.reason;
      return callback();
    });
    last = done.then(
      () => undefined,
      () => undefined,
    );
    return done;
  });
  vi.stubGlobal('window', {});
  vi.stubGlobal('navigator', { locks: { request } });
  return request;
}

afterEach(() => vi.unstubAllGlobals());

describe('browser shared cookie admission', () => {
  it('uses one named exclusive lease through verification and nested cleanup', async () => {
    const request = installOriginLock();
    const wait = gate();
    const entered = gate();
    const operations: string[] = [];
    const first = withBrowserCookieLock(undefined, async (lease) => {
      operations.push('initial-request');
      entered.release();
      await wait.waiting;
      operations.push('verify-target');
      await withBrowserCookieLock(
        undefined,
        async () => {
          operations.push('retire-source');
        },
        lease,
      );
    });
    await entered.waiting;
    const second = withBrowserCookieLock(undefined, async () => {
      operations.push('other-tab-request');
    });
    expect(operations).toEqual(['initial-request']);
    wait.release();
    await Promise.all([first, second]);
    expect(operations).toEqual(['initial-request', 'verify-target', 'retire-source', 'other-tab-request']);
    expect(request).toHaveBeenCalledTimes(2);
    expect(request.mock.calls[0][0]).toBe(request.mock.calls[1][0]);
    expect(request.mock.calls[0][1].mode).toBe('exclusive');
  });

  it('refuses unavailable browser primitives without dispatch and never reuses a released lease', async () => {
    vi.stubGlobal('window', {});
    vi.stubGlobal('navigator', {});
    const fetch = vi.fn();
    vi.stubGlobal('fetch', fetch);
    await expect(Api.adoptBrowserSession('project_one')).rejects.toMatchObject({ code: 'browser_lock_unavailable' });
    expect(fetch).not.toHaveBeenCalled();

    const request = installOriginLock();
    const released = await withBrowserCookieLock(undefined, async (lease) => lease);
    await withBrowserCookieLock(undefined, async () => {}, released);
    expect(request).toHaveBeenCalledTimes(2);
  });
});
