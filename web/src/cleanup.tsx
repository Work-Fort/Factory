// SPDX-License-Identifier: Apache-2.0
import { GCMode, type RunGCResponse } from '@workfort/proto';
import { createSignal, Show } from 'solid-js';
import type { Client } from './client';
import { bytes, count, plural } from './format';
import { ActionDialog, Button, Notice, problem } from './ui';

/** Garbage collection: first only counted, and deleted after a look at that. */
export function Cleanup(props: { client: Client }) {
  const [result, setResult] = createSignal<RunGCResponse | undefined>(undefined);
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const [asking, setAsking] = createSignal(false);
  const look = async () => {
    setBusy(true);
    setError('');
    try {
      setResult(await props.client.collect(GCMode.GC_MODE_DRY_RUN));
    } catch (err) {
      setError(problem(err));
    } finally {
      setBusy(false);
    }
  };
  const found = (r: RunGCResponse) => Number(r.unreferencedManifests + r.unreferencedBlobs);
  const counted = () => {
    const r = result();
    return r?.mode === GCMode.GC_MODE_DRY_RUN && found(r) > 0 ? r : undefined;
  };
  return (
    <void-section>
      <void-section-head>
        <h2>Clean up</h2>
        <p>Removes manifests and blobs not referenced by any tag or pin across all repositories. Pushes pause briefly during cleanup. Requires service admin or global cleanup access.</p>
        <void-actions>
          <Button size="sm" disabled={busy()} onPress={look}>
            {busy() ? 'Looking…' : 'Dry run'}
          </Button>
          <Button size="sm" color="error" disabled={busy() || !counted()} onPress={() => setAsking(true)}>
            Delete unused data
          </Button>
        </void-actions>
      </void-section-head>
      <Show when={error()}>
        <Notice color="error" title="That didn't work">
          {error()}
        </Notice>
      </Show>
      <Show
        when={result()}
        keyed
        fallback={
          <void-empty bordered size="sm">
            <h3>Run a dry run first</h3>
            <p>Preview what can be removed before deleting anything.</p>
          </void-empty>
        }
      >
        {(r: RunGCResponse) => (
          <>
            <Show when={r.mode === GCMode.GC_MODE_SWEEP}>
              <Notice color="success" title="Unused data deleted">
                {plural(r.deletedManifests, 'manifest')} ({bytes(r.deletedManifestBytes)}) and {plural(r.deletedBlobs, 'blob')} ({bytes(r.deletedBlobBytes)}).
                {r.deletedBlobs < r.unreferencedBlobs ? ' Some blobs could not be deleted yet, and are tried again by themselves.' : ''}
              </Notice>
            </Show>
            <Show when={r.mode === GCMode.GC_MODE_DRY_RUN && found(r) === 0}>
              <Notice color="success" title="Nothing to clean up">
                Everything is still in use or was pushed too recently to collect.
              </Notice>
            </Show>
            <void-description-list>
              <dl>
                <div>
                  <dt>Manifests without a tag or pin</dt>
                  <dd>
                    {count(r.unreferencedManifests)} ({bytes(r.unreferencedManifestBytes)})
                  </dd>
                </div>
                <div>
                  <dt>Blobs without a manifest</dt>
                  <dd>
                    {count(r.unreferencedBlobs)} ({bytes(r.unreferencedBlobBytes)})
                  </dd>
                </div>
                <div>
                  <dt>Digests kept by pins</dt>
                  <dd>{count(r.pinnedDigests)}</dd>
                </div>
                <div>
                  <dt>Immutable tags</dt>
                  <dd>{count(r.protectedTags)}</dd>
                </div>
                <div>
                  <dt>Pushes were held back for</dt>
                  <dd>{count(r.writesPausedMs)} ms</dd>
                </div>
              </dl>
            </void-description-list>
          </>
        )}
      </Show>
      <Show when={asking() && counted()} keyed>
        {(r: RunGCResponse) => (
          <ActionDialog
            title="Delete unused data?"
            action="Delete"
            color="error"
            run={async () => {
              setResult(await props.client.collect(GCMode.GC_MODE_SWEEP));
            }}
            onClose={() => setAsking(false)}
          >
            <p>
              Dry run found {plural(r.unreferencedManifests, 'manifest')} and {plural(r.unreferencedBlobs, 'blob')} (
              {bytes(r.unreferencedManifestBytes + r.unreferencedBlobBytes)} total). Unreferenced data will be permanently deleted.
            </p>
          </ActionDialog>
        )}
      </Show>
    </void-section>
  );
}
