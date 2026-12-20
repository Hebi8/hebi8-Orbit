import { afterEach, beforeEach, expect, vi } from 'vitest';

// React Query may handle fetch rejections internally. Assert on the request itself.
export function forbidNetwork() {
  let unexpected;
  beforeEach(() => {
    unexpected = vi.fn(async () => { throw new Error('Unmocked network request'); });
    vi.stubGlobal('fetch', unexpected);
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    expect(unexpected).not.toHaveBeenCalled();
  });
}
