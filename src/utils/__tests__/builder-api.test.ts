import { afterEach, describe, expect, it, vi } from 'vitest';
import { builderConfig, cancelBuild, csrfHeaders } from '../builder-api';

describe('csrfHeaders', () => {
  afterEach(() => vi.unstubAllGlobals());
  it('sends the console CSRF cookie as X-CSRFToken', () => {
    vi.stubGlobal('document', { cookie: 'openshift-session-token=x; csrf-token=abc%3D123; other=1' });
    expect(csrfHeaders()).toEqual({ 'X-CSRFToken': 'abc=123' });
  });
  it('sends nothing when there is no CSRF cookie', () => {
    vi.stubGlobal('document', { cookie: 'other=1' });
    expect(csrfHeaders()).toEqual({});
  });
});

describe('backend refusals', () => {
  afterEach(() => vi.unstubAllGlobals());
  it('shows the reason from the authorization message, not just "Forbidden"', async () => {
    vi.stubGlobal('document', { cookie: '' });
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        new Response(JSON.stringify({ error: 'Forbidden', message: 'needs create datavolumes (cdi.kubevirt.io) in namespace x' }), {
          status: 403,
        }),
      ),
    );
    await expect(cancelBuild('win')).rejects.toThrow('needs create datavolumes (cdi.kubevirt.io) in namespace x');
  });
  it('still shows the builder\'s own errors', async () => {
    vi.stubGlobal('document', { cookie: '' });
    vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ error: 'build win is not running' }), { status: 409 })));
    await expect(cancelBuild('win')).rejects.toThrow('build win is not running');
  });
});

describe('builderConfig', () => {
  afterEach(() => vi.unstubAllGlobals());
  it("returns the builder's namespaces", async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => new Response(JSON.stringify({ goldenNamespace: 'openshift-virtualization-os-images', templateNamespace: 'openshift' }))),
    );
    await expect(builderConfig()).resolves.toEqual({ goldenNamespace: 'openshift-virtualization-os-images', templateNamespace: 'openshift' });
  });
  it('is null when the builder refuses, fails or answers without the namespaces', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response('{"error":"Forbidden"}', { status: 403 })));
    await expect(builderConfig()).resolves.toBeNull();
    vi.stubGlobal('fetch', vi.fn(async () => new Response('{}')));
    await expect(builderConfig()).resolves.toBeNull();
    vi.stubGlobal('fetch', vi.fn(async () => Promise.reject(new Error('offline'))));
    await expect(builderConfig()).resolves.toBeNull();
  });
});
