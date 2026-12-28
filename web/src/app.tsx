// SPDX-License-Identifier: Apache-2.0
import { createEffect, createSignal, Match, onCleanup, Switch } from 'solid-js';
import { Grants, Keys } from './access';
import { Cleanup } from './cleanup';
import type { Client } from './client';
import { Link, NavContext, type Nav } from './nav';
import { NamespaceView, Namespaces } from './registry';
import { RepositoryView } from './repository';
import { parsePlace, placeHref, type Place } from './route';
import { Storage } from './storage';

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
  const section = () => (['registry', 'namespace', 'repository'].includes(view()) ? 'registry' : view());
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
      <void-page width="wide">
        <void-page-head>
          <h1>Factory</h1>
          <p>Container images, who may use them, and where they are stored.</p>
        </void-page-head>
        <nav aria-label="Factory" ref={(el: HTMLElement) => (links = el)}>
          <void-scroll-area orientation="horizontal">
            <void-nav-links>
              <Link to={{ view: 'registry' }} current={section() === 'registry'}>
                Registry
              </Link>
              <Link to={{ view: 'grants' }} current={view() === 'grants'}>
                Grants
              </Link>
              <Link to={{ view: 'keys' }} current={view() === 'keys'}>
                API keys
              </Link>
              <Link to={{ view: 'cleanup' }} current={view() === 'cleanup'}>
                Clean up
              </Link>
              <Link to={{ view: 'storage' }} current={view() === 'storage'}>
                Storage and backup
              </Link>
            </void-nav-links>
          </void-scroll-area>
        </nav>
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
          <Match when={view() === 'grants'}>
            <Grants client={props.client} />
          </Match>
          <Match when={view() === 'keys'}>
            <Keys client={props.client} />
          </Match>
          <Match when={view() === 'cleanup'}>
            <Cleanup client={props.client} />
          </Match>
          <Match when={view() === 'storage'}>
            <Storage client={props.client} />
          </Match>
        </Switch>
      </void-page>
    </NavContext>
  );
}
