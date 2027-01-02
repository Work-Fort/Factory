// SPDX-License-Identifier: Apache-2.0
import type { DescMessage, MessageShape } from '@bufbuild/protobuf';
import {
  ApplyRetentionResponseSchema,
  FactoryErrorCode,
  FactoryErrorSchema,
  FactoryListImagesResponseSchema,
  FortRetentionPolicySchema,
  fromWireJson,
  GCMode,
  ImagePinKind,
  ImagePinSchema,
  ListPinsResponseSchema,
  PreviewRetentionResponseSchema,
  RepositoryStorageSchema,
  RetentionPolicySchema,
  RunGCResponseSchema,
  TagPolicySchema,
  type ImageManifest,
  type ImagePin,
  type RunGCResponse,
  type TagPolicy,
} from '@workfort/proto';

/** An answer that isn't the one asked for. Its status is 0 when none came at all. */
export class APIError extends Error {
  constructor(
    readonly status: number,
    message: string,
    readonly code = FactoryErrorCode.UNSPECIFIED,
    /** What the service calls the field of the request that is wrong, or "". */
    readonly field = '',
  ) {
    super(message);
    this.name = 'APIError';
  }

  /** The service said nothing about the question, so what it said before may still hold. */
  get unreachable(): boolean {
    return this.status === 0 || this.status >= 500;
  }

  get stale(): boolean {
    return this.code === FactoryErrorCode.STALE_REVISION;
  }
}

// Factory's own messages, which are not in the contract of @workfort/proto.

export type StorageMode = 'local' | 's3' | 'dual' | 'db';

export interface StorageStatus {
  storage_mode: StorageMode;
  encrypt_remote_blobs: boolean;
  encryption_configured: boolean;
  active_key_id: string;
  total_blobs: number;
  total_bytes: number;
  encrypted_blobs: number;
  encrypted_bytes: number;
  plaintext_remote_blobs: number;
  plaintext_remote_bytes: number;
  unsynced_blobs: number;
  unsynced_bytes: number;
  pending_blobs: number;
  pending_bytes: number;
  pending_encrypt_blobs: number;
  pending_decrypt_blobs: number;
  failed_replications: number;
  oldest_age_seconds: number;
  stalled: boolean;
  pending_plaintext_removals: number;
  failed_plaintext_removals: number;
  durability_incidents: number;
}

export interface Settings {
  storage_mode: StorageMode;
  replication_concurrency: number;
  hydration_concurrency: number;
  replication_stall_age_seconds: number;
  encrypt_remote_blobs: boolean;
}

export interface Queued {
  queued_blobs: number;
  queued_bytes: number;
}

export interface Namespace {
  namespace_id: string;
  slug: string;
  project_id?: string;
  /** These are missing for who only reads repositories in it. */
  quota_bytes?: number;
  used_bytes?: number;
  created_at?: string;
}

export interface Repository {
  image_repo_id: string;
  namespace_id: string;
  name: string;
  full_name: string;
  quota_bytes: number;
  used_bytes: number;
  created_at: string;
}

export const CAPABILITIES = ['registry:read', 'registry:write', 'registry:admin', 'registry:gc', 'registry:pin'] as const;
export type Capability = (typeof CAPABILITIES)[number];

export interface Grant {
  grant_id: string;
  principal: string;
  capability: Capability;
  namespace_id?: string;
  image_repo_id?: string;
  pin_prefix?: string;
  created_by: string;
  created_at: string;
}

export interface NewGrant {
  principal: string;
  capability: Capability;
  namespace_id?: string;
  image_repo_id?: string;
  pin_prefix?: string;
  replaces_grant_id?: string;
}

export interface APIKey {
  key_id: string;
  name: string;
  principal: string;
  created_by: string;
  created_at: string;
  expires_at?: string;
  /** Only in the answer that made it. */
  key?: string;
}

/** Which tags are kept. 0 is no limit. */
export interface Rule {
  enabled: boolean;
  keep_last_tags: number;
  max_age_days: number;
}

export interface PinChange {
  digest: string;
  kind: ImagePinKind;
  note: string;
}

export interface PageRequest {
  q: string;
  token: string;
  size: number;
}

export interface Page<T> {
  items: T[];
  next: string;
}

/** Longer than most answers take; a request that hangs is a lost connection. */
const TIMEOUT = 30_000;
/** A collection first waits for what is under way, and then deletes. */
const LONG_TIMEOUT = 10 * 60_000;

export type Client = ReturnType<typeof createClient>;

export function createClient(apiBase: string) {
  const base = `${apiBase.replace(/\/+$/, '')}/api/v1`;

  async function call(method: string, path: string, body?: unknown, signal?: AbortSignal, timeout = TIMEOUT): Promise<unknown> {
    let response: Response;
    let text: string;
    try {
      const limit = AbortSignal.timeout(timeout);
      response = await fetch(base + path, {
        method,
        headers: { Accept: 'application/json', ...(body === undefined ? {} : { 'Content-Type': 'application/json' }) },
        body: body === undefined ? undefined : JSON.stringify(body),
        credentials: 'same-origin', // Scope's proxy signs the user in
        signal: signal ? AbortSignal.any([signal, limit]) : limit,
      });
      text = await response.text();
    } catch (err) {
      throw new APIError(0, err instanceof Error ? err.message : 'no answer');
    }
    if (response.ok && text === '') return undefined;
    let answer: unknown;
    try {
      answer = JSON.parse(text);
    } catch {
      throw new APIError(response.ok ? 502 : response.status, response.statusText || 'the answer is not JSON');
    }
    if (!response.ok) {
      let message = '';
      let code = FactoryErrorCode.UNSPECIFIED;
      let field = '';
      try {
        ({ message, code, field } = fromWireJson(FactoryErrorSchema, answer as never));
      } catch {
        // Not from Factory, but from a proxy before it.
      }
      throw new APIError(response.status, message || response.statusText || `status ${response.status}`, code, field);
    }
    return answer;
  }

  const get = (path: string, signal?: AbortSignal) => call('GET', path, undefined, signal);
  const as = <D extends DescMessage>(schema: D, answer: unknown): MessageShape<D> => fromWireJson(schema, answer as never);
  const id = encodeURIComponent;
  const paged = (path: string, page: PageRequest) => {
    const q = new URLSearchParams({ page_size: String(page.size) });
    if (page.q) q.set('q', page.q);
    if (page.token) q.set('page_token', page.token);
    return `${path}?${q}`;
  };
  async function list<T>(name: string, path: string, page: PageRequest, signal: AbortSignal): Promise<Page<T>> {
    const answer = (await get(paged(path, page), signal)) as Record<string, unknown>;
    return { items: (answer[name] as T[] | undefined) ?? [], next: (answer.next_page_token as string | undefined) ?? '' };
  }

  // The names behind the IDs in a page of a list. Few differ, and each is asked for once.
  const names = new Map<string, Promise<string>>();
  const named = (key: string, ask: () => Promise<string>): Promise<string> => {
    let name = names.get(key);
    if (!name) {
      name = ask();
      names.set(key, name);
      name.catch(() => names.delete(key));
    }
    return name;
  };

  const namespace = async (ns: string, signal?: AbortSignal) => (await get(`/namespaces/${id(ns)}`, signal)) as Namespace;
  const repository = async (repo: string, signal?: AbortSignal) => (await get(`/repositories/${id(repo)}`, signal)) as Repository;

  return {
    storage: async (signal?: AbortSignal) => (await get('/storage/status', signal)) as StorageStatus,
    settings: async (signal?: AbortSignal) => (await get('/settings', signal)) as Settings,
    changeSettings: async (change: Partial<Settings>) => (await call('PATCH', '/settings', change)) as Settings,
    decrypt: async () => (await call('POST', '/storage/decrypt', { confirm: true })) as Queued,
    hydrate: async () => (await call('POST', '/storage/hydrate', undefined, undefined, LONG_TIMEOUT)) as Queued,

    namespaces: (page: PageRequest, signal: AbortSignal) => list<Namespace>('namespaces', '/namespaces', page, signal),
    namespace,
    createNamespace: (slug: string, project: string, quota: number, key: string) =>
      call('POST', '/namespaces', { slug, ...(project ? { project_id: project } : {}), quota_bytes: quota, idempotency_key: key }),
    updateNamespace: async (ns: string, change: { slug?: string; quota_bytes?: number }) => {
      await call('PATCH', `/namespaces/${id(ns)}`, change);
      names.clear();
    },
    deleteNamespace: (ns: string) => call('DELETE', `/namespaces/${id(ns)}`),

    repositories: (ns: string, page: PageRequest, signal: AbortSignal) =>
      list<Repository>('repositories', `/namespaces/${id(ns)}/repositories`, page, signal),
    repository,
    createRepository: (ns: string, name: string, quota: number, key: string) =>
      call('POST', `/namespaces/${id(ns)}/repositories`, { name, quota_bytes: quota, idempotency_key: key }),
    updateRepository: async (repo: string, change: { name?: string; quota_bytes?: number }) => {
      await call('PATCH', `/repositories/${id(repo)}`, change);
      names.clear();
    },
    deleteRepository: (repo: string) => call('DELETE', `/repositories/${id(repo)}`),

    images: async (repo: string, page: PageRequest, signal: AbortSignal): Promise<Page<ImageManifest>> => {
      const m = as(FactoryListImagesResponseSchema, await get(paged(`/repositories/${id(repo)}/images`, page), signal));
      return { items: m.images, next: m.nextPageToken };
    },
    pins: async (repo: string, page: PageRequest, signal: AbortSignal): Promise<Page<ImagePin>> => {
      const m = as(ListPinsResponseSchema, await get(paged(`/repositories/${id(repo)}/pins`, page), signal));
      return { items: m.pins, next: m.nextPageToken };
    },
    createPin: async (repo: string, name: string, pin: PinChange, owner: string, key: string) =>
      as(
        ImagePinSchema,
        await call('POST', `/repositories/${id(repo)}/pins`, {
          pin_name: name,
          ...wirePin(pin),
          ...(owner ? { owner_scope: owner } : {}),
          idempotency_key: key,
        }),
      ),
    updatePin: async (repo: string, name: string, pin: PinChange, revision: bigint) =>
      as(
        ImagePinSchema,
        await call('PUT', `/repositories/${id(repo)}/pins/${id(name)}`, { ...wirePin(pin), expected_revision: String(revision) }),
      ),
    deletePin: (repo: string, name: string, revision: bigint) =>
      call('POST', `/repositories/${id(repo)}/pins/${id(name)}/delete`, { expected_revision: String(revision) }),
    policy: async (repo: string, signal?: AbortSignal): Promise<TagPolicy> =>
      as(TagPolicySchema, await get(`/repositories/${id(repo)}/tag-policy`, signal)),
    setPolicy: async (repo: string, patterns: string[], revision: bigint): Promise<TagPolicy> =>
      as(
        TagPolicySchema,
        await call('PUT', `/repositories/${id(repo)}/tag-policy`, { immutable_patterns: patterns, expected_revision: String(revision) }),
      ),

    repositoryStorage: async (repo: string, signal?: AbortSignal) =>
      as(RepositoryStorageSchema, await get(`/repositories/${id(repo)}/storage`, signal)),
    /** Gives a repository a rule of its own, or without one the Fort default as it was read. */
    setRetention: async (repo: string, rule: Rule | undefined, revision: bigint, fortRevision: bigint) =>
      as(
        RetentionPolicySchema,
        await call('PUT', `/repositories/${id(repo)}/retention-policy`, {
          ...(rule
            ? { source: 'RETENTION_POLICY_SOURCE_CUSTOM', rule }
            : { source: 'RETENTION_POLICY_SOURCE_DEFAULT', expected_fort_default_revision: String(fortRevision) }),
          expected_revision: String(revision),
        }),
      ),
    /** What the saved rule deletes, or one that isn't saved. A token asks for more of the same preview. */
    previewRetention: async (repo: string, ask: { rule?: Rule; size: number; token?: string }) =>
      as(
        PreviewRetentionResponseSchema,
        await call('POST', `/repositories/${id(repo)}/retention/preview`, {
          ...(ask.rule ? { candidate_rule: ask.rule } : {}),
          ...(ask.token ? { page_token: ask.token } : {}),
          page_size: ask.size,
        }),
      ),
    applyRetention: async (repo: string, preview: string, key: string) =>
      as(
        ApplyRetentionResponseSchema,
        await call('POST', `/repositories/${id(repo)}/retention/apply`, { preview_token: preview, confirm: true, idempotency_key: key }, undefined, LONG_TIMEOUT),
      ),
    fortRetention: async (signal?: AbortSignal) => as(FortRetentionPolicySchema, await get('/retention-policy', signal)),
    setFortRetention: async (rule: Rule, revision: bigint) =>
      as(FortRetentionPolicySchema, await call('PUT', '/retention-policy', { rule, expected_revision: String(revision) })),

    grants: (page: PageRequest, signal: AbortSignal) => list<Grant>('grants', '/grants', page, signal),
    createGrant: async (grant: NewGrant) => (await call('POST', '/grants', grant)) as Grant,
    deleteGrant: (grant: string) => call('DELETE', `/grants/${id(grant)}`),
    keys: (page: PageRequest, signal: AbortSignal) => list<APIKey>('api_keys', '/api-keys', page, signal),
    createKey: async (name: string, personal: boolean, expires?: string) =>
      (await call('POST', '/api-keys', { name, personal, ...(expires ? { expires_at: expires } : {}) })) as APIKey,
    deleteKey: (key: string) => call('DELETE', `/api-keys/${id(key)}`),

    collect: async (mode: GCMode): Promise<RunGCResponse> =>
      as(RunGCResponseSchema, await call('POST', '/gc', { mode: GCMode[mode] }, undefined, LONG_TIMEOUT)),

    namespaceName: (ns: string) => named(ns, async () => (await namespace(ns)).slug),
    /** The name of the robot key that is this principal; "" if the caller may not see that key, or it is gone. */
    keyName: (principal: string) =>
      named(principal, async () => {
        const answer = (await get(paged('/api-keys', { q: principal, token: '', size: 25 }))) as { api_keys?: APIKey[] };
        return answer.api_keys?.find((k) => k.principal === principal)?.name ?? '';
      }),
    repositoryName: (repo: string) => named(repo, async () => (await repository(repo)).full_name),
  };
}

function wirePin(pin: PinChange) {
  return { digest: pin.digest, kind: `IMAGE_PIN_KIND_${ImagePinKind[pin.kind]}`, note: pin.note };
}
