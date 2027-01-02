// SPDX-License-Identifier: Apache-2.0
// How blobs are stored and backed up. Everything about keys that is shown here
// is whether there are any, and the ID of the one in use: the keys themselves
// are only in a file of the service.
import type { JSX } from '@solidjs/web';
import { createSignal, For, Match, Show, Switch } from 'solid-js';
import type { Client, Queued, Settings, StorageMode, StorageStatus } from './client';
import { on } from './events';
import { bytes, count, plural, span } from './format';
import { createQuery } from './query';
import { FortRetention } from './retention';
import { ActionDialog, Button, createRefusals, Notice, problem, Trouble } from './ui';

const POLL = 5_000;

const MODES: { value: StorageMode; label: string }[] = [
  { value: 'local', label: 'Local disk only' },
  { value: 'dual', label: 'Local disk, copied to object storage' },
  { value: 's3', label: 'Object storage only' },
  { value: 'db', label: 'Database' },
];

const blobs = (n: number, size: number) => `${plural(n, 'blob')} (${bytes(size)})`;
const backups = (n: number, size: number) => `${plural(n, 'encrypted backup')} (${bytes(size)})`;

type Asking = 'on' | 'off' | 'convert' | 'hydrate' | undefined;

export function Storage(props: { client: Client }) {
  const status = createQuery(
    () => 'status',
    (_, signal) => props.client.storage(signal),
    POLL,
  );
  const settings = createQuery(
    () => 'settings',
    (_, signal) => props.client.settings(signal),
  );
  const refresh = () => {
    status.reload();
    settings.reload();
  };
  return (
    <>
      <Trouble answer={status.answer()} reload={refresh} />
      <Show when={!settings.answer().error || settings.answer().error!.status !== status.answer().error?.status}>
        <Trouble answer={settings.answer()} reload={refresh} />
      </Show>
      <Show when={status.answer().loading && !status.answer().data}>
        <void-stack aria-busy="true">
          <void-skeleton />
          <void-skeleton />
          <void-skeleton />
        </void-stack>
      </Show>
      <Show when={status.answer().data}>
        <Status status={status.answer().data!} />
        <Backup client={props.client} status={status.answer().data!} changed={refresh} />
      </Show>
      <Show when={settings.answer().data} keyed>
        {(now: Settings) => <SettingsForm client={props.client} settings={now} changed={refresh} />}
      </Show>
      <Show when={settings.answer().data}>
        <FortRetention client={props.client} />
      </Show>
    </>
  );
}

function Status(props: { status: StorageStatus }) {
  const s = () => props.status;
  return (
    <>
      <Show when={s().durability_incidents > 0}>
        <void-alert color="error" variant="filled">
          <void-alert-title>
            Durability incident: content was found missing {count(s().durability_incidents)} {s().durability_incidents === 1 ? 'time' : 'times'}
          </void-alert-title>
          <void-alert-description>
            At least one blob has no good copy anywhere. Look for DURABILITY INCIDENT in the service's log, which names it, and push that image again to repair
            it. This counts since the service last started.
          </void-alert-description>
        </void-alert>
      </Show>
      <void-section>
        <void-section-head>
          <h2>Status</h2>
          <Switch fallback={<void-state color="success">Up to date</void-state>}>
            <Match when={s().stalled}>
              <void-state color="error">Replication stalled</void-state>
            </Match>
            <Match when={s().pending_blobs > 0}>
              <void-state color="info" pulse>
                Replicating
              </void-state>
            </Match>
            <Match when={s().storage_mode === 'local' || s().storage_mode === 'db'}>
              <void-state>No offsite backup</void-state>
            </Match>
          </Switch>
        </void-section-head>
        <void-description-list layout="grid" columns="4">
          <dl>
            <Fact name="Storage mode" value={MODES.find((m) => m.value === s().storage_mode)?.label ?? s().storage_mode} />
            <Fact name="All content" value={blobs(s().total_blobs, s().total_bytes)} />
            <Fact name="Encrypted in object storage" value={blobs(s().encrypted_blobs, s().encrypted_bytes)} />
            <Fact name="Plaintext in object storage" value={blobs(s().plaintext_remote_blobs, s().plaintext_remote_bytes)} />
            <Fact name="Not in object storage" value={blobs(s().unsynced_blobs, s().unsynced_bytes)} />
            <Fact name="Waiting to be copied" value={blobs(s().pending_blobs, s().pending_bytes)} />
            <Fact name="Longest wait" value={s().pending_blobs > 0 ? span(s().oldest_age_seconds) : 'Nothing waits'} />
            <Fact name="Failing copies" value={count(s().failed_replications)} bad={s().failed_replications > 0} />
            <Fact name="Plaintext objects to delete" value={count(s().pending_plaintext_removals)} />
            <Fact name="Failed deletions" value={count(s().failed_plaintext_removals)} bad={s().failed_plaintext_removals > 0} />
            <Fact name="Durability incidents" value={count(s().durability_incidents)} bad={s().durability_incidents > 0} />
            <Fact name="Encryption key in use" value={s().active_key_id || 'None'} />
          </dl>
        </void-description-list>
      </void-section>
    </>
  );
}

function Fact(props: { name: string; value: string; bad?: boolean }) {
  return (
    <div>
      <dt>{props.name}</dt>
      <dd>
        <Show when={props.bad} fallback={props.value}>
          <void-state color="error">{props.value}</void-state>
        </Show>
      </dd>
    </div>
  );
}

/** Why the switch can't be used, or "". What is on can always be turned off. */
function blocked(s: StorageStatus): JSX.Element {
  if (s.encrypt_remote_blobs) return '';
  if (!s.encryption_configured) {
    return (
      <>
        Not available: the service has no encryption keys. Start it with <code style={{ 'white-space': 'nowrap' }}>--s3-encryption-key-file</code> to use this.
      </>
    );
  }
  if (s.storage_mode === 's3') {
    return 'Not available while object storage has the only copy, since clients can only download from it directly. Set the storage mode to “Local disk, copied to object storage” first.';
  }
  if (s.storage_mode === 'local' || s.storage_mode === 'db') return 'Not available without an offsite backup. Set the storage mode to “Local disk, copied to object storage” first.';
  return '';
}

function Backup(props: { client: Client; status: StorageStatus; changed: () => void }) {
  const s = () => props.status;
  const [asking, setAsking] = createSignal<Asking>(undefined);
  const [hydrating, setHydrating] = createSignal<Queued | undefined>(undefined);
  // What there is to convert just after encryption was turned off.
  const [left, setLeft] = createSignal<StorageStatus | undefined>(undefined);
  const [trouble, setTrouble] = createSignal('');
  const close = () => setAsking(undefined);

  const turnOn = async () => {
    await props.client.changeSettings({ encrypt_remote_blobs: true });
    props.changed();
  };
  const turnOff = async () => {
    await props.client.changeSettings({ encrypt_remote_blobs: false });
    props.changed();
    try {
      const now = await props.client.storage();
      if (now.encrypted_blobs > 0) setLeft(now);
    } catch (err) {
      setTrouble(`Encryption is off for new backups, but what is still encrypted isn't known: ${problem(err)}`);
    }
  };
  const convert = async () => {
    await props.client.decrypt();
    props.changed();
  };
  const hydrate = async () => {
    setHydrating(await props.client.hydrate());
    props.changed();
  };

  return (
    <void-section>
      <void-section-head>
        <h2>Encrypted offsite backup</h2>
      </void-section-head>
      <Show when={trouble()}>
        <Notice color="warning" title="Refresh to see what is left">
          {trouble()}
        </Notice>
      </Show>
      <void-rows>
        <void-row>
          <void-row-text>
            <span>Encrypt backups in object storage</span>
            <void-stack>
              <span data-void-type="caption">
                <Show
                  when={blocked(s())}
                  fallback="Encrypts backups before uploading to object storage. Encrypted blobs are served from local disk rather than direct R2 redirects."
                >
                  {blocked(s())} Direct downloads from R2 (307) are disabled for objects while they are encrypted: pulls are served from the local disk.
                </Show>
              </span>
              <Encrypting status={s()} />
            </void-stack>
          </void-row-text>
          <void-switch
            aria-label="Encrypt backups in object storage"
            prop:checked={s().encrypt_remote_blobs}
            prop:disabled={blocked(s()) !== ''}
            ref={on<{ checked: boolean }>('void-change', (d, el) => {
              // It shows what is so, and that changes only once it is confirmed.
              (el as HTMLElement & { checked: boolean }).checked = s().encrypt_remote_blobs;
              if (d.checked !== s().encrypt_remote_blobs) setAsking(d.checked ? 'on' : 'off');
            })}
          />
        </void-row>
        <Show when={!s().encrypt_remote_blobs && s().encrypted_blobs > 0}>
          <void-row>
            <void-row-text>
              <span>{backups(s().encrypted_blobs, s().encrypted_bytes)} remain</span>
              <void-stack>
                <span data-void-type="caption">
                  Direct R2 downloads remain unavailable for these blobs, and their encryption keys are still needed.
                  {s().storage_mode === 'dual' ? '' : ' Converting them needs the storage mode with copies.'}
                </span>
                <Decrypting status={s()} />
              </void-stack>
            </void-row-text>
            <Show when={s().pending_decrypt_blobs === 0} fallback={<void-state color="info" pulse>Converting</void-state>}>
              <Button size="sm" color="warning" disabled={s().storage_mode !== 'dual'} onPress={() => setAsking('convert')}>
                Convert to plaintext
              </Button>
            </Show>
          </void-row>
        </Show>
        <void-row>
          <void-row-text>
            <span>Hydrate missing local blobs</span>
            <span data-void-type="caption">Downloads missing blobs from object storage to restore the local disk.</span>
          </void-row-text>
          <Button size="sm" disabled={s().storage_mode !== 'dual'} onPress={() => setAsking('hydrate')}>
            Hydrate
          </Button>
        </void-row>
      </void-rows>
      <Show when={hydrating()} keyed>
        {(q: Queued) => (
          <Notice color="info" title={q.queued_blobs === 0 ? 'No blob is missing on the local disk' : `Fetching ${blobs(q.queued_blobs, q.queued_bytes)}`}>
            {q.queued_blobs === 0
              ? 'There is nothing to fetch.'
              : 'Running in the background. If any downloads fail, run Hydrate again to retry remaining blobs.'}
          </Notice>
        )}
      </Show>

      <Switch>
        <Match when={asking() === 'on'}>
          <ActionDialog title="Encrypt the offsite backup?" action="Encrypt backups" run={turnOn} onClose={close}>
            <p>
              {blobs(s().plaintext_remote_blobs + s().unsynced_blobs, s().plaintext_remote_bytes + s().unsynced_bytes)} will be encrypted and uploaded:{' '}
              {blobs(s().plaintext_remote_blobs, s().plaintext_remote_bytes)} that are in object storage as plaintext, and{' '}
              {blobs(s().unsynced_blobs, s().unsynced_bytes)} that are not there yet.
            </p>
            <Cost blobs={s().plaintext_remote_blobs + s().unsynced_blobs} bytes={s().plaintext_remote_bytes + s().unsynced_bytes} />
            <p>
              Direct downloads from R2 stop for encrypted objects. Keep a copy of the key file away from this machine: without it, nobody can recover the
              backup.
            </p>
          </ActionDialog>
        </Match>
        <Match when={asking() === 'off'}>
          <ActionDialog title="Turn off encryption for new backups?" action="Turn off encryption" color="warning" run={turnOff} onClose={close}>
            <p>What is backed up from now on will be stored as plaintext, which whoever can read the bucket can read.</p>
            <p>
              Backups that are encrypted already stay encrypted.
              {s().encrypted_blobs > 0 ? ' You can choose what happens to them in the next step.' : ''}
            </p>
          </ActionDialog>
        </Match>
        <Match when={asking() === 'convert'}>
          <Convert status={s()} run={convert} onClose={close} />
        </Match>
        <Match when={asking() === 'hydrate'}>
          <ActionDialog title="Hydrate missing local blobs?" action="Hydrate" run={hydrate} onClose={close}>
            <p>
              Every blob in object storage ({blobs(s().encrypted_blobs + s().plaintext_remote_blobs, s().encrypted_bytes + s().plaintext_remote_bytes)}) is
              looked up on the local disk, and those that are missing are downloaded, checked and stored there again.
            </p>
            <p>The disk needs room for them, and your storage provider may charge for the reads.</p>
          </ActionDialog>
        </Match>
      </Switch>
      <Show when={!asking() && left()} keyed>
        {(now: StorageStatus) => <Convert status={now} after run={convert} onClose={() => setLeft(undefined)} />}
      </Show>
    </void-section>
  );
}

function Cost(props: { blobs: number; bytes: number }) {
  return (
    <p>
      Cost: about {bytes(props.bytes)} of upload traffic and at least {plural(props.blobs, 'write request')} to your storage provider. Until each new copy is
      checked, the old one stays and takes up space too.
    </p>
  );
}

/** Asks whether to give up the encryption of what is there. Closing it keeps it. */
function Convert(props: { status: StorageStatus; after?: boolean; run: () => Promise<unknown>; onClose: () => void }) {
  const [sure, setSure] = createSignal(false);
  const s = () => props.status;
  return (
    <ActionDialog
      title={props.after ? 'Keep existing backups encrypted?' : 'Convert existing backups to plaintext?'}
      action="Convert to plaintext"
      cancel="Keep encrypted"
      color="error"
      safe
      disabled={!sure()}
      run={props.run}
      onClose={props.onClose}
    >
      <Show when={props.after}>
        <p>Encryption is off for new backups. Existing ones stay encrypted unless you convert them, now or later.</p>
      </Show>
      <p>Converting affects {backups(s().encrypted_blobs, s().encrypted_bytes)}.</p>
      <Notice color="warning" title="The backups lose their encryption at rest">
        Whoever can read the bucket will be able to read this content.
      </Notice>
      <Cost blobs={s().encrypted_blobs} bytes={s().encrypted_bytes} />
      <void-checkbox prop:checked={sure()} ref={on<{ checked: boolean }>('void-change', (d) => setSure(d.checked))}>
        Store {plural(s().encrypted_blobs, 'backup')} without encryption
      </void-checkbox>
    </ActionDialog>
  );
}

/** How far something is, right at what it belongs to. */
function Progress(props: { label: string; value: number; max: number; status: StorageStatus; children: JSX.Element }) {
  const s = () => props.status;
  const failures = () =>
    s().failed_replications + s().failed_plaintext_removals === 0
      ? 'No failures.'
      : `${plural(s().failed_replications, 'copy', 'copies')} and ${plural(s().failed_plaintext_removals, 'deletion')} failed at least once, and are tried again.`;
  return (
    <>
      <void-progress
        aria-label={props.label}
        prop:max={Math.max(props.max, 1)}
        prop:value={props.value}
        color={s().failed_replications > 0 ? 'warning' : 'info'}
      />
      <span data-void-type="caption" role="status">
        {props.children} {failures()}
      </span>
    </>
  );
}

function Encrypting(props: { status: StorageStatus }) {
  const s = () => props.status;
  return (
    <Show when={s().encrypt_remote_blobs && s().plaintext_remote_blobs + s().unsynced_blobs + s().pending_plaintext_removals > 0}>
      <Progress label="Backups encrypted" value={s().encrypted_blobs} max={s().total_blobs} status={s()}>
        {count(s().encrypted_blobs)} of {plural(s().total_blobs, 'blob')} encrypted ({bytes(s().encrypted_bytes)} of {bytes(s().total_bytes)}).{' '}
        {plural(s().pending_plaintext_removals, 'plaintext object')} still to delete.
      </Progress>
    </Show>
  );
}

function Decrypting(props: { status: StorageStatus }) {
  const s = () => props.status;
  return (
    <Show when={s().pending_decrypt_blobs > 0}>
      <Progress label="Backups converted to plaintext" value={s().plaintext_remote_blobs} max={s().encrypted_blobs + s().plaintext_remote_blobs} status={s()}>
        {count(s().plaintext_remote_blobs)} of {plural(s().encrypted_blobs + s().plaintext_remote_blobs, 'backup')} are plaintext.
      </Progress>
    </Show>
  );
}

const NUMBERS = [
  {
    key: 'replication_concurrency',
    label: 'Uploads at a time',
    helper: 'Copies to object storage, 1 to 32.',
    min: 1,
    max: 32,
  },
  {
    key: 'hydration_concurrency',
    label: 'Downloads at a time',
    helper: 'Fetches back to the local disk, 1 to 32.',
    min: 1,
    max: 32,
  },
  {
    key: 'replication_stall_age_seconds',
    label: 'Stalled after (seconds)',
    helper: 'How long a copy may wait before it counts as stalled, at least 60.',
    min: 60,
    max: 10 * 365 * 24 * 60 * 60,
  },
] as const;

type Draft = Record<(typeof NUMBERS)[number]['key'], string> & { storage_mode: StorageMode };

function SettingsForm(props: { client: Client; settings: Settings; changed: () => void }) {
  const was = props.settings;
  const [draft, setDraft] = createSignal<Draft>({
    storage_mode: was.storage_mode,
    replication_concurrency: String(was.replication_concurrency),
    hydration_concurrency: String(was.hydration_concurrency),
    replication_stall_age_seconds: String(was.replication_stall_age_seconds),
  });
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const refusals = createRefusals({
    storage_mode: 'This needs object storage, which the service has none of. Start it with --s3-endpoint to use this.',
  });
  const set = (change: Partial<Draft>) => setDraft((d) => ({ ...d, ...change }));
  const wrong = (n: (typeof NUMBERS)[number]) => {
    const text = draft()[n.key];
    const v = Number(text);
    return text !== '' && Number.isInteger(v) && v >= n.min && v <= n.max ? '' : `Enter a whole number from ${n.min} to ${n.max}.`;
  };
  /** Only what differs, so that nothing else is set back. */
  const change = (): Partial<Settings> => {
    const out: Partial<Settings> = {};
    if (draft().storage_mode !== was.storage_mode) out.storage_mode = draft().storage_mode;
    for (const n of NUMBERS) if (draft()[n.key] !== String(was[n.key])) out[n.key] = Number(draft()[n.key]);
    return out;
  };
  const ready = () => !busy() && Object.keys(change()).length > 0 && NUMBERS.every((n) => !wrong(n));
  const save = async (e: Event) => {
    e.preventDefault();
    if (!ready()) return;
    setBusy(true);
    setError('');
    refusals.clear();
    try {
      await props.client.changeSettings(change());
      props.changed();
    } catch (err) {
      // The words at the field are only about object storage; a mode may lack the disk.
      const why = problem(err);
      if (!why.includes('--s3-endpoint') || !refusals.take(err)) setError(why);
    } finally {
      setBusy(false);
    }
  };
  return (
    <void-section>
      <void-section-head>
        <h2>Storage settings</h2>
      </void-section-head>
      <form onSubmit={save}>
        <void-stack gap="stack">
          <void-rows>
            <void-row>
              <void-row-text>
                <span>Storage mode</span>
                <span data-void-type="caption">
                  Pushes wait for a moment while this changes. Changing to object storage only is refused until everything is there as plaintext.
                </span>
              </void-row-text>
              <void-field error={refusals.at('storage_mode')}>
                <void-select aria-label="Storage mode">
                  <select
                    onChange={(e: Event) =>
                      refusals.edit('storage_mode', (v) => set({ storage_mode: v as StorageMode }))((e.currentTarget as HTMLSelectElement).value)
                    }
                  >
                    <For each={MODES}>
                      {(m) => (
                        <option value={m.value} selected={m.value === draft().storage_mode}>
                          {m.label}
                        </option>
                      )}
                    </For>
                  </select>
                </void-select>
                <Show when={draft().storage_mode === 'db'}>
                  <void-field-helper>Stores image data inside the Factory database.</void-field-helper>
                </Show>
              </void-field>
            </void-row>
            <For each={NUMBERS}>
              {(n) => (
                <void-row>
                  <void-row-text>
                    <span>{n.label}</span>
                    <span data-void-type="caption">{n.helper}</span>
                  </void-row-text>
                  <void-field error={wrong(n) || undefined}>
                    <void-input
                      type="number"
                      autocomplete="off"
                      aria-label={n.label}
                      prop:value={draft()[n.key]}
                      ref={on<{ value: string }>('void-input', (d) => set({ [n.key]: d.value }))}
                    />
                  </void-field>
                </void-row>
              )}
            </For>
          </void-rows>
          <Show when={error()}>
            <Notice color="error" title="The settings weren't saved">
              {error()}
            </Notice>
          </Show>
          <void-actions>
            <void-button type="submit" variant="filled" prop:disabled={!ready()}>
              {busy() ? 'Saving…' : 'Save settings'}
            </void-button>
          </void-actions>
        </void-stack>
      </form>
    </void-section>
  );
}
