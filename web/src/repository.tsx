// SPDX-License-Identifier: Apache-2.0
import { FactoryErrorCode, ImagePinKind, type ImageManifest, type ImagePin, type TagPolicy } from '@workfort/proto';
import { createSignal, For, Match, Show, Switch, useContext } from 'solid-js';
import type { Client, Repository } from './client';
import { on } from './events';
import { bytes, moment, shortDigest, shortName, UNKNOWN } from './format';
import { Link, NavContext } from './nav';
import { createQuery } from './query';
import { EditDialog } from './registry';
import { StorageTab } from './retention';
import type { RepositoryTab } from './route';
import { ActionDialog, Button, Choice, createList, createRefusals, DeleteDialog, ListTable, MoreActions, Notice, problem, QuotaUsage, Text, Trouble, Who } from './ui';

const KINDS = [
  { value: String(ImagePinKind.DEPLOYED), label: 'Deployed' },
  { value: String(ImagePinKind.ROLLBACK), label: 'Rollback' },
  { value: String(ImagePinKind.RELEASE), label: 'Release' },
];
const kindName = (kind: ImagePinKind) => KINDS.find((k) => k.value === String(kind))?.label ?? 'Unknown';

export function RepositoryView(props: { client: Client; id: string; tab: RepositoryTab }) {
  const nav = useContext(NavContext);
  const { answer, reload } = createQuery(
    () => props.id,
    (id, signal) => props.client.repository(id, signal),
  );
  const [asking, setAsking] = createSignal<'edit' | 'delete' | undefined>(undefined);
  const repo = () => answer().data as Repository;
  const slug = () => repo().full_name.slice(0, -repo().name.length - 1);
  return (
    <void-section>
      <void-breadcrumbs>
        <void-breadcrumbs-list>
          <void-breadcrumbs-item>
            <Link to={{ view: 'registry' }}>Namespaces</Link>
          </void-breadcrumbs-item>
          <Show when={answer().data}>
            <void-breadcrumbs-item>
              <Link to={{ view: 'namespace', id: repo().namespace_id }}>{slug()}</Link>
            </void-breadcrumbs-item>
          </Show>
          <void-breadcrumbs-item aria-current="page">{answer().data?.name ?? props.id}</void-breadcrumbs-item>
        </void-breadcrumbs-list>
      </void-breadcrumbs>
      <Trouble answer={answer()} reload={reload} />
      <Show when={answer().data}>
        <void-section-head>
          <h2>{repo().full_name}</h2>
          <p>
            <QuotaUsage of={repo()} head />
          </p>
          <void-actions>
            <Button size="sm" onPress={() => setAsking('edit')}>
              Rename or change quota
            </Button>
            <MoreActions delete={() => setAsking('delete')} />
          </void-actions>
        </void-section-head>
        <void-tabs
          variant="underline"
          prop:value={props.tab}
          ref={on<{ value: string }>('void-change', (d) => nav.go({ view: 'repository', id: props.id, tab: d.value as RepositoryTab }))}
        >
          <void-tabs-list>
            <void-tabs-trigger value="images">Images</void-tabs-trigger>
            <void-tabs-trigger value="pins">Pins</void-tabs-trigger>
            <void-tabs-trigger value="policy">Immutable tags</void-tabs-trigger>
            <void-tabs-trigger value="storage">Storage</void-tabs-trigger>
          </void-tabs-list>
          <void-tabs-content value="images">
            <Show when={props.tab === 'images'}>
              <Images client={props.client} id={props.id} />
            </Show>
          </void-tabs-content>
          <void-tabs-content value="pins">
            <Show when={props.tab === 'pins'}>
              <Pins client={props.client} id={props.id} />
            </Show>
          </void-tabs-content>
          <void-tabs-content value="policy">
            <Show when={props.tab === 'policy'}>
              <Policy client={props.client} id={props.id} />
            </Show>
          </void-tabs-content>
          <void-tabs-content value="storage">
            <Show when={props.tab === 'storage'}>
              <StorageTab client={props.client} id={props.id} />
            </Show>
          </void-tabs-content>
        </void-tabs>
        <Switch>
          <Match when={asking() === 'edit'}>
            <EditDialog
              title="Change the repository"
              field="name"
              warning="Renaming changes this repository's image address. Clients using the old address will fail."
              name={repo().name}
              quota={repo().quota_bytes}
              save={(name, quota) => props.client.updateRepository(props.id, { name, quota_bytes: quota })}
              saved={reload}
              onClose={() => setAsking(undefined)}
            />
          </Match>
          <Match when={asking() === 'delete'}>
            <DeleteDialog
              what={repo().full_name}
              run={async () => {
                const ns = repo().namespace_id;
                await props.client.deleteRepository(props.id);
                nav.go({ view: 'namespace', id: ns });
              }}
              onClose={() => setAsking(undefined)}
            >
              Deletes all images and grants in this repository. This can't be undone. Fails if a pin or immutable tag protects an image.
            </DeleteDialog>
          </Match>
        </Switch>
      </Show>
    </void-section>
  );
}

function platforms(i: ImageManifest): string {
  // Clients say what these are, and may say anything.
  const all = i.platforms.map((p) => [p.os || '?', p.architecture || '?', p.variant].filter(Boolean).join('/').slice(0, 32));
  return (all.length > 6 ? [...all.slice(0, 6), `${all.length - 6} more`] : all).join(', ') || UNKNOWN;
}

/** How many tags and pins of an image its row shows. The others are behind a button. */
const MARKS = 3;

function Marks(props: { image: ImageManifest }) {
  const all = () => [...props.image.tags, ...props.image.pins];
  const rest = () => all().slice(MARKS);
  return (
    <void-actions>
      <For each={all().slice(0, MARKS)}>{(m) => <Mark of={m} />}</For>
      <Show when={rest().length > 0}>
        <void-popover>
          <void-popover-trigger>
            <void-button
              size="sm"
              variant="ghost"
              aria-label={rest().length === 1 ? 'Show 1 more tag or pin' : `Show ${rest().length} more tags and pins`}
            >
              +{rest().length} more
            </void-button>
          </void-popover-trigger>
          <void-popover-content>
            <void-scroll-area max-height="16rem">
              <void-stack>
                <For each={rest()}>
                  {(m) => (
                    <div>
                      <Mark of={m} />
                    </div>
                  )}
                </For>
              </void-stack>
            </void-scroll-area>
          </void-popover-content>
        </void-popover>
      </Show>
      <Show when={all().length === 0}>
        <span data-void-type="caption">No tag</span>
      </Show>
    </void-actions>
  );
}

function Mark(props: { of: ImageManifest['tags'][number] | ImageManifest['pins'][number] }) {
  const m = props.of;
  return 'pinName' in m ? (
    <void-badge size="sm" color="info" title={`Kept by the pin ${m.pinName}`}>
      {kindName(m.kind)} pin: {shortName(m.pinName)}
    </void-badge>
  ) : (
    <void-badge size="sm" variant="outline" title={m.pullRef}>
      {shortName(m.name)}
      {m.protected ? ' (immutable)' : ''}
    </void-badge>
  );
}

function Images(props: { client: Client; id: string }) {
  const list = createList(
    () => props.id,
    (page, signal) => props.client.images(props.id, page, signal),
  );
  const [pinning, setPinning] = createSignal('');
  return (
    <>
      <ListTable
        list={list}
        label="Images"
        search="Search tags and digests"
        empty="No images pushed yet."
        head={
          <>
            <th data-stack="title">Tags</th>
            <th>Digest</th>
            <th>Platforms</th>
            <th data-align="end">Size</th>
            <th>Pushed</th>
            <th data-stack="actions">Actions</th>
          </>
        }
      >
        {(i: ImageManifest) => (
          <tr>
            <td>
              {/* Actions right in a cell don't wrap, and tags can be long. */}
              <div>
                <Marks image={i} />
              </div>
            </td>
            <td>
              <span data-void-type="code" title={i.digest}>
                {shortDigest(i.digest)}
              </span>
            </td>
            <td>{platforms(i)}</td>
            <td data-align="end">{bytes(i.sizeBytes)}</td>
            <td>
              <void-row-text>
                <span>{moment(i.pushedAt)}</span>
                <Who client={props.client} principal={i.pushedBy} caption />
              </void-row-text>
            </td>
            <td>
              <Button size="sm" variant="ghost" label={`Pin ${i.tags[0]?.name ?? shortDigest(i.digest)}`} onPress={() => setPinning(i.digest)}>
                Pin
              </Button>
            </td>
          </tr>
        )}
      </ListTable>
      <Show when={pinning()} keyed>
        {(digest: string) => <PinDialog client={props.client} id={props.id} digest={digest} saved={list.reload} onClose={() => setPinning('')} />}
      </Show>
    </>
  );
}

function Pins(props: { client: Client; id: string }) {
  const list = createList(
    () => props.id,
    (page, signal) => props.client.pins(props.id, page, signal),
  );
  const [asking, setAsking] = createSignal<{ do: 'create' } | { do: 'edit' | 'delete'; pin: ImagePin } | undefined>(undefined);
  const chosen = () => {
    const a = asking();
    return a && a.do !== 'create' ? a.pin : undefined;
  };
  const close = () => setAsking(undefined);
  return (
    <void-stack>
      <void-section-head>
        <p>Pins protect an image from cleanup even if its tags are removed.</p>
        <void-actions>
          <Button size="sm" variant="filled" onPress={() => setAsking({ do: 'create' })}>
            New pin
          </Button>
        </void-actions>
      </void-section-head>
      <ListTable
        list={list}
        label="Pins"
        search="Search pins"
        empty="No pinned images yet."
        head={
          <>
            <th data-stack="title">Name</th>
            <th>Kind</th>
            <th>Digest</th>
            <th>Note</th>
            <th>Changed</th>
            <th data-stack="actions">Actions</th>
          </>
        }
      >
        {(p: ImagePin) => (
          <tr>
            <td>{p.pinName}</td>
            <td>
              <void-badge size="sm" variant="outline">
                {kindName(p.kind)}
              </void-badge>
            </td>
            <td>
              <span data-void-type="code" title={p.digest}>
                {shortDigest(p.digest)}
              </span>
            </td>
            <td>{p.note || UNKNOWN}</td>
            <td>
              <void-row-text>
                <span>{moment(p.updatedAt)}</span>
                <span data-void-type="caption">Revision {String(p.revision)}</span>
                <Who client={props.client} principal={p.updatedBy} caption />
              </void-row-text>
            </td>
            <td>
              <void-actions>
                <Button size="sm" variant="ghost" label={`Edit ${p.pinName}`} onPress={() => setAsking({ do: 'edit', pin: p })}>
                  Edit
                </Button>
                <Button size="sm" variant="ghost" color="error" label={`Delete ${p.pinName}`} onPress={() => setAsking({ do: 'delete', pin: p })}>
                  Delete
                </Button>
              </void-actions>
            </td>
          </tr>
        )}
      </ListTable>
      <Switch>
        <Match when={asking()?.do === 'create'}>
          <PinDialog client={props.client} id={props.id} saved={list.reload} onClose={close} />
        </Match>
        <Match when={asking()?.do === 'edit'}>
          <PinDialog client={props.client} id={props.id} pin={chosen()} saved={list.reload} onClose={close} />
        </Match>
        <Match when={asking()?.do === 'delete'}>
          <DeleteDialog
            what={`the pin ${chosen()?.pinName}`}
            run={async () => {
              const pin = chosen()!;
              await props.client.deletePin(props.id, pin.pinName, pin.revision);
              list.reload();
            }}
            onClose={close}
          >
            Without a pin, this image is kept only by its tags or other pins. Unreferenced images are removed during cleanup.
          </DeleteDialog>
        </Match>
      </Switch>
    </void-stack>
  );
}

/** Makes a pin, or changes the one that is given at the revision it was read at. */
function PinDialog(props: { client: Client; id: string; pin?: ImagePin; digest?: string; saved: () => void; onClose: () => void }) {
  const was = props.pin;
  const [name, setName] = createSignal(was?.pinName ?? '');
  const [digest, setDigest] = createSignal(was?.digest ?? props.digest ?? '');
  const [kind, setKind] = createSignal(String(was?.kind ?? ImagePinKind.DEPLOYED));
  const [note, setNote] = createSignal(was?.note ?? '');
  const [owner, setOwner] = createSignal('');
  const refusals = createRefusals(
    {
      pin_name: 'Use up to 128 lowercase letters, digits, dots, hyphens and underscores, with a letter or digit first.',
      digest: 'Enter a whole digest: sha256: and 64 digits from 0 to f.',
      note: 'This note is too long.',
      owner_scope: "Enter how the pin's name starts, up to a dot, hyphen or underscore.",
    },
    {
      [FactoryErrorCode.ALREADY_EXISTS]: { field: 'pin_name', words: 'This name is taken.' },
      [FactoryErrorCode.MANIFEST_NOT_FOUND]: { field: 'digest', words: 'This repository has no image with this digest.' },
    },
  );
  let key = crypto.randomUUID();
  let asked = '';
  const run = async () => {
    const pin = { digest: digest().trim(), kind: Number(kind()) as ImagePinKind, note: note() };
    if (was) {
      await props.client.updatePin(props.id, was.pinName, pin, was.revision);
    } else {
      const now = JSON.stringify([name(), pin, owner()]);
      if (asked && asked !== now) key = crypto.randomUUID();
      asked = now;
      await props.client.createPin(props.id, name().trim(), pin, owner().trim(), key);
    }
    props.saved();
  };
  return (
    <ActionDialog
      title={was ? `Change the pin ${was.pinName}` : 'New pin'}
      action={was ? 'Save' : 'Pin'}
      disabled={!name().trim() || !digest().trim()}
      refusals={refusals}
      run={run}
      onClose={props.onClose}
    >
      <Show when={!was}>
        <Text
          label="Name"
          helper="Such as production or berlin.deployed."
          error={refusals.at('pin_name')}
          required
          value={name()}
          onInput={refusals.edit('pin_name', setName)}
        />
      </Show>
      <Text
        label="Digest"
        helper="The image to keep, as sha256:…"
        error={refusals.at('digest')}
        required
        value={digest()}
        onInput={refusals.edit('digest', setDigest)}
      />
      <Choice label="Kind" value={kind()} options={KINDS} onChange={setKind} />
      <Text label="Note" helper="Optional." error={refusals.at('note')} value={note()} onInput={refusals.edit('note', setNote)} />
      <Show when={!was}>
        <Text
          label="Owner prefix"
          helper="Optional. The pin prefix of a grant whose holder may change this pin too. Without it only admins may."
          error={refusals.at('owner_scope')}
          value={owner()}
          onInput={refusals.edit('owner_scope', setOwner)}
        />
      </Show>
    </ActionDialog>
  );
}

function Policy(props: { client: Client; id: string }) {
  const { answer, reload } = createQuery(
    () => props.id,
    (id, signal) => props.client.policy(id, signal),
  );
  return (
    <>
      <Trouble answer={answer()} reload={reload} />
      <Show when={answer().data} keyed>
        {(policy: TagPolicy) => <PolicyForm client={props.client} id={props.id} policy={policy} saved={reload} />}
      </Show>
    </>
  );
}

function PolicyForm(props: { client: Client; id: string; policy: TagPolicy; saved: () => void }) {
  const was = props.policy;
  const before = was.immutablePatterns.join('\n');
  const [text, setText] = createSignal(before);
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const refusals = createRefusals({
    immutable_patterns: () =>
      patterns().length > 100 ? 'Use up to 100 patterns.' : 'Use letters, digits, dots, hyphens and underscores, and * for any text.',
  });
  const patterns = () =>
    text()
      .split('\n')
      .map((p) => p.trim())
      .filter(Boolean);
  const save = async (e: Event) => {
    e.preventDefault();
    if (busy()) return;
    setBusy(true);
    setError('');
    refusals.clear();
    try {
      await props.client.setPolicy(props.id, patterns(), was.revision);
      props.saved();
    } catch (err) {
      if (!refusals.take(err)) setError(problem(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <form onSubmit={save}>
      <void-stack gap="stack">
        <void-field label="Immutable tag patterns" error={refusals.at('immutable_patterns')}>
          <void-textarea autosize rows={4} max-rows={16} prop:value={text()} ref={on<{ value: string }>('void-input', (d) => refusals.edit('immutable_patterns', setText)(d.value))} />
          <void-field-helper>One per line, such as v*. Tags that match can be made, but not moved or deleted, and what they lead to is kept.</void-field-helper>
        </void-field>
        <span data-void-type="caption">
          Revision {String(was.revision)} · changed {moment(was.updatedAt)}
        </span>
        <Show when={error()}>
          <Notice color="error" title="The policy wasn't saved">
            {error()}
          </Notice>
        </Show>
        <void-actions>
          <void-button type="submit" variant="filled" prop:disabled={busy() || patterns().join('\n') === before}>
            {busy() ? 'Saving…' : 'Save patterns'}
          </void-button>
          <Button variant="ghost" onPress={props.saved}>
            Reload
          </Button>
        </void-actions>
      </void-stack>
    </form>
  );
}
