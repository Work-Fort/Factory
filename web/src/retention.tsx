// SPDX-License-Identifier: Apache-2.0
// Which old tags are deleted: the rule of a repository, the default for all
// others, and a look at what a rule deletes before anything is.
import {
  type ApplyRetentionResponse,
  type FortRetentionPolicy,
  type PreviewRetentionResponse,
  type RepositoryStorage,
  type RetentionManifestCandidate,
  type RetentionPolicy,
  RetentionPolicySource,
  type RetentionRule,
  type RetentionTagCandidate,
} from '@workfort/proto';
import type { JSX } from '@solidjs/web';
import { createSignal, For, Show } from 'solid-js';
import { APIError, type Client, type Rule } from './client';
import { on } from './events';
import { bytes, count, moment, plural, shortDigest } from './format';
import { createQuery } from './query';
import { ActionDialog, Button, Notice, PAGE_SIZE, problem, Trouble, type Color } from './ui';

const MAX_TAGS = 2 ** 31 - 1;
const MAX_DAYS = 36_500;
/** How much of a preview is asked for at a time, the most that the service sends. */
const FETCH = 200;

type Kind = 'tags' | 'manifests';
type Item = RetentionTagCandidate | RetentionManifestCandidate;

/** A rule as it is edited: null is a field left blank, which sets no limit. */
interface Draft {
  enabled: boolean;
  keep: number | null;
  days: number | null;
}

const toDraft = (r: RetentionRule | undefined): Draft => ({
  enabled: r?.enabled ?? false,
  keep: r?.keepLastTags || null,
  days: r?.maxAgeDays || null,
});
const toRule = (d: Draft): Rule => ({ enabled: d.enabled, keep_last_tags: d.keep ?? 0, max_age_days: d.days ?? 0 });
const same = (a: Draft, b: Draft) => JSON.stringify(toRule(a)) === JSON.stringify(toRule(b));
const limited = (d: Draft) => !!d.keep || !!d.days;

/** What a rule keeps, as a sentence. */
export function sentence(d: { keep: number | null; days: number | null }): string {
  const newest = d.keep === 1 ? 'the newest tag' : `the ${count(d.keep ?? 0)} newest tags`;
  const young = `younger than ${plural(d.days ?? 0, 'day')}`;
  if (d.keep && d.days) return `Keeps ${newest}, and any tag ${young}.`;
  if (d.keep) return `Keeps ${newest}.`;
  if (d.days) return `Keeps any tag ${young}. If there is none, no tag is left except immutable ones.`;
  return 'Keeps every tag, because no limit is set.';
}

const effect = (d: Draft) =>
  `${sentence(d)} ${d.enabled && limited(d) ? 'Older ones are deleted automatically.' : 'Nothing is deleted automatically.'}`;

const wrong = {
  keep: (d: Draft) => (d.keep === null || (Number.isInteger(d.keep) && d.keep >= 0 && d.keep <= MAX_TAGS) ? '' : 'Enter a whole number, or leave it blank.'),
  days: (d: Draft) =>
    d.days === null || (Number.isInteger(d.days) && d.days >= 0 && d.days <= MAX_DAYS)
      ? ''
      : `Enter a whole number up to ${count(MAX_DAYS)}, or leave it blank.`,
};
const valid = (d: Draft) => !wrong.keep(d) && !wrong.days(d) && (!d.enabled || limited(d));

function RuleFields(props: { draft: Draft; onChange: (change: Partial<Draft>) => void }) {
  const limits = [
    { key: 'keep', label: 'Newest tags to keep', caption: 'Blank to go by age only.', max: MAX_TAGS },
    { key: 'days', label: 'Days to keep a tag', caption: 'Counted from when the tag last changed. Blank to go by number only.', max: MAX_DAYS },
  ] as const;
  return (
    <>
      <void-rows>
        <void-row>
          <void-row-text>
            <span>Delete old tags automatically</span>
            <span data-void-type="caption">Pinned images and immutable tags are always kept. Deleting tags frees manifest space right away; unused layers wait for a clean-up.</span>
          </void-row-text>
          <void-switch
            aria-label="Delete old tags automatically"
            prop:checked={props.draft.enabled}
            ref={on<{ checked: boolean }>('void-change', (d) => props.onChange({ enabled: d.checked }))}
          />
        </void-row>
        <For each={limits}>
          {(l) => (
            <void-row>
              <void-row-text>
                <span>{l.label}</span>
                <span data-void-type="caption">{l.caption}</span>
              </void-row-text>
              <void-field error={wrong[l.key](props.draft) || undefined}>
                <void-number-input
                  label={l.label}
                  placeholder="No limit"
                  prop:min={0}
                  prop:max={l.max}
                  prop:precision={0}
                  prop:value={props.draft[l.key]}
                  ref={[
                    on<{ value: number | null }>('void-input', (d) => props.onChange({ [l.key]: d.value })),
                    on<{ value: number | null }>('void-change', (d) => props.onChange({ [l.key]: d.value })),
                  ]}
                />
              </void-field>
            </void-row>
          )}
        </For>
      </void-rows>
      <p role="status">{effect(props.draft)}</p>
      <Show when={props.draft.enabled && !limited(props.draft)}>
        <Notice color="warning" title="Set a limit first">
          Enter how many tags to keep, for how many days, or both.
        </Notice>
      </Show>
    </>
  );
}

const some = (p: PreviewRetentionResponse) => p.totalTags + p.totalManifests > 0n;
const found = (p: { totalTags: bigint; totalManifests: bigint }) =>
  [p.totalTags > 0n ? plural(p.totalTags, 'tag') : '', p.totalManifests > 0n ? plural(p.totalManifests, 'manifest') : ''].filter(Boolean).join(' and ');

/** The last question before a rule deletes something, now or from now on. */
function DeleteTagsDialog(props: { preview: PreviewRetentionResponse; saving?: boolean; run: () => Promise<unknown>; onClose: () => void }) {
  const p = () => props.preview;
  const any = () => some(p());
  return (
    <ActionDialog
      title={any() ? `Delete ${found(p())}?` : 'Delete old tags automatically?'}
      action={any() ? `Delete ${p().totalTags > 0n ? plural(p().totalTags, 'tag') : plural(p().totalManifests, 'manifest')}` : 'Turn on'}
      color={any() ? 'error' : 'default'}
      run={props.run}
      onClose={props.onClose}
    >
      <p>{sentence(toDraft(p().effectiveRule))} Pinned images and immutable tags stay.</p>
      <Show when={props.saving}>
        <p>
          {any()
            ? 'This saves the rule. These are deleted within minutes, and so is whatever gets too old later, without asking again.'
            : 'Nothing is old enough yet. Whatever gets too old later is deleted without asking again.'}
        </p>
      </Show>
      <Show when={any()}>
        <p>This can't be undone. Unused layers are freed at the next clean-up.</p>
      </Show>
    </ActionDialog>
  );
}

/** The rule of one repository, with what it would delete now. */
export function StorageTab(props: { client: Client; id: string }) {
  const { answer, reload } = createQuery(
    () => props.id,
    (id, signal) => props.client.repositoryStorage(id, signal),
  );
  const [done, setDone] = createSignal<{ color: Color; title: string; text: JSX.Element } | undefined>(undefined);
  return (
    <void-stack gap="stack">
      <Trouble answer={answer()} reload={reload} />
      <Show when={answer().loading && !answer().data}>
        <void-skeleton aria-busy="true" />
        <void-skeleton />
      </Show>
      <Show when={answer().data}>
        <Breakdown storage={answer().data!} />
      </Show>
      <Show when={done()} keyed>
        {(d: { color: Color; title: string; text: JSX.Element }) => (
          // What was there may have been long, and this is above it.
          <div role="status" ref={(el) => requestAnimationFrame(() => el.scrollIntoView({ block: 'center' }))}>
            <Notice color={d.color} title={d.title}>
              {d.text}
            </Notice>
          </div>
        )}
      </Show>
      <Show when={answer().data?.retentionPolicy} keyed>
        {(policy: RetentionPolicy) => (
          <RepositoryRetention
            client={props.client}
            id={props.id}
            policy={policy}
            started={() => setDone(undefined)}
            saved={(on) => {
              setDone({ color: 'success', title: 'The rule was saved', text: on ? 'Old tags are deleted within minutes.' : 'Nothing is deleted automatically.' });
              reload();
            }}
            deleted={(r) => {
              setDone({
                color: r.skippedTagsTotal + r.skippedManifestsTotal > 0n ? 'warning' : 'success',
                title: `Deleted ${plural(r.deletedTags, 'tag')} and ${plural(r.deletedManifests, 'manifest')}`,
                text: <Deleted result={r} />,
              });
              reload();
            }}
          />
        )}
      </Show>
    </void-stack>
  );
}

function Deleted(props: { result: ApplyRetentionResponse }) {
  const r = props.result;
  const skipped = (total: bigint, names: string[], one: string) =>
    total > 0n
      ? ` Skipped ${plural(total, one)}, gone already or still needed: ${names.join(', ')}${total > BigInt(names.length) ? ' and more' : ''}.`
      : '';
  return (
    <>
      The manifests took {bytes(r.deletedManifestBytes)}. Layers that nothing uses any more are deleted by a clean-up.
      {skipped(r.skippedTagsTotal, r.skippedTags, 'tag')}
      {skipped(r.skippedManifestsTotal, r.skippedManifests.map(shortDigest), 'manifest')}
    </>
  );
}

function Breakdown(props: { storage: RepositoryStorage }) {
  const rows = () => {
    const s = props.storage;
    return [
      { name: 'Stored in this repository', size: s.liveBytes },
      { name: 'Kept by pins', size: s.pinnedBytes },
      { name: 'Kept by immutable tags', size: s.immutableTagBytes },
      { name: 'Not kept by a pin or an immutable tag', size: s.unpinnedBytes },
      { name: 'Not part of any image', size: s.unreferencedBytes },
      { name: 'Freed by saved rule, after clean-up', size: s.estimatedReclaimableBytes },
    ].filter((r) => r.size !== undefined);
  };
  return (
    <>
      <void-section-head>
        <h3>What takes up space</h3>
        <p>Images share layers, so one layer can count in more than one row. For the same reason, deleting tags may free 0 bytes.</p>
      </void-section-head>
      <void-description-list>
        <dl>
          <For each={rows()}>
            {(r) => (
              <div>
                <dt>{r.name}</dt>
                <dd>{bytes(r.size!)}</dd>
              </div>
            )}
          </For>
        </dl>
      </void-description-list>
    </>
  );
}

function RepositoryRetention(props: {
  client: Client;
  id: string;
  policy: RetentionPolicy;
  started: () => void;
  saved: (automatic: boolean) => void;
  deleted: (result: ApplyRetentionResponse) => void;
}) {
  const policy = props.policy;
  const wasCustom = policy.source === RetentionPolicySource.CUSTOM;
  const fort = toDraft(policy.fortDefault);
  const was = toDraft(policy.effectiveRule);
  const start = wasCustom ? toDraft(policy.customRule) : fort;
  const [custom, setCustom] = createSignal(wasCustom);
  const [draft, setDraft] = createSignal(start);
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const [asking, setAsking] = createSignal<PreviewRetentionResponse | undefined>(undefined);
  const next = () => (custom() ? draft() : fort);
  const changed = () => custom() !== wasCustom || (custom() && !same(draft(), start));

  const put = async () => {
    await props.client.setRetention(props.id, custom() ? toRule(draft()) : undefined, policy.revision, policy.fortDefaultRevision);
    props.saved(next().enabled);
  };
  const save = async (e: Event) => {
    e.preventDefault();
    if (busy() || !changed() || !valid(next())) return;
    props.started();
    setBusy(true);
    setError('');
    try {
      // What would be deleted without a question from now on is shown first.
      if (next().enabled && !same(next(), was)) setAsking(await props.client.previewRetention(props.id, { rule: toRule(next()), size: 1 }));
      else await put();
    } catch (err) {
      setError(problem(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <>
      <void-section-head>
        <h3>Old tags</h3>
        <p>Which tags to delete, and which to keep.</p>
      </void-section-head>
      <form onSubmit={save}>
        <void-stack gap="stack">
          <void-radio-group
            label="Rule"
            prop:value={custom() ? 'custom' : 'default'}
            ref={on<{ value: string }>('void-change', (d) => setCustom(d.value === 'custom'))}
          >
            <void-radio value="default">Use the Fort default</void-radio>
            <void-radio value="custom">Custom for this repository</void-radio>
          </void-radio-group>
          <Show when={custom()} fallback={<p role="status">{effect(fort)}</p>}>
            <RuleFields draft={draft()} onChange={(change) => setDraft((d) => ({ ...d, ...change }))} />
          </Show>
          <Show when={error()}>
            <Notice color="error" title="The rule wasn't saved">
              {error()}
            </Notice>
          </Show>
          <void-actions>
            <void-button type="submit" variant="filled" prop:disabled={busy() || !changed() || !valid(next())}>
              {busy() ? 'Saving…' : 'Save rule'}
            </void-button>
            <Show when={changed()}>
              <Button
                variant="ghost"
                onPress={() => {
                  setCustom(wasCustom);
                  setDraft(start);
                  setError('');
                }}
              >
                Discard changes
              </Button>
            </Show>
          </void-actions>
        </void-stack>
      </form>
      <Preview client={props.client} id={props.id} changed={changed()} limited={limited(was)} started={props.started} deleted={props.deleted} />
      <Show when={asking()} keyed>
        {(p: PreviewRetentionResponse) => <DeleteTagsDialog preview={p} saving run={put} onClose={() => setAsking(undefined)} />}
      </Show>
    </>
  );
}

/** One look at what the saved rule deletes. All its pages, and the deletion, are of that moment. */
function Preview(props: {
  client: Client;
  id: string;
  changed: boolean;
  limited: boolean;
  started: () => void;
  deleted: (result: ApplyRetentionResponse) => void;
}) {
  const [pages, setPages] = createSignal<PreviewRetentionResponse[]>([]);
  const [kind, setKind] = createSignal<Kind>('tags');
  const [start, setStart] = createSignal(0);
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const [asking, setAsking] = createSignal(false);
  let key = '';
  const blocked = () => {
    if (props.changed) return 'Save or discard your changes first: a preview uses the saved rule.';
    if (!props.limited) return 'The saved rule has no limit, so there is nothing to preview.';
    return '';
  };
  const ask = async (run: () => Promise<void>) => {
    if (busy()) return;
    setBusy(true);
    setError('');
    try {
      await run();
    } catch (err) {
      setError(err instanceof APIError && err.stale ? 'This preview is out of date. Make a new one.' : problem(err));
    } finally {
      setBusy(false);
    }
  };
  const look = () =>
    ask(async () => {
      props.started();
      setPages([]);
      const first = await props.client.previewRetention(props.id, { size: FETCH });
      key = crypto.randomUUID();
      setKind(first.totalTags > 0n ? 'tags' : 'manifests');
      setStart(0);
      setPages([first]);
    });
  const items = (k: Kind) => pages().flatMap((p): Item[] => (k === 'tags' ? p.tags : p.manifests));
  const total = (k: Kind) => Number((k === 'tags' ? pages()[0]?.totalTags : pages()[0]?.totalManifests) ?? 0n);
  /** Shows a part of a list. The service sends all tags first, so what comes before it is asked for too. */
  const go = (k: Kind, from: number) =>
    ask(async () => {
      let all = pages();
      const need = Math.min(from + PAGE_SIZE, total(k));
      const have = () => all.reduce((n, p) => n + (k === 'tags' ? p.tags : p.manifests).length, 0);
      while (have() < need) {
        const token = all.at(-1)!.nextPageToken;
        if (!token) break;
        all = [...all, await props.client.previewRetention(props.id, { size: FETCH, token })];
      }
      setPages(all);
      setKind(k);
      setStart(from);
    });
  const remove = async () => {
    try {
      props.deleted(await props.client.applyRetention(props.id, pages()[0]!.previewToken, key));
    } catch (err) {
      if (err instanceof APIError && err.stale) {
        throw new Error('Something changed since the preview, so nothing was deleted. Close this and preview again.');
      }
      throw err;
    }
  };
  const rows = () => items(kind()).slice(start(), start() + PAGE_SIZE);
  return (
    <>
      <void-section-head>
        <h3>Delete now</h3>
        <p>{blocked() || 'Shows what the saved rule would delete. Nothing is deleted until you confirm it.'}</p>
        <void-actions>
          <Button size="sm" disabled={busy() || blocked() !== ''} onPress={look}>
            {busy() ? 'Looking…' : 'Preview'}
          </Button>
        </void-actions>
      </void-section-head>
      <Show when={error()}>
        <Notice color="error" title="That didn't work">
          {error()}
        </Notice>
      </Show>
      <Show when={!props.changed && pages()[0]} keyed>
        {(first: PreviewRetentionResponse) => (
          <Show
            when={some(first)}
            fallback={
              <void-empty bordered size="sm">
                <h3>Nothing to delete</h3>
                <p>No tag is past the limits, and every other image is in use or was pushed recently.</p>
              </void-empty>
            }
          >
            <void-section-head>
              <h4>{found(first)} to delete</h4>
              <p>
                {first.estimatedReclaimableBytes === undefined
                  ? 'May free 0 bytes, if other images share the layers.'
                  : `Frees about ${bytes(first.estimatedReclaimableBytes)} after the next clean-up.`}
              </p>
              <void-actions>
                <Button size="sm" color="error" onPress={() => setAsking(true)}>
                  {first.totalTags > 0n ? 'Delete tags' : 'Delete manifests'}
                </Button>
              </void-actions>
            </void-section-head>
            <Show when={first.totalTags > 0n && first.totalManifests > 0n}>
              <void-segmented-control
                aria-label="What to list"
                prop:value={kind()}
                ref={on<{ value: string }>('void-change', (d) => {
                  if (d.value !== kind()) void go(d.value as Kind, 0);
                })}
              >
                <void-segmented-control-item value="tags">Tags ({count(first.totalTags)})</void-segmented-control-item>
                <void-segmented-control-item value="manifests">Manifests ({count(first.totalManifests)})</void-segmented-control-item>
              </void-segmented-control>
            </Show>
            <void-table hoverable stack="" scrollable aria-label={`${kind() === 'tags' ? 'Tags' : 'Manifests'} to delete`}>
              <table>
                <thead>
                  <tr>
                    <Show when={kind() === 'tags'}>
                      <th data-stack="title">Tag</th>
                    </Show>
                    <th data-stack={kind() === 'tags' ? undefined : 'title'}>Digest</th>
                    <th>{kind() === 'tags' ? 'Last change' : 'Size'}</th>
                  </tr>
                </thead>
                <tbody>
                  <For each={rows()}>
                    {(r) => (
                      <tr>
                        <Show when={'tag' in r}>
                          <td>{(r as RetentionTagCandidate).tag}</td>
                        </Show>
                        <td>
                          <span data-void-type="code" title={r.digest}>
                            {shortDigest(r.digest)}
                          </span>
                        </td>
                        <td>{'tag' in r ? moment(r.updatedAt) : bytes(r.sizeBytes)}</td>
                      </tr>
                    )}
                  </For>
                </tbody>
              </table>
            </void-table>
            <Show when={total(kind()) > PAGE_SIZE}>
              <void-actions>
                <span role="status">
                  {count(start() + 1)}–{count(start() + rows().length)} of {count(total(kind()))}
                </span>
                <Button size="sm" disabled={busy() || start() === 0} onPress={() => go(kind(), Math.max(0, start() - PAGE_SIZE))}>
                  Previous
                </Button>
                <Button size="sm" disabled={busy() || start() + PAGE_SIZE >= total(kind())} onPress={() => go(kind(), start() + PAGE_SIZE)}>
                  Next
                </Button>
              </void-actions>
            </Show>
          </Show>
        )}
      </Show>
      <Show when={asking() && pages()[0]} keyed>
        {(first: PreviewRetentionResponse) => <DeleteTagsDialog preview={first} run={remove} onClose={() => setAsking(false)} />}
      </Show>
    </>
  );
}

/** The rule of all repositories without one of their own. */
export function FortRetention(props: { client: Client }) {
  const { answer, reload } = createQuery(
    () => 'retention',
    (_, signal) => props.client.fortRetention(signal),
  );
  return (
    <void-section>
      <void-section-head>
        <h2>Old tags</h2>
        <p>The default for every repository that has no rule of its own.</p>
      </void-section-head>
      <Trouble answer={answer()} reload={reload} />
      <Show when={answer().data} keyed>
        {(now: FortRetentionPolicy) => <FortForm client={props.client} now={now} changed={reload} />}
      </Show>
    </void-section>
  );
}

function FortForm(props: { client: Client; now: FortRetentionPolicy; changed: () => void }) {
  const was = toDraft(props.now.rule);
  const [draft, setDraft] = createSignal(was);
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const [asking, setAsking] = createSignal(false);
  const ready = () => !busy() && !same(draft(), was) && valid(draft());
  const put = async () => {
    await props.client.setFortRetention(toRule(draft()), props.now.revision);
    props.changed();
  };
  const save = async (e: Event) => {
    e.preventDefault();
    if (!ready()) return;
    if (draft().enabled) return void setAsking(true);
    setBusy(true);
    setError('');
    try {
      await put();
    } catch (err) {
      setError(problem(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <>
      <form onSubmit={save}>
        <void-stack gap="stack">
          <RuleFields draft={draft()} onChange={(change) => setDraft((d) => ({ ...d, ...change }))} />
          <Show when={error()}>
            <Notice color="error" title="The default wasn't saved">
              {error()}
            </Notice>
          </Show>
          <void-actions>
            <void-button type="submit" variant="filled" prop:disabled={!ready()}>
              {busy() ? 'Saving…' : 'Save default'}
            </void-button>
          </void-actions>
        </void-stack>
      </form>
      <Show when={asking()}>
        <ActionDialog title="Delete old tags in every repository that uses the Fort default?" action="Delete old tags" color="error" run={put} onClose={() => setAsking(false)}>
          <p>{sentence(draft())} Pinned images and immutable tags stay.</p>
          <p>
            Older tags are deleted within minutes, and later ones without asking again. To see
            which ones first, save the default with automatic deletion off, and preview it in a repository's Storage tab.
          </p>
          <p>This can't be undone. Unused layers are freed at the next clean-up.</p>
        </ActionDialog>
      </Show>
    </>
  );
}
