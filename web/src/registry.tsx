// SPDX-License-Identifier: Apache-2.0
import { FactoryErrorCode } from '@workfort/proto';
import { createSignal, Match, Show, Switch, useContext } from 'solid-js';
import type { Client, Namespace, Repository } from './client';
import { bytes, editBytes, moment, parseBytes, UNKNOWN } from './format';
import { Link, NavContext } from './nav';
import { createQuery } from './query';
import { ActionDialog, Button, createList, createRefusals, DeleteDialog, ListTable, Text, Trouble } from './ui';

const QUOTA_HELP = 'Such as 500 MiB or 10 GiB. 0 uses the default of the service.';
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

function used(of: { used_bytes?: number; quota_bytes?: number }): string {
  if (of.used_bytes === undefined) return UNKNOWN;
  return `${bytes(of.used_bytes)} of ${of.quota_bytes ? bytes(of.quota_bytes) : 'the default quota'}`;
}

export function Namespaces(props: { client: Client }) {
  const list = createList(
    () => 'namespaces',
    (page, signal) => props.client.namespaces(page, signal),
  );
  const [creating, setCreating] = createSignal(false);
  return (
    <void-section>
      <void-section-head>
        <h2>Namespaces</h2>
        <void-actions>
          <Button variant="filled" size="sm" onPress={() => setCreating(true)}>
            New namespace
          </Button>
        </void-actions>
      </void-section-head>
      <ListTable
        list={list}
        label="Namespaces"
        search="Search namespaces"
        empty="Images live in repositories, and those in namespaces. Make a namespace first."
        head={
          <>
            <th data-stack="title">Name</th>
            <th>Project</th>
            <th data-align="end">Used</th>
            <th>Created</th>
          </>
        }
      >
        {(n: Namespace) => (
          <tr>
            <td>
              <Link to={{ view: 'namespace', id: n.namespace_id }}>{n.slug}</Link>
            </td>
            <td>{n.project_id || UNKNOWN}</td>
            <td data-align="end">{used(n)}</td>
            <td>{moment(n.created_at)}</td>
          </tr>
        )}
      </ListTable>
      <Show when={creating()}>
        <CreateDialog
          title="New namespace"
          field="slug"
          helper="Lowercase letters, digits and hyphens. It is the first part of an image's address."
          project
          create={(name, quota, key, project) => props.client.createNamespace(name, project, quota, key)}
          created={list.reload}
          onClose={() => setCreating(false)}
        />
      </Show>
    </void-section>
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
          helper="Optional. Lets members of this Hive project be granted access as a group. It can't be changed later."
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
          <p>{used(answer().data!)} used</p>
          <void-actions>
            <Button size="sm" variant="ghost" color="error" onPress={() => setAsking('delete')}>
              Delete
            </Button>
            <Button size="sm" onPress={() => setAsking('edit')}>
              Rename or change quota
            </Button>
            <Button size="sm" variant="filled" onPress={() => setAsking('create')}>
              New repository
            </Button>
          </void-actions>
        </void-section-head>
        <ListTable
          list={list}
          label="Repositories"
          search="Search repositories"
          empty="Pushing doesn't make a repository. Make one here first."
          head={
            <>
              <th data-stack="title">Repository</th>
              <th data-align="end">Used</th>
              <th>Created</th>
            </>
          }
        >
          {(r: Repository) => (
            <tr>
              <td>
                <Link to={{ view: 'repository', id: r.image_repo_id, tab: 'images' }}>{r.name}</Link>
              </td>
              <td data-align="end">{used(r)}</td>
              <td>{moment(r.created_at)}</td>
            </tr>
          )}
        </ListTable>
        <Switch>
          <Match when={asking() === 'create'}>
            <CreateDialog
              title={`New repository in ${answer().data!.slug}`}
              field="name"
              helper="Such as api or tools/lint."
              create={(name, quota, key) => props.client.createRepository(props.id, name, quota, key)}
              created={list.reload}
              onClose={close}
            />
          </Match>
          <Match when={asking() === 'edit'}>
            <EditDialog
              title="Change the namespace"
              field="slug"
              warning="Renaming changes the address of every image in it. Clients that use the old one fail."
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
              This also deletes the grants on it. It is refused while there are repositories in it.
            </DeleteDialog>
          </Match>
        </Switch>
      </Show>
    </void-section>
  );
}

export { EditDialog, used };
