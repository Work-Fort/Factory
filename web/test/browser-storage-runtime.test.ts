// SPDX-License-Identifier: Apache-2.0
// Every view, with the real Void components, under the traps of the setup file.
import '@voidable/ui';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { mount, unmount } from '../src/index';
import { placeHref, type Place } from '../src/route';
import { takeUsed } from './browser-storage.setup';

// jsdom has no form side of ElementInternals, and no layout to scroll.
Object.assign(ElementInternals.prototype, { setFormValue() {}, setValidity() {} });
Element.prototype.scrollIntoView = () => {};

// A namespace and a repository in one: each view reads its own part.
const record = {
  namespace_id: 'ns_1',
  slug: 'team',
  image_repo_id: 'img_1',
  name: 'api',
  full_name: 'team/api',
  created_at: '2026-12-01T00:00:00Z',
  live_bytes: '1',
  retention_policy: { source: 'RETENTION_POLICY_SOURCE_DEFAULT', effective_rule: {}, fort_default: {}, revision: '1' },
};

describe('the traps', () => {
  it.each(['localStorage', 'sessionStorage', 'indexedDB', 'caches'])('refuse %s', (name) => {
    for (const w of [window, globalThis, self, document.defaultView!]) {
      expect(() => Reflect.get(w, name)).toThrow(`${name} is banned`);
      expect(takeUsed()).toEqual([name]);
    }
  });

  it('refuse document.cookie', () => {
    expect(() => document.cookie).toThrow('document.cookie is banned');
    expect(() => (document.cookie = 'a=b')).toThrow('document.cookie is banned');
    expect(takeUsed()).toEqual(['document.cookie', 'document.cookie']);
  });
});

describe('the web UI', () => {
  let el: HTMLElement;

  afterEach(() => {
    unmount(el);
    el.remove();
    vi.unstubAllGlobals();
  });

  const places: Place[] = [
    { view: 'registry' },
    { view: 'namespace', id: 'ns_1' },
    { view: 'repository', id: 'img_1', tab: 'images' },
    { view: 'repository', id: 'img_1', tab: 'pins' },
    { view: 'repository', id: 'img_1', tab: 'policy' },
    { view: 'repository', id: 'img_1', tab: 'storage' },
    { view: 'grants' },
    { view: 'keys' },
    { view: 'cleanup' },
    { view: 'storage' },
  ];

  it.each(places.map((p) => [placeHref('home', p)]))('shows %s without browser storage', async (route) => {
    vi.stubGlobal('fetch', async () => new Response(JSON.stringify(record)));
    el = document.body.appendChild(document.createElement('div'));
    mount(el, { fort: 'home', apiBase: '/forts/home/api/factory/', connected: true, route });
    await new Promise((done) => setTimeout(done, 50));
    expect(el.querySelector('void-section')).not.toBeNull();
    expect(el.querySelector('void-alert[color=error]')).toBeNull();
    expect(takeUsed()).toEqual([]);
  });
});
