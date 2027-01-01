// SPDX-License-Identifier: Apache-2.0
import { FactoryErrorCode } from '@workfort/proto';
import { createMemo, createSignal, For, Match, Show, Switch, useContext } from 'solid-js';
import type { Client, Namespace, Repository, StorageStatus } from './client';
import { on } from './events';
import { bytes, count, editBytes, moment, parseBytes } from './format';
import { Link, NavContext } from './nav';
import { createQuery } from './query';
import { ActionDialog, Button, createList, createRefusals, DeleteDialog, ListTable, MoreActions, QuotaUsage, type Sorts, Text, Trouble } from './ui';

const QUOTA_HELP = 'Examples: 500 MiB, 10 GiB. Enter 0 to use the default quota.';
const quotaError = (text: string) => (parseBytes(text) === undefined ? 'Enter a size, such as 10 GiB.' : undefined);

/** Where the name of a namespace or repository is wrong, which the service calls by two names. */
type NameField = 'slug' | 'name';

/** What is wrong with a name that the service refused. */
function nameWords(field: NameField, name: string): string {
  const [most, allowed, ends] =
    field === 'slug'
      ? [63, /^[a-z0-9-]*$/, 'Start and end with a letter or digit.']
      : [191, /^[a-z0-9/-]*$/, 'Start and end each part with a letter or digit.'];
  if (name.length > most) return `Use up to ${most} characters.`;
  if (allowed.test(name)) return ends;
  return field === 'slug' ? 'Use lowercase letters, digits and hyphens.' : 'Use lowercase letters, digits and hyphens, with / between parts.';
}

const nameRefusals = (field: NameField, name: () => string) =>
  createRefusals(
    {
      [field]: () => nameWords(field, name().trim()),
      project_id: 'This is no project ID.',
      quota_bytes: 'Enter a size, such as 10 GiB.',
    },
    { [FactoryErrorCode.ALREADY_EXISTS]: { field, words: 'This name is taken.' } },
  );

/** The namespace that a repository is made in, and what to do once it is. */
interface Adding {
  namespace: Namespace;
  created: () => void;
}

/** What the columns of the namespaces are sorted by. */
const NAMESPACE_SORTS: Sorts<Namespace> = {
  name: (n) => n.slug,
  project: (n) => n.project_id,
  used: (n) => n.used_bytes ?? -1,
  created: (n) => (n.created_at ? Date.parse(n.created_at) : undefined),
};

export function Namespaces(props: { client: Client }) {
  const { answer: storage } = createQuery(
    () => 'storage',
    (_, signal) => props.client.storage(signal),
  );
  const list = createList(
    () => 'namespaces',
    (page, signal) => props.client.namespaces(page, signal),
  );
  // The service doesn't say how many there are. The first page without a search
  // does, or that there are more than it holds.
  const total = createMemo<string | undefined>((before) => {
    const data = list.answer().data;
    if (!data || list.query() || list.page() > 1) return before;
    return `${count(data.items.length)}${data.next ? '+' : ''}`;
  });
  const [creating, setCreating] = createSignal(false);
  const [adding, setAdding] = createSignal<Adding | undefined>(undefined);
  return (
    <>
      <Overview namespaces={total()} storage={storage().data} />
      <void-section>
        <void-section-head>
          <h2>Namespaces</h2>
        </void-section-head>
        <ListTable
          list={list}
          label="Namespaces"
          search="Search namespaces"
          action={
            <Button variant="filled" onPress={() => setCreating(true)}>
              New namespace
            </Button>
          }
          empty="Create a namespace to organize your container repositories."
          head={
            <>
              <th data-stack="title" data-key="name" data-sort>
                Name
              </th>
              <th data-key="project" data-sort>
                Project
              </th>
              <th data-key="used" data-sort="number">
                Used
              </th>
              <th data-key="created" data-sort="date">
                Created
              </th>
            </>
          }
          by={(n: Namespace) => n.namespace_id}
          sorts={NAMESPACE_SORTS}
        >
          {(n: () => Namespace) => <NamespaceRow client={props.client} of={n()} add={setAdding} changed={list.reload} />}
        </ListTable>
        <Show when={creating()}>
          <CreateDialog
            title="New namespace"
            field="slug"
            helper="Lowercase letters, digits, and hyphens. Forms the first part of every image address."
            project
            create={(name, quota, key, project) => props.client.createNamespace(name, project, quota, key)}
            created={list.reload}
            onClose={() => setCreating(false)}
          />
        </Show>
        <Show when={adding()} keyed>
          {(to: Adding) => (
            <NewRepository client={props.client} namespace={to.namespace} created={to.created} onClose={() => setAdding(undefined)} />
          )}
        </Show>
      </void-section>
    </>
  );
}

/** The registry in a few numbers. Only a service admin may know the storage used; others don't see it. */
function Overview(props: { namespaces: string | undefined; storage: StorageStatus | undefined }) {
  return (
    <void-figures columns="2">
      {/* A space that doesn't collapse keeps the line, so that nothing moves once the number is known. */}
      <Figure label="Namespaces" value={props.namespaces ?? '\u00a0'} />
      <Show when={props.storage}>
        <Figure label="Storage used" value={bytes(props.storage!.total_bytes)} />
      </Show>
    </void-figures>
  );
}

function Figure(props: { label: string; value: string }) {
  return (
    <void-figure>
      <span data-void-type="label">{props.label}</span>
      <span data-void-type="value">{props.value}</span>
    </void-figure>
  );
}

/** A value to be read exactly, such as an ID or a time. Without one, its cell stays empty. */
function Exact(props: { children: string | undefined }) {
  return (
    <Show when={props.children}>
      <span data-void-type="code">{props.children}</span>
    </Show>
  );
}

const QUICK_VIEW_SIZE = 10;
/** Keeps what is in the quick view clear of its edges: less so on a phone. */
const QUICK_VIEW_PADDING = 'var(--void-space-6) clamp(var(--void-space-4), 4vw, var(--void-space-12)) var(--void-space-8)';

/**
 * The head of the table in the quick view. When the tables stack, the outer one
 * lays this row out as one of its own, with a padding and a line around names
 * that aren't shown. A margin counts only then, and brings the first repository
 * closer to the buttons.
 */
const QUICK_VIEW_HEAD = { 'padding-block': '0', 'border-block-end': '0', 'margin-block-end': 'calc(var(--void-space-2) * -1)' };

/** A namespace, and below it what is in it while it is expanded. */
function NamespaceRow(props: { client: Client; of: Namespace; add: (to: Adding) => void; changed: () => void }) {
  const [open, setOpen] = createSignal(false);
  const id = () => `quick-view-${props.of.namespace_id}`;
  return (
    <>
      <tr>
        <td>
          <void-cluster gap="tight">
            <void-button
              size="sm"
              variant="ghost"
              aria-label={`${open() ? 'Collapse' : 'Expand'} ${props.of.slug}`}
              aria-expanded={open() ? 'true' : 'false'}
              aria-controls={open() ? id() : undefined}
              ref={on('void-click', () => setOpen((was) => !was))}
            >
              <svg aria-hidden="true" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" width="16" height="16">
                <path d={open() ? 'm6 9 6 6 6-6' : 'm9 6 6 6-6 6'} />
              </svg>
            </void-button>
            <void-row-text>
              <Link to={{ view: 'namespace', id: props.of.namespace_id }}>{props.of.slug}</Link>
            </void-row-text>
          </void-cluster>
        </td>
        <td>
          <Exact>{props.of.project_id}</Exact>
        </td>
        <td data-sort-value={String(props.of.used_bytes ?? -1)}>
          <QuotaUsage of={props.of} />
        </td>
        <td data-sort-value={props.of.created_at ?? ''}>
          <Exact>{moment(props.of.created_at)}</Exact>
        </td>
      </tr>
      <Show when={open()}>
        <tr id={id()} style={{ background: 'var(--void-color-bg-secondary)' }}>
          {/* It has no column of its own, so no label when the table stacks. */}
          <td colspan="4" data-label="" data-stack="" style={{ 'grid-column': '1 / -1', padding: QUICK_VIEW_PADDING }}>
            <QuickView client={props.client} of={props.of} add={props.add} changed={props.changed} />
          </td>
        </tr>
      </Show>
    </>
  );
}


/** What is in a namespace, asked for only once this is shown. */
function QuickView(props: { client: Client; of: Namespace; add: (to: Adding) => void; changed: () => void }) {
  const { answer, reload } = createQuery(
    () => props.of.namespace_id,
    (id, signal) => props.client.repositories(id, { q: '', token: '', size: QUICK_VIEW_SIZE }, signal),
  );
  const place = () => ({ view: 'namespace', id: props.of.namespace_id }) as const;
  const created = () => {
    reload();
    props.changed();
  };
  return (
    <void-section>
      <void-section-head>
        <h3>Repositories</h3>
        <void-actions>
          <void-button size="sm">
            <Link to={place()}>Open namespace</Link>
          </void-button>
          <Button size="sm" onPress={() => props.add({ namespace: props.of, created })}>
            New repository
          </Button>
        </void-actions>
      </void-section-head>
      <Show when={answer().error}>
        <void-alert color="error">
          <void-alert-title>Couldn't load repositories.</void-alert-title>
          <void-alert-actions>
            <Button size="sm" onPress={reload}>
              Try again
            </Button>
          </void-alert-actions>
        </void-alert>
      </Show>
      <Show when={answer().loading && !answer().data && !answer().error}>
        <void-stack gap="tight" aria-busy="true">
          <void-skeleton />
          <void-skeleton />
        </void-stack>
      </Show>
      <Show when={answer().data}>
        <Show when={answer().data!.items.length > 0} fallback={<p>No repositories yet.</p>}>
          <void-table compact hoverable stack="48rem" aria-label={`Repositories in ${props.of.slug}`}>
            <table>
              <thead>
                <tr style={QUICK_VIEW_HEAD}>
                  <th data-stack="title">Repository</th>
                  <th>Used</th>
                  <th>Created</th>
                </tr>
              </thead>
              <tbody>
                <For each={answer().data!.items}>
                  {(r: Repository) => (
                    <tr>
                      <td>
                        <void-row-text>
                          <Link to={{ view: 'repository', id: r.image_repo_id, tab: 'images' }}>{r.name}</Link>
                        </void-row-text>
                      </td>
                      <td>
                        <QuotaUsage of={r} />
                      </td>
                      <td>
                        <Exact>{moment(r.created_at)}</Exact>
                      </td>
                    </tr>
                  )}
                </For>
              </tbody>
            </table>
          </void-table>
        </Show>
        <Show when={answer().data!.next}>
          <p>
            <Link to={place()}>View all repositories</Link>
          </p>
        </Show>
      </Show>
    </void-section>
  );
}

function NewRepository(props: { client: Client; namespace: Namespace; created: () => void; onClose: () => void }) {
  return (
    <CreateDialog
      title={`New repository in ${props.namespace.slug}`}
      field="name"
      helper="Examples: api, tools/lint."
      create={(name, quota, key) => props.client.createRepository(props.namespace.namespace_id, name, quota, key)}
      created={props.created}
      onClose={props.onClose}
    />
  );
}

function CreateDialog(props: {
  title: string;
  field: NameField;
  helper: string;
  project?: boolean;
  create: (name: string, quota: number, key: string, project: string) => Promise<unknown>;
  created: () => void;
  onClose: () => void;
}) {
  const [name, setName] = createSignal('');
  const [project, setProject] = createSignal('');
  const [quota, setQuota] = createSignal('0');
  const refusals = nameRefusals(props.field, name);
  // Trying the same again after a lost answer makes nothing twice.
  let key = crypto.randomUUID();
  let asked = '';
  const run = async () => {
    const now = JSON.stringify([name(), project(), quota()]);
    if (asked && asked !== now) key = crypto.randomUUID();
    asked = now;
    await props.create(name().trim(), parseBytes(quota())!, key, project().trim());
    props.created();
  };
  return (
    <ActionDialog title={props.title} action="Create" disabled={!name().trim() || !!quotaError(quota())} refusals={refusals} run={run} onClose={props.onClose}>
      <Text
        label="Name"
        helper={props.helper}
        error={refusals.at(props.field)}
        required
        value={name()}
        onInput={refusals.edit(props.field, setName)}
      />
      <Show when={props.project}>
        <Text
          label="Project ID"
          helper="Optional. Allows granting access to members of this Teams project as a group. Can't be changed later."
          error={refusals.at('project_id')}
          value={project()}
          onInput={refusals.edit('project_id', setProject)}
        />
      </Show>
      <Text label="Quota" helper={QUOTA_HELP} error={quotaError(quota()) ?? refusals.at('quota_bytes')} value={quota()} onInput={refusals.edit('quota_bytes', setQuota)} />
    </ActionDialog>
  );
}

function EditDialog(props: {
  title: string;
  field: NameField;
  warning: string;
  name: string;
  quota: number | undefined;
  save: (name: string | undefined, quota: number | undefined) => Promise<unknown>;
  saved: () => void;
  onClose: () => void;
}) {
  const before = { name: props.name, quota: props.quota };
  const [name, setName] = createSignal(before.name);
  const [quota, setQuota] = createSignal(editBytes(before.quota ?? 0));
  const refusals = nameRefusals(props.field, name);
  const newName = () => (name().trim() === before.name ? undefined : name().trim());
  const newQuota = () => (parseBytes(quota()) === (before.quota ?? 0) ? undefined : parseBytes(quota()));
  const run = async () => {
    await props.save(newName(), newQuota());
    props.saved();
  };
  return (
    <ActionDialog
      title={props.title}
      action="Save"
      disabled={!name().trim() || !!quotaError(quota()) || (newName() === undefined && newQuota() === undefined)}
      refusals={refusals}
      run={run}
      onClose={props.onClose}
    >
      <Text
        label="Name"
        helper={props.warning}
        error={refusals.at(props.field)}
        required
        value={name()}
        onInput={refusals.edit(props.field, setName)}
      />
      <Text label="Quota" helper={QUOTA_HELP} error={quotaError(quota()) ?? refusals.at('quota_bytes')} value={quota()} onInput={refusals.edit('quota_bytes', setQuota)} />
    </ActionDialog>
  );
}

export function NamespaceView(props: { client: Client; id: string }) {
  const nav = useContext(NavContext);
  const { answer, reload } = createQuery(
    () => props.id,
    (id, signal) => props.client.namespace(id, signal),
  );
  const list = createList(
    () => props.id,
    (page, signal) => props.client.repositories(props.id, page, signal),
  );
  const [asking, setAsking] = createSignal<'create' | 'edit' | 'delete' | undefined>(undefined);
  const close = () => setAsking(undefined);
  const refresh = () => {
    reload();
    list.reload();
  };
  return (
    <void-section>
      <void-breadcrumbs>
        <void-breadcrumbs-list>
          <void-breadcrumbs-item>
            <Link to={{ view: 'registry' }}>Namespaces</Link>
          </void-breadcrumbs-item>
          <void-breadcrumbs-item aria-current="page">{answer().data?.slug ?? props.id}</void-breadcrumbs-item>
        </void-breadcrumbs-list>
      </void-breadcrumbs>
      <Trouble answer={answer()} reload={refresh} />
      <Show when={answer().data}>
        <void-section-head>
          <h2>{answer().data!.slug}</h2>
          <p>
            <QuotaUsage of={answer().data!} head />
          </p>
          <p>
            Namespace ID: <Exact>{answer().data!.namespace_id}</Exact>
          </p>
          <void-actions>
            <Button size="sm" variant="filled" onPress={() => setAsking('create')}>
              New repository
            </Button>
            <MoreActions edit={() => setAsking('edit')} delete={() => setAsking('delete')} />
          </void-actions>
        </void-section-head>
        <ListTable
          list={list}
          label="Repositories"
          search="Search repositories"
          empty="Create a repository here before pushing images to it."
          head={
            <>
              <th data-stack="title">Repository</th>
              <th>Used</th>
              <th>Created</th>
            </>
          }
        >
          {(r: Repository) => (
            <tr>
              <td>
                <void-row-text>
                  <Link to={{ view: 'repository', id: r.image_repo_id, tab: 'images' }}>{r.name}</Link>
                </void-row-text>
              </td>
              <td>
                <QuotaUsage of={r} />
              </td>
              <td>
                <Exact>{moment(r.created_at)}</Exact>
              </td>
            </tr>
          )}
        </ListTable>
        <Switch>
          <Match when={asking() === 'create'}>
            <NewRepository client={props.client} namespace={answer().data!} created={list.reload} onClose={close} />
          </Match>
          <Match when={asking() === 'edit'}>
            <EditDialog
              title="Change the namespace"
              field="slug"
              warning="Renaming changes every image address in this namespace. Clients using the old address will fail."
              name={answer().data!.slug}
              quota={answer().data!.quota_bytes}
              save={(slug, quota) => props.client.updateNamespace(props.id, { slug, quota_bytes: quota })}
              saved={refresh}
              onClose={close}
            />
          </Match>
          <Match when={asking() === 'delete'}>
            <DeleteDialog
              what={answer().data!.slug}
              run={async () => {
                await props.client.deleteNamespace(props.id);
                nav.go({ view: 'registry' });
              }}
              onClose={close}
            >
              Deletes this namespace and its grants. Fails if the namespace still contains repositories.
            </DeleteDialog>
          </Match>
        </Switch>
      </Show>
    </void-section>
  );
}

export { EditDialog };
