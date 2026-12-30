// SPDX-License-Identifier: Apache-2.0
import { createSignal, For, Match, onCleanup, Show, Switch, useContext } from 'solid-js';
import { CAPABILITIES, type APIKey, type Capability, type Client, type Grant, type Namespace, type NewGrant, type Page, type Repository } from './client';
import { on } from './events';
import { moment, shortPrincipal } from './format';
import { NavContext } from './nav';
import { createQuery } from './query';
import type { AccessTab } from './route';
import { ActionDialog, Button, Choice, createList, createRefusals, DeleteDialog, ListTable, Text, Trouble, TYPING, Who } from './ui';

const ABOUT: Record<Capability, string> = {
  'registry:read': 'Read: pull images',
  'registry:write': 'Write: push images',
  'registry:admin': 'Admin: manage it and its grants',
  'registry:gc': 'GC: collect garbage',
  'registry:pin': 'Pin: manage the pins below a prefix',
};

/** Who may do what, and the keys that robots sign in with. */
export function Access(props: { client: Client; tab: AccessTab }) {
  const nav = useContext(NavContext);
  return (
    <void-section>
      <void-section-head>
        <h2>Access</h2>
      </void-section-head>
      <void-tabs variant="underline" prop:value={props.tab} ref={on<{ value: string }>('void-change', (d) => nav.go({ view: d.value as AccessTab }))}>
        <void-tabs-list>
          <void-tabs-trigger value="grants">Grants</void-tabs-trigger>
          <void-tabs-trigger value="keys">API keys</void-tabs-trigger>
        </void-tabs-list>
        <void-tabs-content value="grants">
          <Show when={props.tab === 'grants'}>
            <Grants client={props.client} />
          </Show>
        </void-tabs-content>
        <void-tabs-content value="keys">
          <Show when={props.tab === 'keys'}>
            <Keys client={props.client} />
          </Show>
        </void-tabs-content>
      </void-tabs>
    </void-section>
  );
}

function Grants(props: { client: Client }) {
  const list = createList(
    () => 'grants',
    (page, signal) => props.client.grants(page, signal),
  );
  const [asking, setAsking] = createSignal<{ do: 'create' } | { do: 'rotate' | 'delete'; grant: Grant } | undefined>(undefined);
  const chosen = () => {
    const a = asking();
    return a && a.do !== 'create' ? a.grant : undefined;
  };
  const close = () => setAsking(undefined);
  return (
    <void-stack>
      <void-section-head>
        <p>Grant a user, API key, client certificate, or project access to registries.</p>
        <void-actions>
          <Button variant="filled" size="sm" onPress={() => setAsking({ do: 'create' })}>
            New grant
          </Button>
        </void-actions>
      </void-section-head>
      <ListTable
        list={list}
        label="Grants"
        search="Search principals, capabilities, prefixes and IDs"
        empty="No grants to manage."
        head={
          <>
            <th data-stack="title">Principal</th>
            <th>Capability</th>
            <th>Where</th>
            <th>Pin prefix</th>
            <th>Granted</th>
            <th data-stack="actions">Actions</th>
          </>
        }
      >
        {(g: Grant) => (
          <tr>
            <td>
              <void-row-text>
                <Who client={props.client} principal={g.principal} />
              </void-row-text>
            </td>
            <td>
              <void-badge size="sm" variant="outline" color={g.capability === 'registry:admin' ? 'warning' : 'default'}>
                {g.capability}
              </void-badge>
            </td>
            <td>
              <Where client={props.client} grant={g} />
            </td>
            <td>{g.pin_prefix ? <span data-void-type="code">{g.pin_prefix}</span> : '—'}</td>
            <td>
              <void-row-text>
                <span>{moment(g.created_at)}</span>
                <Who client={props.client} principal={g.created_by} caption />
              </void-row-text>
            </td>
            <td>
              <void-actions>
                <Show when={g.capability === 'registry:pin'}>
                  <Button size="sm" variant="ghost" label={`Rotate the grant of ${g.principal}`} onPress={() => setAsking({ do: 'rotate', grant: g })}>
                    Rotate
                  </Button>
                </Show>
                <Button
                  size="sm"
                  variant="ghost"
                  color="error"
                  label={`Revoke ${g.capability} of ${g.principal}`}
                  onPress={() => setAsking({ do: 'delete', grant: g })}
                >
                  Revoke
                </Button>
              </void-actions>
            </td>
          </tr>
        )}
      </ListTable>
      <Switch>
        <Match when={asking()?.do === 'create'}>
          <GrantDialog client={props.client} saved={list.reload} onClose={close} />
        </Match>
        <Match when={asking()?.do === 'rotate'}>
          <RotateDialog client={props.client} grant={chosen()!} saved={list.reload} onClose={close} />
        </Match>
        <Match when={asking()?.do === 'delete'}>
          <DeleteDialog
            what={`${chosen()?.capability} of ${chosen()?.principal}`}
            action="Revoke"
            run={async () => {
              await props.client.deleteGrant(chosen()!.grant_id);
              list.reload();
            }}
            onClose={close}
          >
            This takes effect immediately, including for active sessions.
          </DeleteDialog>
        </Match>
      </Switch>
    </void-stack>
  );
}

/** Where a grant applies, by name if that can be found out. */
function Where(props: { client: Client; grant: Grant }) {
  const g = props.grant;
  const id = g.image_repo_id || g.namespace_id;
  if (!id) return <void-badge size="sm">Whole service</void-badge>;
  const { answer } = createQuery(
    () => id,
    () => (g.image_repo_id ? props.client.repositoryName(id) : props.client.namespaceName(id)),
  );
  return (
    <void-row-text>
      <span title={id}>{answer().data ?? id}</span>
      <span data-void-type="caption">{g.image_repo_id ? 'Repository' : 'Namespace'}</span>
    </void-row-text>
  );
}

const FOUND = 20;

/** Finds one thing among any number: what is typed is searched for by the service. */
function Finder<T>(props: {
  label: string;
  /** Where to search. */
  of: string;
  ask: (q: string, signal: AbortSignal) => Promise<Page<T>>;
  option: (item: T) => { value: string; label: string };
  value: string;
  onChange: (value: string) => void;
  helper?: string;
  error?: string;
  disabled?: boolean;
  /** Takes what is typed as it is too, so what is found is only suggested. */
  free?: boolean;
  placeholder?: string;
}) {
  const [chosen, setChosen] = createSignal('');
  const [typed, setTyped] = createSignal('');
  const [q, setQ] = createSignal('');
  let timer: ReturnType<typeof setTimeout> | undefined;
  onCleanup(() => clearTimeout(timer));
  const { answer, reload } = createQuery(
    () => JSON.stringify([props.of, q()]),
    async (key, signal): Promise<Page<T>> => {
      const [, text] = JSON.parse(key) as [string, string];
      return text ? props.ask(text, signal) : { items: [], next: '' };
    },
  );
  return (
    <>
      <void-field
        label={props.label}
        helper={answer().data?.next ? `The first ${FOUND} matches are listed. Type more to find others.` : props.helper}
        error={props.error}
        required
      >
        <void-combobox
          manual
          allow-custom={props.free}
          autofocus={props.free}
          required
          placeholder={props.placeholder ?? `Search for a ${props.label.toLowerCase()}`}
          prop:value={props.free ? chosen() : props.value}
          prop:disabled={props.disabled ?? false}
          prop:loading={typed() !== q() || answer().loading}
          ref={[
            on<{ value: string }>('void-input', (d) => {
              const text = d.value.trim();
              setTyped(text);
              if (props.free) props.onChange(text);
              clearTimeout(timer);
              timer = setTimeout(() => setQ(text), TYPING);
            }),
            on<{ value: string }>('void-change', (d) => {
              setChosen(d.value);
              props.onChange(d.value);
            }),
          ]}
        >
          <void-combobox-content>
            <For each={answer().data?.items.map(props.option) ?? []} keyed={(o) => o.value}>
              {(o) => <void-option value={o().value}>{o().label}</void-option>}
            </For>
          </void-combobox-content>
        </void-combobox>
      </void-field>
      <Trouble answer={answer()} reload={reload} />
    </>
  );
}

const PREFIX_WORDS = 'Use lowercase letters, digits, dots, hyphens and underscores, with a dot, hyphen or underscore at the end.';

/** What is wrong with a principal that the service refused. */
const principalWords = (principal: string) =>
  /^project:\S/.test(principal.trim())
    ? 'A project can only be granted access to its own namespaces.'
    : 'Start with user:, key:, mtls: or project:, followed by a name or ID.';

function GrantDialog(props: { client: Client; saved: () => void; onClose: () => void }) {
  const [principal, setPrincipal] = createSignal('');
  const [capability, setCapability] = createSignal<Capability>('registry:read');
  const [where, setWhere] = createSignal('repository');
  const [ns, setNs] = createSignal('');
  const [repo, setRepo] = createSignal('');
  const [prefix, setPrefix] = createSignal('');
  const onService = () => capability() === 'registry:admin' || capability() === 'registry:gc';
  const places = () => [
    { value: 'repository', label: 'One repository' },
    { value: 'namespace', label: 'A namespace, with all its repositories' },
    ...(onService() ? [{ value: 'service', label: 'The whole service' }] : []),
  ];
  const ready = () =>
    principal().trim() !== '' &&
    (where() === 'service' || (where() === 'namespace' ? ns() : repo()) !== '') &&
    (capability() !== 'registry:pin' || prefix().trim() !== '');
  const refusals = createRefusals({ principal: () => principalWords(principal()), pin_prefix: PREFIX_WORDS });
  const run = async () => {
    const grant: NewGrant = { principal: principal().trim(), capability: capability() };
    if (where() === 'namespace') grant.namespace_id = ns();
    if (where() === 'repository') grant.image_repo_id = repo();
    if (capability() === 'registry:pin') grant.pin_prefix = prefix().trim();
    await props.client.createGrant(grant);
    props.saved();
  };
  return (
    <ActionDialog title="New grant" action="Grant" disabled={!ready()} refusals={refusals} run={run} onClose={props.onClose}>
      <Finder
        label="Principal"
        of="principals"
        free
        placeholder="Search for a key, or enter a principal"
        helper="The name of an API key, or user:<sub>, mtls:<name> or project:<id>."
        error={refusals.at('principal')}
        ask={async (q, signal) => (/^(user|mtls|project):/.test(q) ? { items: [], next: '' } : props.client.keys({ q, token: '', size: FOUND }, signal))}
        option={(k: APIKey) => ({ value: k.principal, label: `${k.name} (${shortPrincipal(k.principal)})` })}
        value={principal()}
        onChange={refusals.edit('principal', setPrincipal)}
      />
      <Choice
        label="Capability"
        value={capability()}
        options={CAPABILITIES.map((c) => ({ value: c, label: ABOUT[c] }))}
        onChange={(v) => {
          setCapability(v as Capability);
          if (where() === 'service' && v !== 'registry:admin' && v !== 'registry:gc') setWhere('repository');
        }}
      />
      <Show when={capability() === 'registry:pin'}>
        <Text
          label="Pin prefix"
          helper="Such as berlin. with a dot, underscore or hyphen at its end. No two grants in the same place may overlap."
          error={refusals.at('pin_prefix')}
          required
          value={prefix()}
          onInput={refusals.edit('pin_prefix', setPrefix)}
        />
      </Show>
      <Choice label="Where" value={where()} options={places()} onChange={setWhere} />
      <Show when={where() !== 'service'}>
        <Finder
          label="Namespace"
          of="namespaces"
          ask={(q, signal) => props.client.namespaces({ q, token: '', size: FOUND }, signal)}
          option={(n: Namespace) => ({ value: n.namespace_id, label: n.slug })}
          value={ns()}
          onChange={(v) => {
            setNs(v);
            setRepo('');
          }}
        />
      </Show>
      <Show when={where() === 'repository'}>
        <Finder
          label="Repository"
          of={ns()}
          disabled={!ns()}
          helper={ns() ? undefined : 'Choose its namespace first.'}
          ask={(q, signal) => props.client.repositories(ns(), { q, token: '', size: FOUND }, signal)}
          option={(r: Repository) => ({ value: r.image_repo_id, label: r.name })}
          value={repo()}
          onChange={setRepo}
        />
      </Show>
    </ActionDialog>
  );
}

/** Gives the pins of a grant to another principal, in one step. */
function RotateDialog(props: { client: Client; grant: Grant; saved: () => void; onClose: () => void }) {
  const was = props.grant;
  const [principal, setPrincipal] = createSignal('');
  const refusals = createRefusals({ principal: () => principalWords(principal()) });
  const run = async () => {
    await props.client.createGrant({
      principal: principal().trim(),
      capability: 'registry:pin',
      ...(was.image_repo_id ? { image_repo_id: was.image_repo_id } : { namespace_id: was.namespace_id }),
      pin_prefix: was.pin_prefix,
      replaces_grant_id: was.grant_id,
    });
    props.saved();
  };
  return (
    <ActionDialog title={`Rotate the grant for ${was.pin_prefix}`} action="Rotate" disabled={!principal().trim()} refusals={refusals} run={run} onClose={props.onClose}>
      <p>
        The new principal gets all pins below {was.pin_prefix}, and {was.principal} loses them, in the same step.
      </p>
      <Text
        label="New principal"
        helper="Such as key:<id> of a new API key."
        error={refusals.at('principal')}
        required
        value={principal()}
        onInput={refusals.edit('principal', setPrincipal)}
      />
    </ActionDialog>
  );
}

function Keys(props: { client: Client }) {
  const list = createList(
    () => 'keys',
    (page, signal) => props.client.keys(page, signal),
  );
  const [creating, setCreating] = createSignal(false);
  const [made, setMade] = createSignal<APIKey | undefined>(undefined);
  const [revoking, setRevoking] = createSignal<APIKey | undefined>(undefined);
  return (
    <void-stack>
      <void-section-head>
        <p>Use API keys for docker login and API authentication.</p>
        <void-actions>
          <Button variant="filled" size="sm" onPress={() => setCreating(true)}>
            New API key
          </Button>
        </void-actions>
      </void-section-head>
      <Show when={made()} keyed>
        {(k: APIKey) => (
          <void-alert color="success">
            <void-alert-title>{k.name} created — copy the key now</void-alert-title>
            <void-alert-description>
              <void-stack>
                <span>This key won't be shown again. Grant permissions to principal {k.principal}.</span>
                <void-code wrap>
                  <void-code-title>API key</void-code-title>
                  <void-code-copy>
                    <button type="button" aria-label="Copy the API key" />
                  </void-code-copy>
                  <pre>
                    <code>{k.key}</code>
                  </pre>
                </void-code>
              </void-stack>
            </void-alert-description>
            <void-alert-actions>
              <Button size="sm" onPress={() => setMade(undefined)}>
                I have copied it
              </Button>
            </void-alert-actions>
          </void-alert>
        )}
      </Show>
      <ListTable
        list={list}
        label="API keys"
        search="Search names and principals"
        empty="No API keys to show."
        head={
          <>
            <th data-stack="title">Name</th>
            <th>Signs in as</th>
            <th>Created</th>
            <th>Expires</th>
            <th data-stack="actions">Actions</th>
          </>
        }
      >
        {(k: APIKey) => (
          <tr>
            <td>{k.name}</td>
            <td>
              <span data-void-type="code">{k.principal}</span>
            </td>
            <td>
              <void-row-text>
                <span>{moment(k.created_at)}</span>
                <Who client={props.client} principal={k.created_by} caption />
              </void-row-text>
            </td>
            <td>{k.expires_at ? moment(k.expires_at) : 'Never'}</td>
            <td>
              <Button size="sm" variant="ghost" color="error" label={`Revoke ${k.name}`} onPress={() => setRevoking(k)}>
                Revoke
              </Button>
            </td>
          </tr>
        )}
      </ListTable>
      <Show when={creating()}>
        <KeyDialog
          client={props.client}
          made={(k) => {
            setMade(k);
            list.reload();
          }}
          onClose={() => setCreating(false)}
        />
      </Show>
      <Show when={revoking()} keyed>
        {(k: APIKey) => (
          <DeleteDialog
            what={k.name}
            action="Revoke"
            run={async () => {
              await props.client.deleteKey(k.key_id);
              list.reload();
            }}
            onClose={() => setRevoking(undefined)}
          >
            Clients using this key will immediately lose access. This can't be undone.
          </DeleteDialog>
        )}
      </Show>
    </void-stack>
  );
}

function KeyDialog(props: { client: Client; made: (key: APIKey) => void; onClose: () => void }) {
  const [name, setName] = createSignal('');
  const [personal, setPersonal] = createSignal(false);
  const [expires, setExpires] = createSignal('');
  const refusals = createRefusals({ name: 'Use up to 255 characters.', expires_at: 'Choose a day that is not over yet.' });
  const run = async () =>
    // Until the end of that day, where the person is.
    props.made(await props.client.createKey(name().trim(), personal(), expires() ? new Date(`${expires()}T23:59:59`).toISOString() : undefined));
  return (
    <ActionDialog title="New API key" action="Create" disabled={!name().trim()} refusals={refusals} run={run} onClose={props.onClose}>
      <Text
        label="Name"
        helper="A short label, such as ci."
        error={refusals.at('name')}
        required
        value={name()}
        onInput={refusals.edit('name', setName)}
      />
      <Text
        label="Expiration date"
        helper="Optional. Leave blank so the key never expires."
        error={refusals.at('expires_at')}
        type="date"
        value={expires()}
        onInput={refusals.edit('expires_at', setExpires)}
      />
      <void-stack>
        <void-checkbox prop:checked={personal()} ref={on<{ checked: boolean }>('void-change', (d) => setPersonal(d.checked))}>
          Use my personal permissions
        </void-checkbox>
        <span data-void-type="caption">Leave unchecked to create a robot key with no permissions until you add grants.</span>
      </void-stack>
    </ActionDialog>
  );
}
