// SPDX-License-Identifier: Apache-2.0
import { createEffect, createSignal, Match, onCleanup, Switch } from 'solid-js';
import { Access } from './access';
import { Cleanup } from './cleanup';
import type { Client } from './client';
import { Link, NavContext, type Nav } from './nav';
import { NamespaceView, Namespaces } from './registry';
import { RepositoryView } from './repository';
import { parsePlace, placeHref, type Place } from './route';
import { Storage } from './storage';

/** The icons of the sidebar, drawn on a grid of 24 as outlines. */
const icons = {
  factory:
    'M7.5 4.3l9 5.1M21 8a2 2 0 0 0-1-1.7l-7-4a2 2 0 0 0-2 0l-7 4A2 2 0 0 0 3 8v8a2 2 0 0 0 1 1.7l7 4a2 2 0 0 0 2 0l7-4a2 2 0 0 0 1-1.7ZM3.3 7l8.7 5 8.7-5M12 22V12',
  registry: 'M12 3l9 4.5-9 4.5-9-4.5ZM3 12l9 4.5 9-4.5M3 16.5l9 4.5 9-4.5',
  access: 'M15.5 2a6.5 6.5 0 1 1-2.3 12.6L11 17H9v2H7v2H3v-4l6.4-6.4A6.5 6.5 0 0 1 15.5 2ZM16.5 7.5h.01',
  cleanup: 'M3 6h18M8 6V4a1 1 0 0 1 1-1h6a1 1 0 0 1 1 1v2M19 6l-1 14a1 1 0 0 1-1 1H7a1 1 0 0 1-1-1L5 6M10 11v6M14 11v6',
  storage: 'M22 12H2M5.5 5.1L2 12v6a2 2 0 0 0 2 2h16a2 2 0 0 0 2-2v-6l-3.5-6.9A2 2 0 0 0 16.8 4H7.2a2 2 0 0 0-1.7 1.1ZM6 16h.01M10 16h.01',
};

function Icon(props: { name: keyof typeof icons }) {
  return (
    <svg
      aria-hidden="true"
      viewBox="0 0 24 24"
      width="16"
      height="16"
      fill="none"
      stroke="currentColor"
      stroke-width="var(--void-icon-stroke-width)"
      stroke-linecap="round"
      stroke-linejoin="round"
    >
      <path d={icons[props.name]} />
    </svg>
  );
}

export function App(props: { client: Client; fort?: string; route?: string }) {
  const [place, setPlace] = createSignal<Place>(parsePlace(props.route), { ownedWrite: true });
  const nav: Nav = {
    go(next) {
      setPlace(next);
      window.history.pushState(null, '', nav.href(next));
    },
    href: (to) => placeHref(props.fort, to),
  };
  const home = nav.href({ view: 'registry' });
  const onPop = () => {
    const { pathname, search } = window.location;
    if (pathname === home || pathname.startsWith(`${home}/`)) setPlace(parsePlace(pathname + search));
  };
  const onDeepLink = (e: Event) => {
    const { serviceRoute, path } = (e as CustomEvent<{ serviceRoute?: string; path?: string }>).detail ?? {};
    if (serviceRoute === '/factory' && path) setPlace(parsePlace(path));
  };
  window.addEventListener('popstate', onPop);
  window.addEventListener('workfort:deep-link', onDeepLink);
  onCleanup(() => {
    window.removeEventListener('popstate', onPop);
    window.removeEventListener('workfort:deep-link', onDeepLink);
  });

  const view = () => place().view;
  const id = () => {
    const p = place();
    return 'id' in p ? p.id : '';
  };
  const tab = () => {
    const p = place();
    return p.view === 'repository' ? p.tab : 'images';
  };
  const access = () => {
    const v = view();
    return v === 'grants' || v === 'keys' ? v : undefined;
  };
  const section = () => (['registry', 'namespace', 'repository'].includes(view()) ? 'registry' : access() ? 'access' : view());
  // On a phone the links scroll sideways, and the current one may be out of sight.
  let links: HTMLElement | undefined;
  createEffect(section, () => {
    const frame = requestAnimationFrame(() =>
      links?.querySelector('[aria-current="page"]')?.scrollIntoView({ block: 'nearest', inline: 'nearest' }),
    );
    return () => cancelAnimationFrame(frame);
  });
  return (
    <NavContext value={nav}>
      <void-shell nav="side">
        <void-sidebar>
          <void-brand>
            <Icon name="factory" />
            Container Images
          </void-brand>
          {/* Without a box of its own, so that the shell lays out the links as its own on every width. */}
          <nav aria-label="Container Images" style={{ display: 'contents' }} ref={(el: HTMLElement) => (links = el)}>
            <void-nav-links>
              <Link to={{ view: 'registry' }} current={section() === 'registry'}>
                <Icon name="registry" />
                Registry
              </Link>
              <Link to={{ view: 'grants' }} current={section() === 'access'}>
                <Icon name="access" />
                Access
              </Link>
              <Link to={{ view: 'cleanup' }} current={view() === 'cleanup'}>
                <Icon name="cleanup" />
                Clean up
              </Link>
              <Link to={{ view: 'storage' }} current={view() === 'storage'}>
                <Icon name="storage" />
                Storage
              </Link>
            </void-nav-links>
          </nav>
        </void-sidebar>
        <main>
          <void-page width="full">
            <Switch>
              <Match when={view() === 'registry'}>
                <Namespaces client={props.client} />
              </Match>
              <Match when={view() === 'namespace'}>
                <NamespaceView client={props.client} id={id()} />
              </Match>
              <Match when={view() === 'repository'}>
                <RepositoryView client={props.client} id={id()} tab={tab()} />
              </Match>
              <Match when={section() === 'access'}>
                <Access client={props.client} tab={access() ?? 'grants'} />
              </Match>
              <Match when={view() === 'cleanup'}>
                <Cleanup client={props.client} />
              </Match>
              <Match when={view() === 'storage'}>
                <Storage client={props.client} />
              </Match>
            </Switch>
          </void-page>
        </main>
      </void-shell>
    </NavContext>
  );
}
