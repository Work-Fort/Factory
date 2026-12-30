// SPDX-License-Identifier: Apache-2.0
// The address of what is shown: only the view and what is chosen in it.

export const REPOSITORY_TABS = ['images', 'pins', 'policy', 'storage'] as const;
export type RepositoryTab = (typeof REPOSITORY_TABS)[number];

export type AccessTab = 'grants' | 'keys';

export type Place =
  | { view: 'registry' }
  | { view: 'namespace'; id: string }
  | { view: 'repository'; id: string; tab: RepositoryTab }
  | { view: AccessTab }
  | { view: 'cleanup' }
  | { view: 'storage' };

const SINGLE = ['grants', 'keys', 'cleanup', 'storage'] as const;

/** Whatever isn't an address of the UI shows its start. */
export function parsePlace(route: string | undefined): Place {
  const url = new URL(route || '/', 'http://ui');
  const [, rest = ''] = /^(?:\/forts\/[^/]+)?\/factory(?:\/(.*))?$/.exec(url.pathname) ?? [];
  const [view = '', id = ''] = rest.split('/');
  const single = SINGLE.find((v) => v === view);
  if (single) return { view: single };
  let name: string;
  try {
    name = decodeURIComponent(id);
  } catch {
    return { view: 'registry' };
  }
  if (name && view === 'namespaces') return { view: 'namespace', id: name };
  if (name && view === 'repositories') {
    const tab = url.searchParams.get('tab');
    return { view: 'repository', id: name, tab: REPOSITORY_TABS.find((t) => t === tab) ?? 'images' };
  }
  return { view: 'registry' };
}

export function placeHref(fort: string | undefined, place: Place): string {
  const base = `${fort ? `/forts/${encodeURIComponent(fort)}` : ''}/factory`;
  switch (place.view) {
    case 'registry':
      return base;
    case 'namespace':
      return `${base}/namespaces/${encodeURIComponent(place.id)}`;
    case 'repository':
      return `${base}/repositories/${encodeURIComponent(place.id)}${place.tab === 'images' ? '' : `?tab=${place.tab}`}`;
    default:
      return `${base}/${place.view}`;
  }
}
