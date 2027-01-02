// SPDX-License-Identifier: Apache-2.0
// The Void components aren't loaded here: their events are sent by hand.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import packageJSON from '../package.json';
import type { StorageStatus } from '../src/client';
import { manifest, mount, unmount } from '../src/index';

const status = (more: Partial<StorageStatus> = {}): StorageStatus => ({
  storage_mode: 'dual',
  encrypt_remote_blobs: false,
  encryption_configured: true,
  active_key_id: '2026-01',
  total_blobs: 30,
  total_bytes: 30 * 1024 ** 3,
  encrypted_blobs: 0,
  encrypted_bytes: 0,
  plaintext_remote_blobs: 20,
  plaintext_remote_bytes: 20 * 1024 ** 3,
  unsynced_blobs: 10,
  unsynced_bytes: 10 * 1024 ** 3,
  pending_blobs: 0,
  pending_bytes: 0,
  pending_encrypt_blobs: 0,
  pending_decrypt_blobs: 0,
  failed_replications: 0,
  oldest_age_seconds: 0,
  stalled: false,
  pending_plaintext_removals: 0,
  failed_plaintext_removals: 0,
  durability_incidents: 0,
  ...more,
});
const encrypted = { encrypted_blobs: 7, encrypted_bytes: 7 * 1024 ** 3, plaintext_remote_blobs: 23, unsynced_blobs: 0, unsynced_bytes: 0 };

interface Call {
  method: string;
  path: string;
  body: unknown;
}

let el: HTMLElement;
let now: StorageStatus;
let calls: Call[];
let answer: (call: Call) => unknown;

const settle = () => vi.advanceTimersByTimeAsync(50);
const text = () => el.textContent!.replace(/\s+/g, ' ');
const changes = () => calls.filter((c) => c.method !== 'GET').map((c) => [c.method, c.path, c.body]);
const dialog = () => el.querySelector('void-dialog');
const dialogText = () => dialog()?.textContent!.replace(/\s+/g, ' ') ?? '';
const send = (on: Element, type: string, detail?: unknown) => {
  on.dispatchEvent(new CustomEvent(type, { detail, bubbles: true, cancelable: true }));
  return settle();
};
const button = (name: string, within: Element = el) => {
  const found = [...within.querySelectorAll('void-button')].find((b) => b.textContent!.trim() === name);
  if (!found) throw new Error(`no button ${name} in ${text()}`);
  return found as HTMLElement & { disabled: boolean };
};
const press = (name: string, within?: Element) => send(button(name, within), 'void-click');
const submit = () => send(dialog()!.querySelector('form')!, 'submit');
const row = (title: string) => {
  const found = [...el.querySelectorAll('void-row')].find((r) => r.querySelector('void-row-text > span')?.textContent === title);
  if (!found) throw new Error(`no row ${title} in ${text()}`);
  return found;
};
const field = (label: string) => {
  const found = [...el.querySelectorAll('void-field')].find((f) => f.getAttribute('label') === label);
  if (!found) throw new Error(`no field ${label} in ${text()}`);
  return found;
};
const type = (label: string, value: string) => send(field(label).querySelector('void-input, void-combobox')!, 'void-input', { value });
const flip = () => el.querySelector('void-switch') as HTMLElement & { checked: boolean; disabled: boolean };

async function open(route: string) {
  mount(el, { fort: 'home', apiBase: '/forts/home/api/factory/', connected: true, route: `/forts/home/factory${route}` });
  await settle();
}

let shown: Element[];

beforeEach(() => {
  shown = [];
  // jsdom has no layout, and so nothing to scroll.
  Element.prototype.scrollIntoView = function () {
    shown.push(this);
  };
  vi.useFakeTimers({ now: Date.parse('2026-12-28T12:00:00Z') });
  el = document.body.appendChild(document.createElement('div'));
  now = status();
  calls = [];
  answer = ({ method, path, body }) => {
    if (path === '/storage/status') return now;
    if (path === '/storage/decrypt') {
      now = { ...now, pending_decrypt_blobs: now.encrypted_blobs };
      return { queued_blobs: now.encrypted_blobs, queued_bytes: now.encrypted_bytes };
    }
    if (path === '/storage/hydrate') return { queued_blobs: 3, queued_bytes: 3072 };
    if (path === '/settings') {
      if (method === 'PATCH') now = { ...now, ...(body as Partial<StorageStatus>) };
      return {
        storage_mode: now.storage_mode,
        encrypt_remote_blobs: now.encrypt_remote_blobs,
        replication_concurrency: 4,
        hydration_concurrency: 4,
        replication_stall_age_seconds: 1800,
        ...(body as object),
      };
    }
    return [404, { code: 'FACTORY_ERROR_CODE_NAMESPACE_NOT_FOUND', message: 'not found' }];
  };
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    expect(url).toMatch(/^\/forts\/home\/api\/factory\/api\/v1\//);
    expect(Object.keys(init.headers!)).not.toContain('Authorization');
    const call = {
      method: init.method!,
      path: url.replace('/forts/home/api/factory/api/v1', ''),
      body: init.body ? JSON.parse(init.body as string) : undefined,
    };
    calls.push(call);
    const got = answer(call);
    const [code, body] = Array.isArray(got) ? got : [200, got];
    return new Response(code === 204 ? null : JSON.stringify(body), { status: code });
  });
});

afterEach(() => {
  unmount(el);
  el.remove();
  vi.unstubAllGlobals();
  vi.useRealTimers();
  window.history.replaceState(null, '', '/');
});

describe('the module', () => {
  it('says the same as /ui/health', () => {
    expect(manifest).toEqual({ name: 'factory', label: 'Container Images', route: '/factory', display: 'nav', icon: 'package' });
  });

  it('asks nothing more once it is unmounted', async () => {
    await open('/storage');
    const before = calls.length;
    await vi.advanceTimersByTimeAsync(6_000);
    expect(calls.length).toBeGreaterThan(before);
    unmount(el);
    const after = calls.length;
    await vi.advanceTimersByTimeAsync(60_000);
    expect(calls.length).toBe(after);
    expect(el.textContent).toBe('');
  });
});

describe('the links', () => {
  it('has the current one in sight, on load and after going elsewhere', async () => {
    await open('/storage');
    expect(shown.map((e) => e.textContent)).toEqual(['Storage']);
    [...el.querySelectorAll('a')].find((a) => a.textContent === 'Access')!.click();
    await settle();
    expect(shown.map((e) => e.textContent)).toEqual(['Storage', 'Access']);
  });
});

describe('the status', () => {
  it('shows incidents and stalls', async () => {
    now = status({ durability_incidents: 2, stalled: true, pending_blobs: 5, failed_replications: 1 });
    await open('/storage');
    expect(el.querySelector('void-alert[color=error]')!.textContent).toContain('missing 2 times');
    expect(text()).toContain('Replication stalled');
  });

  it('says why it is not shown', async () => {
    answer = () => [403, { code: 'FACTORY_ERROR_CODE_PERMISSION_DENIED', message: 'only a service admin may do this' }];
    await open('/storage');
    expect(text()).toContain('No permission');
    expect(text()).toContain('only a service admin may do this');
    expect(el.querySelector('void-switch')).toBeNull();
  });
});

describe('the encryption switch', () => {
  it.each([
    [{ encryption_configured: false }, 'the service has no encryption keys'],
    [{ storage_mode: 's3' as const }, 'object storage has the only copy'],
    [{ storage_mode: 'local' as const }, 'without an offsite backup'],
    [{ storage_mode: 'db' as const }, 'without an offsite backup'],
  ])('is off limits with %o', async (more, why) => {
    now = status(more);
    await open('/storage');
    expect(flip().disabled).toBe(true);
    expect(text()).toContain(why);
    expect(text()).toContain('Direct downloads from R2 (307) are disabled');
  });

  it('changes nothing when turning it on is cancelled', async () => {
    await open('/storage');
    flip().checked = true;
    await send(flip(), 'void-change', { checked: true });
    expect(dialogText()).toContain('30 blobs (30 GiB) will be encrypted');
    expect(dialogText()).toContain('30 write requests');
    expect(flip().checked).toBe(false);
    await press('Cancel');
    expect(dialog()).toBeNull();
    expect(changes()).toEqual([]);
  });

  it('turns on once confirmed, and shows progress and failures', async () => {
    await open('/storage');
    await send(flip(), 'void-change', { checked: true });
    await submit();
    expect(changes()).toEqual([['PATCH', '/settings', { encrypt_remote_blobs: true }]]);
    expect(dialog()).toBeNull();
    expect(flip().checked).toBe(true);
    now = { ...now, encrypted_blobs: 12, plaintext_remote_blobs: 8, failed_replications: 2 };
    await vi.advanceTimersByTimeAsync(5_100);
    const bar = el.querySelector('void-progress') as HTMLElement & { value: number; max: number };
    expect([bar.value, bar.max]).toEqual([12, 30]);
    expect(row('Encrypt backups in object storage').contains(bar)).toBe(true);
    expect(text()).toContain('12 of 30 blobs encrypted');
    expect(text()).toContain('2 copies and 0 deletions failed');
  });

  it('stays open with the reason when the service refuses', async () => {
    await open('/storage');
    const usual = answer;
    answer = (c) => (c.method === 'PATCH' ? [409, { message: 'a collection is running' }] : usual(c));
    await send(flip(), 'void-change', { checked: true });
    await submit();
    expect(dialogText()).toContain('a collection is running');
    expect(flip().checked).toBe(false);
  });

  it('stays on when turning it off is cancelled', async () => {
    now = status({ ...encrypted, encrypt_remote_blobs: true });
    await open('/storage');
    await send(flip(), 'void-change', { checked: false });
    await press('Cancel');
    expect(changes()).toEqual([]);
    expect(flip().checked).toBe(true);
  });

  it.each(['the button', 'closing the dialog'])('keeps existing backups encrypted by %s', async (how) => {
    now = status({ ...encrypted, encrypt_remote_blobs: true });
    await open('/storage');
    await send(flip(), 'void-change', { checked: false });
    await submit();
    expect(dialogText()).toContain('Converting affects 7 encrypted backups (7 GiB)');
    expect(dialogText()).toContain('lose their encryption at rest');
    if (how === 'the button') await press('Keep encrypted');
    else await send(dialog()!, 'void-close', { reason: 'escape' });
    expect(dialog()).toBeNull();
    expect(changes()).toEqual([['PATCH', '/settings', { encrypt_remote_blobs: false }]]);
    expect(flip().checked).toBe(false);
    expect(text()).toContain('7 encrypted backups (7 GiB) remain');
    expect(text()).toContain('Direct R2 downloads remain unavailable for these blobs');
  });

  it('offers no conversion when nothing is encrypted', async () => {
    now = status({ encrypt_remote_blobs: true });
    await open('/storage');
    await send(flip(), 'void-change', { checked: false });
    await submit();
    expect(dialog()).toBeNull();
    expect(text()).not.toContain('remain');
  });

  it('converts later, only with an explicit confirmation', async () => {
    now = status(encrypted);
    await open('/storage');
    await press('Convert to plaintext');
    await submit();
    expect(changes()).toEqual([]);
    await send(dialog()!.querySelector('void-checkbox')!, 'void-change', { checked: true });
    await submit();
    expect(changes()).toEqual([['POST', '/storage/decrypt', { confirm: true }]]);
    expect(dialog()).toBeNull();
    expect(text()).toContain('23 of 30 backups are plaintext');
    expect(row('7 encrypted backups (7 GiB) remain').querySelector('void-progress')).not.toBeNull();
  });

  it('fetches missing blobs once confirmed', async () => {
    await open('/storage');
    await press('Hydrate');
    expect(changes()).toEqual([]);
    await submit();
    expect(changes()).toEqual([['POST', '/storage/hydrate', undefined]]);
    expect(text()).toContain('Fetching 3 blobs (3 KiB)');
  });
});

describe('the settings', () => {
  it('sends only what was changed', async () => {
    await open('/storage');
    const field = row('Uploads at a time');
    await send(field.querySelector('void-input')!, 'void-input', { value: '33' });
    expect(button('Save settings').disabled).toBe(true);
    await send(field.querySelector('void-input')!, 'void-input', { value: '8' });
    await send(button('Save settings').closest('form')!, 'submit');
    expect(changes()).toEqual([['PATCH', '/settings', { replication_concurrency: 8 }]]);
  });

  const choose = async (mode: string) => {
    const select = row('Storage mode').querySelector('select')!;
    select.value = mode;
    select.dispatchEvent(new Event('change', { bubbles: true }));
    await settle();
    await send(button('Save settings').closest('form')!, 'submit');
  };

  it('can keep blobs in the database', async () => {
    await open('/storage');
    expect([...row('Storage mode').querySelectorAll('option')].map((o) => o.textContent)).toContain('Database');
    expect(text()).not.toContain('inside the Factory database');
    await choose('db');
    expect(changes()).toEqual([['PATCH', '/settings', { storage_mode: 'db' }]]);
    expect(row('Storage mode').querySelector('void-field-helper')!.textContent).toBe('Stores image data inside the Factory database.');
    expect(text()).toContain('No offsite backup');
  });

  it.each([
    ['s3', 'invalid storage_mode: "s3" needs object storage, which --s3-endpoint configures', 'This needs object storage'],
    ['local', 'invalid storage_mode: "local" needs a local disk, which --data-dir configures', 'needs a local disk'],
  ])('say what %s lacks', async (mode, message, why) => {
    now = status({ storage_mode: 'db' });
    const before = answer;
    answer = (call) => (call.method === 'PATCH' ? [400, { code: 'FACTORY_ERROR_CODE_INVALID_ARGUMENT', message, field: 'storage_mode' }] : before(call));
    await open('/storage');
    await choose(mode);
    expect(row('Storage mode').querySelector('void-field')!.getAttribute('error') ?? text()).toContain(why);
  });
});

describe('a list', () => {
  const ns = (n: number) => ({ namespace_id: `ns_${n}`, slug: `team-${n}`, quota_bytes: 0, used_bytes: 0, created_at: '2026-12-01T00:00:00Z' });
  const query = () => new URLSearchParams(calls.at(-1)!.path.split('?')[1]);

  it('is searched and cut into pages by the service', async () => {
    answer = ({ path }) => {
      const q = new URLSearchParams(path.split('?')[1]);
      return q.get('q') || q.get('page_token') === 't2'
        ? { namespaces: [ns(3)] }
        : { namespaces: [ns(1), ns(2)], next_page_token: 't2' };
    };
    await open('');
    expect(Object.fromEntries(query())).toEqual({ page_size: '25' });
    const pager = () => el.querySelector('void-pagination') as HTMLElement & { value: number };
    expect(pager().getAttribute('total')).toBe('2');
    await send(pager(), 'void-change', { value: 2 });
    expect(query().get('page_token')).toBe('t2');
    expect(text()).toContain('team-3');
    await send(pager(), 'void-change', { value: 1 });
    expect(query().get('page_token')).toBeNull();
    expect(pager().getAttribute('total')).toBe('2');

    await send(pager(), 'void-change', { value: 2 });
    await send(el.querySelector('void-input[type=search]')!, 'void-input', { value: 'x' });
    await vi.advanceTimersByTimeAsync(300);
    expect(Object.fromEntries(query())).toEqual({ page_size: '25', q: 'x' });
    expect(el.querySelector('void-pagination')).toBeNull();
  });

  it('leads to a namespace, and back', async () => {
    answer = ({ path }) => (path.startsWith('/namespaces?') ? { namespaces: [ns(1)] } : path.includes('/repositories') ? {} : ns(1));
    await open('');
    window.history.replaceState(null, '', '/forts/home/factory');
    [...el.querySelectorAll('a')].find((a) => a.textContent === 'team-1')!.click();
    await settle();
    expect(window.location.pathname).toBe('/forts/home/factory/namespaces/ns_1');
    expect(text()).toContain('New repository');
  });
});

describe('a refusal', () => {
  const refuse = (status: number, error: object) => {
    answer = ({ method }) => (method === 'POST' ? [status, error] : { namespaces: [] });
  };
  const create = async (name: string) => {
    await open('');
    await press('New namespace');
    await type('Name', name);
    await submit();
  };

  it.each([
    ['Team One', 'Use lowercase letters, digits and hyphens.'],
    ['team-', 'Start and end with a letter or digit.'],
    ['a'.repeat(64), 'Use up to 63 characters.'],
  ])('of the name %s is said at the name', async (name, words) => {
    refuse(400, { code: 'FACTORY_ERROR_CODE_INVALID_ARGUMENT', message: 'invalid slug: it is no path component', field: 'slug' });
    await create(name);
    expect(field('Name').getAttribute('error')).toBe(words);
    expect(dialog()!.querySelector('void-alert')).toBeNull();
    expect(dialogText()).not.toContain('path component');
    await type('Name', 'team');
    expect(field('Name').hasAttribute('error')).toBe(false);
  });

  it('of a name that is taken is said at the name', async () => {
    refuse(409, { code: 'FACTORY_ERROR_CODE_ALREADY_EXISTS', message: 'namespace "team" already exists' });
    await create('team');
    expect(field('Name').getAttribute('error')).toBe('This name is taken.');
  });

  it('about no field is said below them', async () => {
    refuse(403, { code: 'FACTORY_ERROR_CODE_PERMISSION_DENIED', message: 'only a service admin may do this' });
    await create('team');
    expect(field('Name').hasAttribute('error')).toBe(false);
    expect(dialog()!.querySelector('void-alert')!.textContent).toContain('only a service admin may do this');
  });
});

describe('a grant', () => {
  const key = 'key:key_f02f7cb8-1111-4222-8333-444455556666';
  const lists = (path: string) => {
    if (path.startsWith('/grants')) {
      return {
        grants: [key, 'key:key_00000000-1111-4222-8333-444455556666', 'user:kim'].map((principal, i) => ({
          grant_id: `gr_${i}`,
          principal,
          capability: 'registry:gc',
          created_by: 'user:admin',
          created_at: '2026-12-01T00:00:00Z',
        })),
      };
    }
    if (path.startsWith('/api-keys')) return { api_keys: path.includes('f02f7cb8') ? [{ key_id: 'k', name: 'robot', principal: key }] : [] };
    if (path.startsWith('/namespaces?')) return { namespaces: [{ namespace_id: 'ns_1', slug: 'team' }] };
    if (path.startsWith('/namespaces/ns_1/repositories')) return { repositories: [{ image_repo_id: 'img_1', name: 'api' }] };
    return {};
  };

  it('names the key it is for, and shortens the ID', async () => {
    answer = ({ path }) => lists(path);
    await open('/grants');
    const cells = [...el.querySelectorAll('tbody tr')].map((r) => [...r.querySelector('td')!.querySelectorAll('span')].map((s) => s.textContent));
    expect(cells).toEqual([['robot', 'key:key_f02f7cb8…'], ['key:key_00000000…'], ['user:kim']]);
    expect(el.querySelector('tbody [title]')!.getAttribute('title')).toBe(key);
  });

  it('is made for a repository that was searched for', async () => {
    answer = ({ path }) => lists(path);
    await open('/grants');
    await press('New grant');
    await type('Principal', 'user:kim');
    const box = (label: string) => field(label).querySelector('void-combobox') as HTMLElement & { disabled: boolean; loading: boolean };
    const pick = async (label: string, q: string, value: string, name: string) => {
      const before = calls.length;
      await type(label, q);
      expect(box(label).loading).toBe(true);
      expect(calls.length).toBe(before); // more may be typed
      await vi.advanceTimersByTimeAsync(300);
      expect(calls.at(-1)!.path).toContain(`q=${q}`);
      expect(box(label).loading).toBe(false);
      expect([...box(label).querySelectorAll('void-option')].map((o) => [o.getAttribute('value'), o.textContent])).toEqual([[value, name]]);
      await send(box(label), 'void-change', { value });
    };
    expect(box('Repository').disabled).toBe(true);
    await pick('Namespace', 'te', 'ns_1', 'team');
    expect(box('Repository').disabled).toBe(false);
    await pick('Repository', 'ap', 'img_1', 'api');
    await submit();
    expect(changes()).toEqual([['POST', '/grants', { principal: 'user:kim', capability: 'registry:read', image_repo_id: 'img_1' }]]);
  });
});

describe('a clean-up', () => {
  it('deletes only after a dry run and a confirmation', async () => {
    const counts = { unreferenced_manifests: '2', unreferenced_manifest_bytes: '1024', unreferenced_blobs: '3', unreferenced_blob_bytes: '2048' };
    answer = ({ body }) => {
      const { mode } = body as { mode: string };
      return { mode, ...counts, ...(mode === 'GC_MODE_SWEEP' ? { deleted_manifests: '2', deleted_blobs: '3', deleted_blob_bytes: '2048' } : {}) };
    };
    await open('/cleanup');
    expect(button('Delete unused data').disabled).toBe(true);
    await press('Dry run');
    expect(changes()).toEqual([['POST', '/gc', { mode: 'GC_MODE_DRY_RUN' }]]);
    await press('Delete unused data');
    expect(dialogText()).toContain('Dry run found 2 manifests and 3 blobs (3 KiB total). Unreferenced data will be permanently deleted.');
    expect(changes().length).toBe(1);
    await submit();
    expect(changes()[1]).toEqual(['POST', '/gc', { mode: 'GC_MODE_SWEEP' }]);
    expect(text()).toContain('Unused data deleted');
    expect(button('Delete unused data').disabled).toBe(true);
  });
});

describe('a pin', () => {
  it('is changed at the revision that was read', async () => {
    const digest = `sha256:${'a'.repeat(64)}`;
    answer = ({ method, path }) => {
      if (method === 'PUT') return [409, { code: 'FACTORY_ERROR_CODE_STALE_REVISION', message: 'stale', current_revision: '9' }];
      if (path.includes('/pins')) return { pins: [{ pin_name: 'production', digest, kind: 'IMAGE_PIN_KIND_DEPLOYED', revision: '7' }] };
      return { image_repo_id: 'img_1', namespace_id: 'ns_1', name: 'x', full_name: 'a/x', quota_bytes: 0, used_bytes: 0, created_at: '2026-12-01T00:00:00Z' };
    };
    await open('/repositories/img_1?tab=pins');
    await press('Edit');
    await submit();
    expect(changes()).toEqual([
      ['PUT', '/repositories/img_1/pins/production', { digest, kind: 'IMAGE_PIN_KIND_DEPLOYED', note: '', expected_revision: '7' }],
    ]);
    expect(dialogText()).toContain('Someone else changed this meanwhile');
  });
});

describe('old tags', () => {
  const digest = (c: string) => `sha256:${c.repeat(64)}`;
  const off = { enabled: false };
  let policy: Record<string, unknown>;
  let storage: Record<string, unknown>;
  let previews: (body: Record<string, unknown>) => unknown;
  let apply: () => unknown;
  const twoTags = { total_tags: '2', total_manifests: '1', manifest_bytes: '500', effective_rule: { keep_last_tags: 1 } };

  beforeEach(() => {
    policy = { source: 'RETENTION_POLICY_SOURCE_DEFAULT', effective_rule: off, fort_default: { enabled: false, keep_last_tags: 10, max_age_days: 30 }, revision: '1', fort_default_revision: '4' };
    storage = { live_bytes: '3072', pinned_bytes: '0', unpinned_bytes: '1024' };
    previews = () => ({ ...twoTags });
    apply = () => ({ deleted_tags: '2', deleted_manifests: '1', deleted_manifest_bytes: '500' });
    answer = ({ method, path, body }) => {
      if (path === '/repositories/img_1/storage') return { ...storage, retention_policy: policy };
      if (path === '/repositories/img_1/retention-policy' && method === 'PUT') {
        policy = { ...policy, ...(body as object), effective_rule: (body as { rule?: object }).rule ?? policy.fort_default, custom_rule: (body as { rule?: object }).rule, revision: '2' };
        return policy;
      }
      if (path.endsWith('/retention/preview')) return previews(body as Record<string, unknown>);
      if (path.endsWith('/retention/apply')) return apply();
      return { image_repo_id: 'img_1', namespace_id: 'ns_1', name: 'x', full_name: 'a/x', quota_bytes: 0, used_bytes: 0, created_at: '2026-12-01T00:00:00Z' };
    };
  });
  const custom = (rule: object) => {
    policy = { ...policy, source: 'RETENTION_POLICY_SOURCE_CUSTOM', custom_rule: rule, effective_rule: rule };
  };
  const openTab = () => open('/repositories/img_1?tab=storage');
  const choose = (value: string) => send(el.querySelector('void-radio-group')!, 'void-change', { value });
  const enter = (title: string, value: number | null) => send(row(title).querySelector('void-number-input')!, 'void-change', { value });
  const turn = (checked: boolean) => send(flip(), 'void-change', { checked });

  it('leaves out what is not known, and shows a 0 that is', async () => {
    await openTab();
    const rows = () => [...el.querySelectorAll('dl > div')].map((d) => d.textContent);
    expect(rows()).toEqual(['Total stored3 KiB', 'Pinned0 B', 'Unpinned1 KiB']);
    expect(text()).toContain('Shared layers can count in more than one row.');
    storage = { ...storage, estimated_reclaimable_bytes: '0' };
    unmount(el);
    await openTab();
    expect(rows().at(-1)).toBe('Reclaimable after clean-up0 B');
  });

  it('says what a rule keeps while it is edited', async () => {
    await openTab();
    expect(text()).toContain('Keeps the 10 newest tags and any tag under 30 days old. Auto-delete is off.');
    await choose('custom');
    expect(text()).toContain('Pins and immutable tags stay. Layers clear on clean-up.');
    await enter('Newest tags to keep', 1);
    await enter('Days to keep a tag', null);
    expect(text()).toContain('Keeps the newest tag. Auto-delete is off.');
    await enter('Newest tags to keep', null);
    expect(text()).toContain('No limit set. All tags stay. Auto-delete is off.');
    expect(button('Save rule').disabled).toBe(false);
    await turn(true);
    expect(text()).toContain('Set a limit first');
    expect(button('Save rule').disabled).toBe(true);
    await enter('Days to keep a tag', 36_501);
    expect(button('Save rule').disabled).toBe(true);
    await enter('Days to keep a tag', 1);
    expect(text()).toContain('Keeps tags under 1 day old. Can remove all unpinned tags. Older tags delete automatically.');
    expect(button('Save rule').disabled).toBe(false);
  });

  it('are deleted automatically only after a preview and a confirmation', async () => {
    await openTab();
    await choose('custom');
    await turn(true);
    await enter('Days to keep a tag', null);
    await send(el.querySelector('form')!, 'submit');
    const rule = { enabled: true, keep_last_tags: 10, max_age_days: 0 };
    expect(changes()).toEqual([['POST', '/repositories/img_1/retention/preview', { candidate_rule: rule, page_size: 1 }]]);
    expect(dialog()!.querySelector('void-dialog-title')!.textContent).toBe('Delete 2 tags and 1 manifest?');
    expect(dialogText()).toContain("Keeps the newest tag. Pins and immutable tags stay.Saves the rule and deletes matching tags automatically. This can't be undone.");
    await press('Cancel');
    expect(dialog()).toBe(null);
    expect(changes().length).toBe(1);
    await send(el.querySelector('form')!, 'submit');
    expect(button('Delete 2 tags', dialog()!).getAttribute('color')).toBe('error');
    await submit();
    expect(changes().at(-1)).toEqual(['PUT', '/repositories/img_1/retention-policy', { source: 'RETENTION_POLICY_SOURCE_CUSTOM', rule, expected_revision: '1' }]);
    expect(text()).toContain('Rule savedOld tags will delete automatically.');
    expect(dialog()).toBe(null);
  });

  it('go back to the Fort default as it was read', async () => {
    custom({ enabled: true, keep_last_tags: 5 });
    await openTab();
    await choose('default');
    await send(el.querySelector('form')!, 'submit');
    expect(changes()).toEqual([
      ['PUT', '/repositories/img_1/retention-policy', { source: 'RETENTION_POLICY_SOURCE_DEFAULT', expected_revision: '1', expected_fort_default_revision: '4' }],
    ]);
  });

  it('are previewed with the saved rule, page by page, and deleted once', async () => {
    custom({ keep_last_tags: 1 });
    const all = { ...twoTags, total_tags: '30', preview_token: 'p' };
    const tags = Array.from({ length: 30 }, (_, i) => ({ tag: `t${i}`, digest: digest('b'), updated_at: '2026-01-01T00:00:00Z' }));
    previews = (body) =>
      body.page_token ? { ...all, tags: tags.slice(27), manifests: [{ digest: digest('b'), size_bytes: '500' }] } : { ...all, tags: tags.slice(0, 27), next_page_token: 'n' };
    await openTab();
    await enter('Newest tags to keep', 3);
    expect(button('Preview').disabled).toBe(true);
    expect(text()).toContain('Save or discard your changes before previewing.');
    await press('Discard changes');
    expect(button('Preview').disabled).toBe(false);
    await press('Preview');
    expect(changes()).toEqual([['POST', '/repositories/img_1/retention/preview', { page_size: 200 }]]);
    expect(text()).toContain('30 tags and 1 manifest to delete');
    const names = () => [...el.querySelectorAll('tbody tr')].map((r) => r.querySelector('td')!.textContent);
    expect(names().length).toBe(25);
    expect(text()).toContain('1–25 of 30');
    expect(button('Previous').disabled).toBe(true);
    await press('Next');
    expect(changes().at(-1)![2]).toEqual({ page_token: 'n', page_size: 200 });
    expect(names()).toEqual(['t25', 't26', 't27', 't28', 't29']);
    expect(text()).toContain('26–30 of 30');
    expect(button('Next').disabled).toBe(true);
    await press('Previous');
    expect(names()[0]).toBe('t0');
    await send(el.querySelector('void-segmented-control')!, 'void-change', { value: 'manifests' });
    expect(names()).toEqual(['sha256:bbbbbbbbbbbb…']);
    expect(text()).toContain('500 B');
    expect(changes().length).toBe(2); // the rest was there

    await press('Delete tags');
    let tries = 0;
    apply = () => (++tries === 1 ? [503, { message: 'busy' }] : { deleted_tags: '1', deleted_manifests: '1', skipped_tags_total: '1', skipped_tags: ['two'] });
    await submit();
    expect(dialogText()).toContain('busy');
    await submit();
    const [first, second] = changes().slice(-2);
    expect(first).toEqual(second); // with the same key, so that it happens once
    expect(first![2]).toMatchObject({ preview_token: 'p', confirm: true });
    expect(text()).toContain('Deleted 1 tag and 1 manifest');
    expect(text()).toContain('Freed 0 B of manifests. Unused layers clear on clean-up. Skipped 1 tag already gone or still needed: two.');
  });

  it('stay when something changed since the preview, or nothing qualifies', async () => {
    custom({ keep_last_tags: 1 });
    await openTab();
    await press('Preview');
    await press('Delete tags');
    apply = () => [409, { code: 'FACTORY_ERROR_CODE_STALE_REVISION', message: 'stale', field: 'preview_token' }];
    await submit();
    expect(dialogText()).toContain('Things changed since your preview. Close this and run Preview again.');
    await press('Cancel');
    previews = () => ({});
    await press('Preview');
    expect(text()).toContain('Nothing to delete');
    expect(text()).toContain('No tags or manifests match the saved rule.');
    expect(() => button('Delete tags')).toThrow();
  });

  it('have a default for the Fort, turned on only after a question', async () => {
    const before = answer;
    const plain = { storage_mode: 'local', encrypt_remote_blobs: false, replication_concurrency: 4, hydration_concurrency: 4, replication_stall_age_seconds: 1800 };
    answer = (call) => (call.path === '/storage/status' ? now : call.path === '/settings' ? plain : call.path === '/retention-policy' ? { rule: {}, revision: '3' } : before(call));
    await open('/storage');
    const on = row('Delete old tags automatically').querySelector('void-switch')!;
    await send(on, 'void-change', { checked: true });
    expect(button('Save default').disabled).toBe(true);
    await enter('Newest tags to keep', 5);
    await send(button('Save default').closest('form')!, 'submit');
    expect(changes()).toEqual([]);
    expect(dialog()!.querySelector('void-dialog-title')!.textContent).toBe('Auto-delete old tags across default repositories?');
    expect(dialogText()).toContain("Keeps the 5 newest tags. Applies to every repository using the Fort default.Pins and immutable tags stay. This can't be undone.");
    expect(button('Turn on', dialog()!).getAttribute('color')).toBe('error');
    await submit();
    expect(changes()).toEqual([['PUT', '/retention-policy', { rule: { enabled: true, keep_last_tags: 5, max_age_days: 0 }, expected_revision: '3' }]]);
  });
});

describe('the principal of a grant', () => {
  it('is found by the name of a key', async () => {
    answer = ({ path }) => (path.startsWith('/api-keys') ? { api_keys: [{ key_id: 'k', name: 'robot', principal: 'key:key_f02f7cb8-1111' }] } : {});
    await open('/grants');
    await press('New grant');
    await type('Principal', 'rob');
    await vi.advanceTimersByTimeAsync(300);
    const box = field('Principal').querySelector('void-combobox')!;
    expect(calls.at(-1)!.path).toContain('q=rob');
    expect([...box.querySelectorAll('void-option')].map((o) => [o.getAttribute('value'), o.textContent])).toEqual([['key:key_f02f7cb8-1111', 'robot (key:key_f02f7cb8…)']]);
    await type('Principal', 'user:kim');
    const before = calls.length;
    await vi.advanceTimersByTimeAsync(300);
    expect(calls.length).toBe(before); // only keys can be searched for
  });
});

describe('the layout', () => {
  const digest = `sha256:${'a'.repeat(64)}`;
  const created_at = '2026-12-01T00:00:00Z';
  const namespace = { namespace_id: 'ns_1', slug: 'team', quota_bytes: 0, used_bytes: 0, created_at };
  const repository = { image_repo_id: 'img_1', namespace_id: 'ns_1', name: 'api', full_name: 'team/api', quota_bytes: 0, used_bytes: 0, created_at };
  const tag = (name: string, more: object = {}) => ({ name, digest, pull_ref: `factory/team/api:${name}`, ...more });
  const pin = (pin_name: string) => ({ pin_name, digest, kind: 'IMAGE_PIN_KIND_DEPLOYED', revision: '1' });
  let image: { tags: object[]; pins: object[] };

  beforeEach(() => {
    image = { tags: [tag('v1', { protected: true }), tag('v1.2'), tag('v1.2.3', { protected: true }), tag('latest', { protected: true })], pins: [pin('production')] };
    const usual = answer;
    answer = (call) => {
      const path = call.path.split('?')[0]!;
      if (path === '/namespaces') return { namespaces: [namespace] };
      if (path === '/namespaces/ns_1') return namespace;
      if (path === '/namespaces/ns_1/repositories') return { repositories: [repository] };
      if (path === '/repositories/img_1') return repository;
      if (path === '/repositories/img_1/pins') return { pins: [pin('production')] };
      if (path === '/repositories/img_1/tag-policy') return { immutable_patterns: ['v*'], revision: '1' };
      if (path === '/repositories/img_1/storage') return { live_bytes: '1', retention_policy: { source: 'RETENTION_POLICY_SOURCE_DEFAULT', effective_rule: {}, fort_default: {}, revision: '1' } };
      if (path === '/retention-policy') return { rule: {}, revision: '1' };
      if (path.startsWith('/repositories/img_1/')) return { images: [{ digest, size_bytes: '1', ...image }], manifests: [{ digest, size_bytes: '1', ...image }] };
      if (path === '/grants') {
        return { grants: [{ grant_id: 'gr_1', principal: 'user:kim', capability: 'registry:pin', namespace_id: 'ns_1', pin_prefix: 'a.', created_by: 'user:admin', created_at }] };
      }
      if (path === '/api-keys') return { api_keys: [{ key_id: 'k', name: 'ci', principal: 'key:key_1', created_by: 'user:admin', created_at }] };
      if (path === '/gc') return { mode: 'GC_MODE_DRY_RUN', unreferenced_blobs: '1' };
      return usual(call);
    };
  });

  const words = (e: Element) => e.textContent!.replace(/\s+/g, ' ').trim();
  const links = () => [...el.querySelectorAll('void-nav-links > a')];
  const tabs = () => el.querySelector('void-tabs') as HTMLElement & { value: string };
  const items = () => [...el.querySelectorAll('void-dropdown-menu-item')];
  const menuButton = () => el.querySelector('void-dropdown-menu-trigger > void-button[aria-label="More actions"]');
  const choose = (name: string) => send(items().find((i) => words(i) === name)!, 'void-select', { value: '' });

  it('TestDesignGuideFullWidthPageAndStorageStateElement', async () => {
    now = status({ stalled: true });
    await open('/storage');
    expect(el.querySelector('void-page')!.getAttribute('width')).toBe('full');
    const stalled = [...el.querySelectorAll('void-state')].filter((s) => s.textContent === 'Replication stalled');
    expect(stalled.map((s) => s.getAttribute('color'))).toEqual(['error']);
    expect([...el.querySelectorAll('void-badge')].map((b) => b.textContent)).not.toContain('Replication stalled');
  });

  it('TestAppUsesLeftSidebarShellWithFourNavLinksAndOutlineIcons', async () => {
    const outline = (within: Element) => {
      const drawn = [...within.querySelectorAll('svg')];
      expect(drawn, words(within)).toHaveLength(1);
      const attributes = ['aria-hidden', 'fill', 'stroke', 'stroke-width'].map((name) => drawn[0]!.getAttribute(name));
      expect(attributes).toEqual(['true', 'none', 'currentColor', 'var(--void-icon-stroke-width)']);
      return drawn[0]!.innerHTML;
    };
    const current = () => links().filter((a) => a.getAttribute('aria-current') === 'page').map(words);
    for (const [route, section] of [
      ['', 'Registry'],
      ['/namespaces/ns_1', 'Registry'],
      ['/repositories/img_1', 'Registry'],
      ['/grants', 'Access'],
      ['/keys', 'Access'],
      ['/cleanup', 'Clean up'],
      ['/storage', 'Storage'],
    ] as const) {
      unmount(el);
      await open(route);
      expect(current(), route).toEqual([section]);
    }

    const shell = el.querySelector(':scope > void-shell[nav="side"]')!;
    expect([...shell.children].map((e) => e.localName)).toEqual(['void-sidebar', 'main']);
    const brand = shell.querySelector(':scope > void-sidebar > void-brand')!;
    expect(words(brand)).toBe('Container Images');
    const list = shell.querySelector(':scope > void-sidebar > nav[aria-label="Container Images"] > void-nav-links')!;
    expect([...list.children]).toEqual(links());
    expect(links().map(words)).toEqual(['Registry', 'Access', 'Clean up', 'Storage']);
    expect(new Set([brand, ...links()].map(outline)).size).toBe(5); // each its own
    expect(shell.querySelector(':scope > main > void-page')!.getAttribute('width')).toBe('full');
    // The brand and the heading of the view stand in for the old head and row.
    expect(el.querySelector('void-page-head, void-page nav, void-scroll-area > void-nav-links')).toBeNull();

    links()[1]!.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }));
    await settle();
    expect(current()).toEqual(['Access']);
    expect(window.location.pathname).toBe('/forts/home/factory/grants');
  });

  it('TestTopNavHasAtMostFourLinksAndRoutesGrantsAndKeys', async () => {
    await open('/grants');
    expect(links().map(words)).toEqual(['Registry', 'Access', 'Clean up', 'Storage']);
    const current = () => links().filter((a) => a.getAttribute('aria-current') === 'page').map(words);
    expect(current()).toEqual(['Access']);
    expect(tabs().getAttribute('variant')).toBe('underline');
    expect([...tabs().querySelectorAll('void-tabs-trigger')].map(words)).toEqual(['Grants', 'API keys']);
    expect(tabs().value).toBe('grants');
    expect(button('New grant')).toBeTruthy();
    expect(() => button('New API key')).toThrow();

    await send(tabs(), 'void-change', { value: 'keys' });
    expect(window.location.pathname).toBe('/forts/home/factory/keys');
    expect(tabs().value).toBe('keys');
    expect(current()).toEqual(['Access']);
    expect(button('New API key')).toBeTruthy();
    expect(() => button('New grant')).toThrow();
    await send(tabs(), 'void-change', { value: 'grants' });
    expect(window.location.pathname).toBe('/forts/home/factory/grants');
    expect(button('New grant')).toBeTruthy();

    unmount(el);
    await open('/keys');
    expect(current()).toEqual(['Access']);
    expect(tabs().value).toBe('keys');
    expect(button('New API key')).toBeTruthy();
  });

  it('TestActionRowsRespectFourControlLimitAndOverflowMenu', async () => {
    const check = (route: string) => {
      const rows = [...el.querySelectorAll('void-actions, void-nav-links, void-tabs-list')];
      expect(rows.length, route).toBeGreaterThan(1);
      for (const r of rows) expect(r.children.length, `${route}: ${words(r)}`).toBeLessThanOrEqual(4);
    };
    const views: [string, string][] = [
      ['', 'New namespace'],
      ['/namespaces/ns_1', 'New repository'],
      ['/repositories/img_1', 'Pin'],
      ['/repositories/img_1?tab=pins', 'New pin'],
      ['/repositories/img_1?tab=policy', 'Save patterns'],
      ['/repositories/img_1?tab=storage', 'Save rule'],
      ['/grants', 'Rotate'],
      ['/keys', 'Revoke'],
      ['/cleanup', 'Dry run'],
      ['/storage', 'Save settings'],
    ];
    for (const [route, shows] of views) {
      await open(route);
      expect(button(shows), route).toBeTruthy(); // it is there, and not an error
      check(route);
      unmount(el);
    }

    await open('/namespaces/ns_1');
    expect(menuButton()).not.toBeNull();
    expect(menuButton()!.querySelector('svg')).not.toBeNull();
    expect(items().map(words)).toEqual(['Rename or change quota', 'Delete']);
    expect(items().at(-1)!.hasAttribute('destructive')).toBe(true);
    await choose('Rename or change quota');
    expect(dialogText()).toContain('Change the namespace');
    await press('Cancel');
    await choose('Delete');
    expect(dialogText()).toContain('Delete team?');
    unmount(el);

    await open('/repositories/img_1');
    expect(button('Rename or change quota')).toBeTruthy();
    expect(menuButton()).not.toBeNull();
    expect(menuButton()!.querySelector('svg')).not.toBeNull();
    expect(items().map(words)).toEqual(['Delete']);
    expect(items().at(-1)!.hasAttribute('destructive')).toBe(true);
    await choose('Delete');
    expect(dialogText()).toContain('Delete team/api?');
  });

  it('TestImageBadgesCollapseAfterThreeIntoOverflow', async () => {
    await open('/repositories/img_1');
    const cell = () => el.querySelector('tbody td')!;
    const inline = () => [...cell().querySelectorAll('void-actions > void-badge')].map(words);
    const rest = () => [...cell().querySelectorAll('void-popover-content void-badge')].map(words);
    expect(inline()).toEqual(['v1 (immutable)', 'v1.2', 'v1.2.3 (immutable)']);
    const more = cell().querySelector('void-popover-trigger > void-button')!;
    expect(words(more)).toBe('+2 more');
    expect(more.getAttribute('aria-label')).toBe('Show 2 more tags and pins');
    expect(rest()).toEqual(['latest (immutable)', 'Deployed pin: production']);
    unmount(el);

    image = { tags: [tag('v1'), tag('v2'), tag('v3')], pins: [pin('production')] };
    await open('/repositories/img_1');
    const one = cell().querySelector('void-popover-trigger > void-button')!;
    expect(words(one)).toBe('+1 more');
    expect(one.getAttribute('aria-label')).toBe('Show 1 more tag or pin');
    expect(rest()).toEqual(['Deployed pin: production']);
    unmount(el);

    image = { tags: [tag('v1'), tag('v2')], pins: [pin('production')] };
    await open('/repositories/img_1');
    expect(inline()).toEqual(['v1', 'v2', 'Deployed pin: production']);
    expect(cell().querySelector('void-popover')).toBeNull();
  });
});

describe('the used storage', () => {
  it('TestQuotaUsageRendersProgressBarsWithColorThresholds', async () => {
    const GiB = 1024 ** 3;
    const created_at = '2026-12-01T00:00:00Z';
    // One of each: used, quota, the text of the cell, the percentage and the color.
    const cases: [number | undefined, number, string, string?, string?][] = [
      [5 * GiB, 20 * GiB, '5 GiB of 20 GiB', '25%', 'default'],
      [749, 1000, '749 B of 1000 B', '75%', 'default'], // the share counts, not how it is rounded
      [15 * GiB, 20 * GiB, '15 GiB of 20 GiB', '75%', 'warning'],
      [899, 1000, '899 B of 1000 B', '90%', 'warning'],
      [18 * GiB, 20 * GiB, '18 GiB of 20 GiB', '90%', 'error'],
      [30 * GiB, 20 * GiB, '30 GiB of 20 GiB', '150%', 'error'],
      [0, 20 * GiB, '0 B of 20 GiB', '0%', 'default'],
      [612 * 1024 ** 2, 0, '612 MiB (default quota)'],
      [undefined, 20 * GiB, ''],
    ];
    const of = (n: number) => ({ used_bytes: cases[n]![0], quota_bytes: cases[n]![1], created_at });
    const namespace = (n: number) => ({ namespace_id: `ns_${n}`, slug: `team-${n}`, ...of(n) });
    const repository = (n: number) => ({ image_repo_id: `img_${n}`, namespace_id: 'ns_0', name: `api-${n}`, full_name: `team-0/api-${n}`, ...of(n) });
    const all = [...cases.keys()];
    answer = ({ path }) => {
      const [, one, n, sub] = /^\/(namespaces|repositories)\/\w+_(\d+)(\/\w+)?/.exec(path) ?? [];
      if (sub === '/repositories') return { repositories: all.map(repository) };
      if (sub) return {};
      if (one) return one === 'namespaces' ? namespace(Number(n)) : repository(Number(n));
      return { namespaces: all.map(namespace) };
    };
    const words = (e: Element) => e.textContent!.replace(/\s+/g, ' ').trim();
    const check = (within: Element, n: number, where: string) => {
      const [used, quota, amount, percent, color] = cases[n]!;
      const bars = [...within.querySelectorAll('void-progress')] as (HTMLElement & { value: number; max: number })[];
      if (!percent) return expect(bars, where).toHaveLength(0);
      expect(bars, where).toHaveLength(1);
      expect({ value: bars[0]!.value, max: bars[0]!.max }, where).toEqual({ value: Math.min(used!, quota), max: quota });
      expect(bars[0]!.getAttribute('color'), where).toBe(color);
      expect(bars[0]!.getAttribute('aria-label'), where).toBe(`Storage used: ${amount} (${percent})`);
    };

    for (const [route, column] of [
      ['', 2],
      ['/namespaces/ns_0', 1],
    ] as const) {
      await open(route);
      const rows = [...el.querySelectorAll('tbody tr')];
      expect(rows).toHaveLength(cases.length);
      rows.forEach((r, n) => {
        const cell = r.children[column]!;
        const [, , amount, percent] = cases[n]!;
        expect([...cell.querySelectorAll('span')].map(words), route).toEqual(percent ? [amount, percent] : []);
        if (!percent) expect(words(cell), route).toBe(amount);
        check(cell, n, `${route} ${n}`);
      });
      unmount(el);
    }

    for (const kind of ['/namespaces/ns_', '/repositories/img_']) {
      for (const n of all) {
        await open(`${kind}${n}`);
        const head = el.querySelector('void-section-head > p')!;
        const [used, quota, amount, percent] = cases[n]!;
        expect(words(head)).toBe(used === undefined ? '' : quota ? `${amount} used (${percent})` : '612 MiB used (default quota)');
        check(head, n, `${kind}${n}`);
        unmount(el);
      }
    }
  });
});

describe('the quick view of a namespace', () => {
  const GiB = 1024 ** 3;
  const created_at = '2026-12-01T00:00:00Z';
  const namespace = (n: number) => ({ namespace_id: `ns_${n}`, slug: `team-${n}`, quota_bytes: 10 * GiB, used_bytes: 0, created_at });
  const repository = (n: number) => ({ image_repo_id: `img_${n}`, namespace_id: 'ns_1', name: `api-${n}`, full_name: `team-1/api-${n}`, quota_bytes: 4 * GiB, used_bytes: GiB, created_at });
  let repositories: Record<string, unknown>;
  let used: number;

  beforeEach(() => {
    used = 3 * GiB; // two of the repositories are on the first page
    repositories = { ns_1: { repositories: [repository(1), repository(2)], next_page_token: 'more' }, ns_2: {}, ns_3: {} };
    const usual = answer;
    answer = (call) => {
      const path = call.path.split('?')[0]!;
      if (path === '/namespaces') return { namespaces: [{ ...namespace(1), project_id: 'prj_1', used_bytes: used }, namespace(2), namespace(3)] };
      const of = /^\/namespaces\/(\w+)\/repositories$/.exec(path)?.[1];
      if (of && call.method === 'POST') return [201, repository(9)];
      return of ? repositories[of] : usual(call);
    };
  });

  const words = (e: Element) => e.textContent!.replace(/\s+/g, ' ').trim();
  const asked = () => calls.filter((c) => c.method === 'GET' && /\/namespaces\/.*\/repositories/.test(c.path)).map((c) => c.path);
  const toggle = (label: string) => {
    const found = el.querySelector(`void-button[aria-label="${label}"]`);
    if (!found) throw new Error(`no toggle ${label}`);
    return found;
  };
  const flipRow = (label: string) => send(toggle(label), 'void-click');
  const view = (id: string) => el.querySelector(`#quick-view-${id}`);
  const link = (within: Element, name: string) => [...within.querySelectorAll('a')].find((a) => words(a) === name)?.getAttribute('href');
  const fourAtMost = () => {
    for (const r of el.querySelectorAll('void-actions, void-nav-links, void-tabs-list')) expect(r.children.length, words(r)).toBeLessThanOrEqual(4);
  };

  it('TestNamespaceRowExpandsInlineQuickViewLazilyAndRespectsFourControlLimit', async () => {
    await open('');
    expect(el.querySelectorAll('tbody tr')).toHaveLength(3);
    expect(asked()).toEqual([]);
    expect(toggle('Expand team-1').getAttribute('aria-expanded')).toBe('false');
    fourAtMost();

    await flipRow('Expand team-1');
    expect(asked()).toEqual(['/namespaces/ns_1/repositories?page_size=10']);
    expect(toggle('Collapse team-1').getAttribute('aria-expanded')).toBe('true');
    expect(toggle('Collapse team-1').getAttribute('aria-controls')).toBe('quick-view-ns_1');
    const quick = view('ns_1')!;
    // It starts with the repositories: the row above has the rest already.
    expect(words(quick)).toMatch(/^Repositories/);
    expect(quick.querySelector('dl')).toBeNull();
    expect(words(quick)).not.toMatch(/ns_1|prj_1|of 10 GiB/);
    expect(words(quick.querySelector('h3')!)).toBe('Repositories');
    expect(link(quick, 'api-1')).toBe('/forts/home/factory/repositories/img_1');
    expect(link(quick, 'api-2')).toBe('/forts/home/factory/repositories/img_2');
    expect([...quick.querySelectorAll('td td void-progress')].map((b) => b.getAttribute('aria-label'))).toEqual(
      Array(2).fill('Storage used: 1 GiB of 4 GiB (25%)'),
    );
    expect(link(quick, 'Open namespace')).toBe('/forts/home/factory/namespaces/ns_1');
    expect(link(quick, 'View all repositories')).toBe('/forts/home/factory/namespaces/ns_1');
    expect(button('New repository', quick)).toBeTruthy();
    fourAtMost();

    await flipRow('Expand team-2');
    expect(words(view('ns_2')!)).toContain('No repositories yet.');
    expect(link(view('ns_2')!, 'View all repositories')).toBeUndefined();
    expect(view('ns_1')).not.toBeNull(); // more than one can be open
    fourAtMost();

    await flipRow('Collapse team-1');
    expect(view('ns_1')).toBeNull();
    expect(toggle('Expand team-1').getAttribute('aria-expanded')).toBe('false');
    expect(asked()).toHaveLength(2);
  });

  it('is up to date, and still open, once a repository is made in it', async () => {
    await open('');
    await flipRow('Expand team-1');
    const before = toggle('Collapse team-1');
    await press('New repository', view('ns_1')!);
    expect(dialogText()).toContain('New repository in team-1');
    await type('Name', 'api-9');
    repositories.ns_1 = { repositories: [repository(1), repository(9)] };
    used = 5 * GiB;
    await submit();
    expect(changes()).toEqual([['POST', '/namespaces/ns_1/repositories', { name: 'api-9', quota_bytes: 0, idempotency_key: expect.any(String) }]]);
    expect(dialog()).toBeNull();
    expect(link(view('ns_1')!, 'api-9')).toBe('/forts/home/factory/repositories/img_9');
    expect(words(before.closest('tr')!)).toContain('5 GiB of 10 GiB');
    expect(toggle('Collapse team-1')).toBe(before); // the same row, so the focus stays
  });

  it('TestNamespacesTableSortingKeepsExpandedQuickViewPaired', async () => {
    const usual = answer;
    const unsorted = [
      { ...namespace(2), used_bytes: 5 * GiB },
      { ...namespace(10), used_bytes: 9 * GiB, project_id: 'prj_b', created_at: '2026-12-03T00:00:00Z' },
      { ...namespace(1), used_bytes: GiB, project_id: 'prj_a', created_at: '2026-12-02T00:00:00Z' },
    ];
    answer = (call) => (call.path.split('?')[0] === '/namespaces' ? { namespaces: unsorted } : usual(call));
    await open('');
    const table = el.querySelector('void-table[aria-label="Namespaces"]')!;
    const rows = () => [...table.querySelectorAll(':scope > table > tbody > tr')].map((r) => r.id || words(r.querySelector('a')!));
    const sort = (column: string, direction: string) => send(table, 'void-sort', { column, direction });
    const state = () => [table.getAttribute('sort'), table.getAttribute('sort-direction')];

    // Voidable makes the buttons and arrows, and leaves the rows to this page.
    expect(table.hasAttribute('manual')).toBe(true);
    expect([...table.querySelectorAll('th')].map((h) => [h.dataset.key, h.dataset.sort])).toEqual([
      ['name', ''],
      ['project', ''],
      ['used', 'number'],
      ['created', 'date'],
    ]);
    expect([...table.querySelectorAll('td[data-sort-value]')].slice(0, 2).map((c) => c.getAttribute('data-sort-value'))).toEqual([String(5 * GiB), created_at]);

    await flipRow('Expand team-1');
    const opened = view('ns_1');
    expect(rows()).toEqual(['team-2', 'team-10', 'team-1', 'quick-view-ns_1']);

    await sort('used', 'descending');
    expect(rows()).toEqual(['team-10', 'team-2', 'team-1', 'quick-view-ns_1']);
    expect(state()).toEqual(['used', 'descending']);
    await sort('name', 'ascending');
    expect(rows()).toEqual(['team-1', 'quick-view-ns_1', 'team-2', 'team-10']);
    expect(state()).toEqual(['name', 'ascending']);
    await sort('created', 'descending');
    expect(rows()).toEqual(['team-10', 'team-1', 'quick-view-ns_1', 'team-2']);
    // Without a project comes last, whichever way.
    await sort('project', 'ascending');
    expect(rows()).toEqual(['team-1', 'quick-view-ns_1', 'team-10', 'team-2']);
    await sort('project', 'descending');
    expect(rows()).toEqual(['team-10', 'team-1', 'quick-view-ns_1', 'team-2']);
    await sort('project', 'none');
    expect(rows()).toEqual(['team-2', 'team-10', 'team-1', 'quick-view-ns_1']);
    expect(state()).toEqual([null, null]);

    expect(view('ns_1')).toBe(opened); // moved, not made again
    expect(asked()).toHaveLength(1);
  });

  it('has names that are links without an underline, apart from the button, and exact values in the code type', async () => {
    const usual = answer;
    answer = (call) => (call.path === '/namespaces/ns_1' ? namespace(1) : usual(call));
    await open('');
    await flipRow('Expand team-1');
    const plain = (within: Element, name: string) => [...within.querySelectorAll('void-row-text > a')].some((a) => words(a) === name);
    expect(plain(el, 'team-1')).toBe(true);
    expect(toggle('Collapse team-1').closest('void-row-text')).toBeNull();
    expect(toggle('Collapse team-1').parentElement!.matches('void-cluster[gap="tight"]')).toBe(true);
    expect(plain(view('ns_1')!, 'api-1')).toBe(true);
    expect(view('ns_1')!.querySelector('void-table')!.hasAttribute('hoverable')).toBe(true);
    const row = toggle('Collapse team-1').closest('tr')!;
    expect(words(row.children[1]!.querySelector('[data-void-type="code"]')!)).toBe('prj_1');
    expect(row.children[3]!.querySelector('[data-void-type="code"]')).not.toBeNull();
    unmount(el);

    await open('/namespaces/ns_1');
    expect(plain(el, 'api-1')).toBe(true);
    expect(words(el.querySelector('void-section-head [data-void-type="code"]')!)).toBe('ns_1');
  });

  it('leaves no room for the head of its table when that stacks', async () => {
    await open('');
    await flipRow('Expand team-1');
    // jsdom has no layout. On a phone the outer table gives this row a padding and a line.
    const { paddingBlock, borderBlockEnd } = view('ns_1')!.querySelector<HTMLElement>('thead tr')!.style;
    expect([paddingBlock, borderBlockEnd].map((v) => parseFloat(v))).toEqual([0, 0]);
  });

  it('can be asked for again when that fails', async () => {
    repositories.ns_1 = [503, { message: 'busy' }];
    await open('');
    await flipRow('Expand team-1');
    expect(words(view('ns_1')!)).toContain("Couldn't load repositories.");
    expect(words(view('ns_1')!)).not.toContain('No repositories yet.');
    repositories.ns_1 = { repositories: [repository(1)] };
    await press('Try again', view('ns_1')!);
    expect(words(view('ns_1')!)).not.toContain("Couldn't load repositories.");
    expect(link(view('ns_1')!, 'api-1')).toBeTruthy();
  });

  it('leaves the ID of a namespace to its own page', async () => {
    const usual = answer;
    answer = (call) => (call.path === '/namespaces/ns_1' ? namespace(1) : usual(call));
    await open('/namespaces/ns_1');
    expect(words(el.querySelector('void-section-head')!)).toContain('Namespace ID: ns_1');
  });

  it('has the main action beside the search, as tall as it, in the accent colour', async () => {
    await open('');
    const search = el.querySelector('void-input[type="search"]')!;
    const create = button('New namespace');
    expect(create.parentElement!.contains(search)).toBe(true);
    expect(create.closest('void-section-head')).toBeNull();
    expect(create.getAttribute('size')).toBe('md');
    expect(create.getAttribute('variant')).toBe('filled');
    expect(create.getAttribute('color')).toBe('default');
    // Its label is in the middle: void-actions centres it, and its line has room for the letters.
    expect(create.parentElement!.matches('void-actions')).toBe(true);
    expect(create.parentElement!.style.getPropertyValue('--void-leading-tight')).toBe('var(--void-leading-normal)');
  });

  it('has an overview above it, without what only an admin may know', async () => {
    const figures = () => [...el.querySelectorAll('void-figure')].map(words);
    await open('');
    expect(figures()).toEqual(['Namespaces3', 'Storage used30 GiB']);
    unmount(el);

    const usual = answer;
    answer = (call) => (call.path === '/storage/status' ? [403, { message: 'only a service admin may do this' }] : usual(call));
    await open('');
    expect(figures()).toEqual(['Namespaces3']);
    expect(el.querySelector('void-alert')).toBeNull();
  });
});

describe('what is missing', () => {
  it('TestNoEmDashesInMissingTableValuesOrCopy', async () => {
    const created_at = '2026-12-01T00:00:00Z';
    const made = { key_id: 'k', name: 'robot', principal: 'key:k', created_by: 'user:admin', created_at };
    answer = ({ method, path }) => {
      if (path.startsWith('/namespaces')) return { namespaces: [{ namespace_id: 'ns_1', slug: 'library', created_at }] };
      if (path.startsWith('/grants')) {
        return { grants: [{ grant_id: 'gr_1', principal: 'user:kim', capability: 'registry:gc', created_by: 'user:admin', created_at }] };
      }
      if (path.startsWith('/api-keys')) return method === 'POST' ? [201, { ...made, key: 'secret' }] : { api_keys: [made] };
      return {};
    };
    const cells = () => [...el.querySelector('tbody tr')!.children];

    await open('');
    expect(text()).toContain('library');
    // Without so much as an element, so that a table that stacks can leave them out.
    for (const cell of [cells()[1]!, cells()[2]!]) {
      expect(cell.textContent).toBe('');
      expect(cell.childElementCount).toBe(0);
    }
    expect(text()).not.toContain('—');
    unmount(el);

    await open('/grants');
    expect(text()).toContain('user:kim');
    expect(cells()[3]!.textContent).toBe('');
    expect(text()).not.toContain('—');
    unmount(el);

    await open('/keys');
    await press('New API key');
    await type('Name', 'robot');
    await submit();
    expect(el.querySelector('void-alert-title')!.textContent).toBe('robot created. Copy the key now');
    expect(text()).not.toContain('—');
  });
});

describe('the Voidable packages', () => {
  it('TestVoidableVersionPinnedExact0950AndFieldHelpersUseChildElement', async () => {
    // Scope shares one copy of the components, so every remote pins the same one.
    const { dependencies, devDependencies } = packageJSON;
    expect({ ...dependencies, ...devDependencies }).toMatchObject({ '@voidable/ui': '0.95.0', '@voidable/theme': '0.95.0', '@voidable/cli': '0.95.0' });

    const helper = (label: string) => [...field(label).querySelectorAll(':scope > void-field-helper')].map((h) => h.textContent);
    const none = () => expect(el.querySelector('void-field[helper]')).toBeNull();
    answer = ({ path }) => {
      if (path === '/repositories/img_1') return { image_repo_id: 'img_1', namespace_id: 'ns_1', name: 'api' };
      if (path === '/namespaces/ns_1') return { namespace_id: 'ns_1', slug: 'team' };
      if (path.endsWith('/tag-policy')) return { immutable_patterns: ['v*'], revision: '1', updated_at: '2026-12-01T00:00:00Z' };
      return {};
    };

    await open('');
    await press('New namespace');
    expect(helper('Name')).toEqual(['Lowercase letters, digits, and hyphens. Forms the first part of every image address.']);
    none();

    unmount(el);
    await open('/grants');
    await press('New grant');
    expect(helper('Principal')).toEqual(['The name of an API key, or user:<sub>, mtls:<name> or project:<id>.']);
    expect(helper('Repository')).toEqual(['Choose its namespace first.']);
    expect(helper('Namespace')).toEqual([]); // no empty one
    none();
  });
});
