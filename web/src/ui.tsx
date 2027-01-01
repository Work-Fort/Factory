// SPDX-License-Identifier: Apache-2.0
// What the views share. A list shows one page at a time, and the service
// searches it, so that its size doesn't matter.
import type { JSX } from '@solidjs/web';
import { createMemo, createSignal, For, onCleanup, Show } from 'solid-js';
import { FactoryErrorCode } from '@workfort/proto';
import { APIError, type Client, type Page, type PageRequest } from './client';
import { on } from './events';
import { bytes, shortPrincipal, UNKNOWN } from './format';
import { createQuery, type Answer } from './query';

export type Color = 'default' | 'error' | 'warning' | 'success' | 'info';

export function Button(props: {
  onPress: () => void;
  variant?: 'outline' | 'filled' | 'ghost';
  size?: 'sm' | 'md';
  color?: Color;
  label?: string;
  disabled?: boolean;
  autofocus?: boolean;
  children: JSX.Element;
}) {
  return (
    <void-button
      variant={props.variant ?? 'outline'}
      size={props.size ?? 'md'}
      color={props.color ?? 'default'}
      aria-label={props.label}
      autofocus={props.autofocus}
      prop:disabled={props.disabled ?? false}
      ref={on('void-click', () => {
        if (!props.disabled) props.onPress();
      })}
    >
      {props.children}
    </void-button>
  );
}

/** What is done rarely to the thing that a head is about. Deleting it comes last. */
export function MoreActions(props: { edit?: () => void; delete: () => void }) {
  return (
    <void-dropdown-menu align="end">
      <void-dropdown-menu-trigger>
        <void-button size="sm" variant="ghost" aria-label="More actions">
          <svg aria-hidden="true" viewBox="0 0 24 24" fill="currentColor" width="16" height="16">
            <circle cx="5" cy="12" r="1.75" />
            <circle cx="12" cy="12" r="1.75" />
            <circle cx="19" cy="12" r="1.75" />
          </svg>
        </void-button>
      </void-dropdown-menu-trigger>
      <void-dropdown-menu-content>
        <Show when={props.edit}>
          <void-dropdown-menu-item value="edit" ref={on('void-select', () => props.edit?.())}>
            Rename or change quota
          </void-dropdown-menu-item>
          <void-dropdown-menu-separator />
        </Show>
        <void-dropdown-menu-item value="delete" destructive ref={on('void-select', () => props.delete())}>
          Delete
        </void-dropdown-menu-item>
      </void-dropdown-menu-content>
    </void-dropdown-menu>
  );
}

/** The hint below the control of a field. The field hides it while it shows an error. */
export function Helper(props: { text?: string }) {
  return (
    <Show when={props.text}>
      <void-field-helper>{props.text}</void-field-helper>
    </Show>
  );
}

/** A text field. `onInput` gets what is typed. */
export function Text(props: {
  label: string;
  value: string;
  onInput: (value: string) => void;
  helper?: string;
  error?: string;
  type?: 'text' | 'number' | 'date';
  required?: boolean;
}) {
  return (
    <void-field label={props.label} error={props.error} required={props.required}>
      <void-input
        type={props.type ?? 'text'}
        autocomplete="off"
        required={props.required}
        prop:value={props.value}
        ref={on<{ value: string }>('void-input', (d) => props.onInput(d.value))}
      />
      <Helper text={props.helper} />
    </void-field>
  );
}

export interface Option {
  value: string;
  label: string;
}

export function Choice(props: { label: string; value: string; options: readonly Option[]; onChange: (value: string) => void; helper?: string }) {
  return (
    <void-field label={props.label}>
      <void-select>
        <select onChange={(e: Event) => props.onChange((e.currentTarget as HTMLSelectElement).value)}>
          <For each={props.options} keyed={(o: Option) => o.value}>
            {(o) => (
              <option value={o().value} selected={o().value === props.value}>
                {o().label}
              </option>
            )}
          </For>
        </select>
      </void-select>
      <Helper text={props.helper} />
    </void-field>
  );
}

/** What went wrong, for people. */
export function problem(err: unknown): string {
  if (!(err instanceof APIError)) return err instanceof Error ? err.message : String(err);
  if (err.status === 0) return `Container Images can't be reached (${err.message}).`;
  if (err.stale) return 'Someone else changed this meanwhile, so nothing was saved. Close this, refresh and try again.';
  return err.message;
}

/**
 * What the service refuses about one field is said at that field, in words for
 * people. `words` has them by the service's name of the field. `codes` has the
 * refusals that name no field, but are about one all the same.
 */
export function createRefusals(
  words: Record<string, string | (() => string)>,
  codes: Partial<Record<FactoryErrorCode, { field: string; words: string }>> = {},
) {
  const [refused, setRefused] = createSignal<{ field: string; words: string } | undefined>(undefined);
  return {
    /** What to say at a field, if anything. */
    at: (field: string) => (refused()?.field === field ? refused()!.words : undefined),
    /** Whether a field says why, so that nothing else has to. */
    take(err: unknown): boolean {
      if (!(err instanceof APIError)) return false;
      const known = words[err.field];
      const now = known ? { field: err.field, words: typeof known === 'string' ? known : known() } : codes[err.code];
      setRefused(now);
      return now !== undefined;
    },
    clear: () => setRefused(undefined),
    /** Sets a field, after which what was said about it no longer holds. */
    edit: (field: string, set: (value: string) => void) => (value: string) => {
      if (refused()?.field === field) setRefused(undefined);
      set(value);
    },
  };
}

export type Refusals = ReturnType<typeof createRefusals>;

export function Notice(props: { color: Color; title: string; children?: JSX.Element }) {
  return (
    <void-alert color={props.color}>
      <void-alert-title>{props.title}</void-alert-title>
      <void-alert-description>{props.children}</void-alert-description>
    </void-alert>
  );
}

/** Why a question has no answer, or none that is new. */
export function Trouble(props: { answer: Answer<unknown>; reload: () => void }) {
  const error = () => props.answer.error;
  const title = () => {
    switch (error()?.status) {
      case 401:
        return 'Not signed in';
      case 403:
        return 'No permission';
      case 404:
        return 'Not found';
      default:
        return error()?.unreachable ? "Container Images can't be reached" : 'Not possible';
    }
  };
  return (
    <Show when={error()}>
      <void-alert color={error()?.unreachable ? 'error' : 'warning'}>
        <void-alert-title>{title()}</void-alert-title>
        <void-alert-description>
          {error()?.message}
          {props.answer.data !== undefined ? '. This is what it said before, and may have changed since.' : ''}
        </void-alert-description>
        <void-alert-actions>
          <Button size="sm" onPress={props.reload}>
            Try again
          </Button>
        </void-alert-actions>
      </void-alert>
    </Show>
  );
}

/**
 * Puts the focus in a dialog that has just opened. It looks for a place itself,
 * but components that were made together with it can't take the focus yet then.
 */
function focusIn(dialog: HTMLElement) {
  const wanted = dialog.querySelector<HTMLElement>('[autofocus]');
  if (wanted) return wanted.focus();
  const now = document.activeElement;
  if (now && now !== dialog && dialog.contains(now) && now.closest('form')) return;
  dialog.querySelector<HTMLElement>('form :is(input, select, textarea), form void-button')?.focus();
}

/**
 * A dialog that does one thing. It stays open with the reason when that fails,
 * and closes once it is done. Nothing happens when it is cancelled.
 */
export function ActionDialog(props: {
  title: string;
  action: string;
  cancel?: string;
  color?: Color;
  disabled?: boolean;
  /** The safe way out has the focus and stands out. */
  safe?: boolean;
  /** Says at its fields what is wrong with them. The rest is said below them. */
  refusals?: Refusals;
  run: () => Promise<unknown>;
  onClose: () => void;
  children: JSX.Element;
}) {
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  let running = false;
  let gone = false;
  onCleanup(() => {
    gone = true;
  });
  const submit = async (e: Event) => {
    e.preventDefault();
    if (running || props.disabled) return;
    running = true;
    setBusy(true);
    setError('');
    props.refusals?.clear();
    try {
      await props.run();
      if (!gone) props.onClose();
    } catch (err) {
      if (!gone && !props.refusals?.take(err)) setError(problem(err));
    } finally {
      running = false;
      if (!gone) setBusy(false);
    }
  };
  return (
    <void-dialog
      prop:open={true}
      ref={[on('void-close', () => props.onClose()), on('void-open', (_, el) => requestAnimationFrame(() => focusIn(el)))]}
    >
      <form onSubmit={submit}>
        <void-dialog-title>{props.title}</void-dialog-title>
        <void-dialog-body>
          <void-stack gap="stack">
            {props.children}
            <Show when={error()}>
              <Notice color="error" title="That didn't work">
                {error()}
              </Notice>
            </Show>
          </void-stack>
        </void-dialog-body>
        <void-dialog-actions>
          <Button variant={props.safe ? 'filled' : 'ghost'} autofocus={props.safe} onPress={() => props.onClose()}>
            {props.cancel ?? 'Cancel'}
          </Button>
          <void-button
            type="submit"
            variant={props.safe ? 'outline' : 'filled'}
            color={props.color ?? 'default'}
            prop:disabled={busy() || (props.disabled ?? false)}
          >
            {busy() ? 'Working…' : props.action}
          </void-button>
        </void-dialog-actions>
      </form>
    </void-dialog>
  );
}

/** Asks before something is deleted. */
export function DeleteDialog(props: { what: string; action?: string; run: () => Promise<unknown>; onClose: () => void; children: JSX.Element }) {
  return (
    <ActionDialog title={`${props.action ?? 'Delete'} ${props.what}?`} action={props.action ?? 'Delete'} color="error" run={props.run} onClose={props.onClose}>
      <p>{props.children}</p>
    </ActionDialog>
  );
}

/**
 * How much of its quota a namespace or repository uses. The head of its own
 * page says it in a sentence; a cell has the percentage at the end, as a
 * caption. The bars are equally long, so that those in a column compare.
 */
export function QuotaUsage(props: { of: { used_bytes?: number; quota_bytes?: number }; head?: boolean }) {
  const used = () => props.of.used_bytes ?? 0;
  const quota = () => props.of.quota_bytes ?? 0;
  const share = () => used() / quota();
  const percent = () => `${Math.round(share() * 100)}%`;
  const color = (): Color => (share() >= 0.9 ? 'error' : share() >= 0.75 ? 'warning' : 'default');
  return (
    <Show when={props.of.used_bytes !== undefined} fallback={UNKNOWN}>
      <Show when={quota() > 0} fallback={`${bytes(used())} ${props.head ? 'used ' : ''}(default quota)`}>
        <void-stack gap="tight" style={{ 'max-width': props.head ? '20rem' : '12rem' }}>
          <Show
            when={props.head}
            fallback={
              <void-cluster justify="between" gap="tight">
                <span>{`${bytes(used())} of ${bytes(quota())}`}</span>
                <span data-void-type="caption">{percent()}</span>
              </void-cluster>
            }
          >
            <span>{`${bytes(used())} of ${bytes(quota())} used (${percent()})`}</span>
          </Show>
          <void-progress
            size="sm"
            color={color()}
            aria-label={`Storage used: ${bytes(used())} of ${bytes(quota())} (${percent()})`}
            prop:max={quota()}
            prop:value={Math.min(used(), quota())}
          />
        </void-stack>
      </Show>
    </Show>
  );
}

/** Who did something: a robot by the name of its key, if that can be found out, with its ID below. */
export function Who(props: { client: Client; principal: string; caption?: boolean }) {
  const { answer } = createQuery(
    () => props.principal,
    async (principal) => (principal.startsWith('key:') ? props.client.keyName(principal) : ''),
  );
  const type = () => (props.caption ? 'caption' : undefined);
  return (
    <Show
      when={answer().data}
      fallback={
        <span data-void-type={type()} title={props.principal}>
          {shortPrincipal(props.principal)}
        </span>
      }
    >
      <span data-void-type={type()}>{answer().data}</span>
      <span data-void-type="caption" title={props.principal}>
        {shortPrincipal(props.principal)}
      </span>
    </Show>
  );
}

export const PAGE_SIZE = 25;
/** How long to wait for more typing before a search. */
export const TYPING = 250;

/**
 * A list that the service searches and cuts into pages. It gives only the
 * token of the next page, so the pages known are those seen and one more.
 */
export function createList<T>(of: () => string, ask: (page: PageRequest, signal: AbortSignal) => Promise<Page<T>>, size = PAGE_SIZE) {
  const start = { of: '', q: '', page: 1, tokens: [''] };
  const [state, setState] = createSignal(start, { ownedWrite: true });
  const place = createMemo(() => (state().of === of() ? state() : { ...start, of: of() }));
  const { answer, reload } = createQuery(
    () => JSON.stringify([of(), place().q, place().tokens[place().page - 1]]),
    (key, signal) => {
      const [, q, token] = JSON.parse(key) as [string, string, string];
      return ask({ q, token, size }, signal);
    },
  );
  return {
    answer,
    reload,
    query: () => place().q,
    page: () => place().page,
    /** How many pages there are at least. */
    pages: () => Math.max(place().tokens.length, place().page + (answer().data?.next ? 1 : 0)),
    search: (q: string) => setState({ ...start, of: of(), q }),
    go(page: number) {
      const now = place();
      const next = answer().data?.next;
      if (page > now.tokens.length && !next) return;
      const tokens = page > now.tokens.length ? [...now.tokens.slice(0, now.page), next!] : now.tokens;
      setState({ ...now, tokens, page: Math.min(page, tokens.length) });
    },
  };
}

export type List<T> = ReturnType<typeof createList<T>>;

export function Search(props: { label: string; onSearch: (q: string) => void }) {
  let timer: ReturnType<typeof setTimeout> | undefined;
  onCleanup(() => clearTimeout(timer));
  return (
    <void-input
      type="search"
      placeholder={props.label}
      aria-label={props.label}
      ref={on<{ value: string }>('void-input', (d) => {
        clearTimeout(timer);
        timer = setTimeout(() => props.onSearch(d.value.trim()), TYPING);
      })}
    />
  );
}

/**
 * How a list shows its items. With `by`, the row of an item outlasts a reload,
 * with what is open in it, and gets the item as it is now.
 */
type Rows<T> = { by?: undefined; children: (item: T) => JSX.Element } | { by: (item: T) => string; children: (item: () => T) => JSX.Element };

/** What each column that can be sorted is sorted by, under its `data-key`. */
export type Sorts<T> = Record<string, (item: T) => string | number | undefined>;

interface Sorting {
  column: string;
  direction: 'ascending' | 'descending' | 'none';
}

const collator = new Intl.Collator(undefined, { numeric: true });

/** The items in the order that was asked for. Those without a value come last either way. */
function sorted<T>(items: T[], sorts: Sorts<T> | undefined, by: Sorting | undefined): T[] {
  const value = by && by.direction !== 'none' ? sorts?.[by.column] : undefined;
  if (!value) return items;
  const sign = by!.direction === 'descending' ? -1 : 1;
  return [...items].sort((one, other) => {
    const [a, b] = [value(one), value(other)];
    const [noA, noB] = [a === undefined || a === '', b === undefined || b === ''];
    if (noA || noB) return Number(noA) - Number(noB);
    return sign * (typeof a === 'number' && typeof b === 'number' ? a - b : collator.compare(String(a), String(b)));
  });
}

/** The table of a list, with its search and pages. */
export function ListTable<T>(props: {
  list: List<T>;
  label: string;
  search: string;
  /** The main thing to do with the list, as tall as the search beside it. */
  action?: JSX.Element;
  /** Shown when there is nothing, not even without a search. */
  empty: string;
  head: JSX.Element;
  /** Sorts the page that is shown: the service has no order to ask for. */
  sorts?: Sorts<T>;
} & Rows<T>) {
  const data = () => props.list.answer().data;
  const [sorting, setSorting] = createSignal<Sorting | undefined>(undefined);
  const sort = () => (sorting()?.direction === 'none' ? undefined : sorting());
  const items = createMemo(() => sorted(data()?.items ?? [], props.sorts, sort()));
  const rows = () => {
    if (props.by) {
      const { by, children } = props;
      return (
        <For each={items()} keyed={by}>
          {(item) => children(item)}
        </For>
      );
    }
    const { children } = props;
    return <For each={items()}>{(item) => children(item)}</For>;
  };
  return (
    <void-stack>
      <Show when={props.action} fallback={<Search label={props.search} onSearch={props.list.search} />}>
        {/* A button's own line is a little lower than its letters, which puts them a pixel high. */}
        <void-actions style={{ '--void-leading-tight': 'var(--void-leading-normal)' }}>
          <div style={{ flex: '1 1 10rem', 'min-width': '0' }}>
            <Search label={props.search} onSearch={props.list.search} />
          </div>
          {props.action}
        </void-actions>
      </Show>
      <Trouble answer={props.list.answer()} reload={props.list.reload} />
      <Show when={!data() && props.list.answer().loading}>
        <void-skeleton aria-busy="true" />
        <void-skeleton />
        <void-skeleton />
      </Show>
      <Show when={data()}>
        <Show
          when={data()!.items.length > 0}
          fallback={
            <void-empty bordered size="sm">
              <h3>{props.list.query() ? 'Nothing matches' : 'Nothing here'}</h3>
              <p>{props.list.query() ? `Nothing has “${props.list.query()}” in it.` : props.empty}</p>
            </void-empty>
          }
        >
          {/* Cells wrap. Only what can't, such as a very long tag, makes it scroll. */}
          <void-scroll-area orientation="horizontal">
            {/* The table would move single rows, and so part one from what is open below it. */}
            <void-table
              hoverable
              stack="48rem"
              aria-label={props.label}
              manual={props.sorts !== undefined}
              sort={sort()?.column}
              sort-direction={sort()?.direction}
              ref={on<Sorting>('void-sort', (d) => setSorting(d))}
            >
              <table>
                <thead>
                  <tr>{props.head}</tr>
                </thead>
                <tbody>{rows()}</tbody>
              </table>
            </void-table>
          </void-scroll-area>
        </Show>
        <Show when={props.list.pages() > 1}>
          <void-pagination
            aria-label={`Pages of ${props.label.toLowerCase()}`}
            total={props.list.pages()}
            prop:value={props.list.page()}
            ref={on<{ value: number }>('void-change', (d) => props.list.go(d.value))}
          />
        </Show>
      </Show>
    </void-stack>
  );
}
