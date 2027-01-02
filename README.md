# Factory

WorkFort Factory is a standalone container registry in Go. It speaks OCI
Distribution v1.1 and the Docker Registry HTTP API v2, and stores Docker and OCI
images, multi-platform indexes and OCI artifacts. It needs no other service:
third-party images don't need a Git repository, and pulls don't need Combine.

## Run

```sh
mise run build:dev
build/factory daemon --bootstrap-admin user:<sub> \
  --oidc-issuer https://id.example --oidc-audiences factory
```

Every flag of `factory daemon --help` can also be set in the environment
(`--data-dir` is `FACTORY_DATA_DIR`) or in the config file. They are only what
is needed to start; limits and access are kept in the database.

- **Database:** a SQLite file, or a `postgres://` URL in `--db`.
- **Blobs:** in `--data-dir`, in S3-compatible storage, in both, or in the database:
  see [Storage](#storage). With PostgreSQL, and blobs in S3-compatible storage or the
  database, Factory needs [no disk](#without-a-disk).
- **TLS:** `--tls-cert` for the main listener, and `--mtls-addr` for one that
  signs callers in by client certificate. Renewed files are read by themselves.
- Behind a proxy that ends TLS, set `--public-url`: clients get their tokens there.
- Run one process per database, data directory and bucket prefix. Its locks keep garbage
  collection and pushes apart.

`/v1/health`, `/ui/health` and `/metrics` need no sign-in.

## Command line

The same `factory` manages a running Factory, by the API below and with its
permissions:

```sh
export FACTORY_URL=https://factory.example FACTORY_TOKEN_FILE=~/.factory-token
factory namespaces create library --quota 10GiB
factory repos create --namespace $NAMESPACE_ID valkey
factory images list --repo $REPO_ID --q latest
factory pins create production --repo $REPO_ID --digest sha256:<running> --kind deployed
factory tag-policy set --repo $REPO_ID --pattern 'v*' --expected-revision 1
factory api-keys create ci      # shows the key, once, and its principal
factory grants create --principal key:$KEY_ID --capability registry:read --namespace $NAMESPACE_ID
factory retention repo preview --repo $REPO_ID
factory gc                      # only counts; --mode sweep --confirm deletes
factory storage usage
```

| Flag | Environment | |
|---|---|---|
| `--url` | `FACTORY_URL` | default `http://127.0.0.1:17400` |
| `--token-file` | `FACTORY_TOKEN_FILE` | file with a bearer token or API key |
| `--ca-cert` | `FACTORY_CA_CERT` | more authorities to trust |
| `--client-cert`, `--client-key` | `FACTORY_CLIENT_CERT`, `FACTORY_CLIENT_KEY` | for the listener that signs in by certificate |
| `--json` | | print the API's answer as it is; nothing if it has none, as after most deletes |

`instance`, `namespaces`, `repos`, `images`, `pins`, `tag-policy`, `grants`,
`api-keys`, `retention`, `gc` and `storage` have the rest in their `--help`. A
command that is refused exits with 1 and says why on stderr. `pins update`,
`tag-policy set` and `retention ... set` replace everything: a note, pattern or
limit that is left out is gone. `storage set-settings` changes only what is given.

`retention repo apply`, `gc --mode sweep` and `storage decrypt` do nothing without
`--confirm`. `gc --repo` has no dry run, since the API has none for one repository,
and so needs `--mode sweep` too.

## Namespaces and repositories

An image is `<namespace>/<repository>:<tag>`. Both are created explicitly, and
pushing never creates one. Storage, grants and tokens are bound to their
immutable IDs, so a name that is used again starts empty, with no access.

```sh
api() { curl -sS -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' "$URL/api/v1$1" "${@:2}"; }
api /namespaces -d '{"slug": "library", "idempotency_key": "1"}'
api /namespaces/$NAMESPACE_ID/repositories -d '{"name": "valkey", "idempotency_key": "1"}'
```

The API is `workfort.factory.v1` of [Proto](https://github.com/Work-Fort/Proto),
as snake_case ProtoJSON. Creates need an `idempotency_key`: the same request
with the same key gets its original answer. Lists have pages (`page_size`,
`page_token`), and `q` finds what has a text in its name, or in the tags and
digest of an image. Grants and keys come in pages only if one of these is given.
Errors are a `FactoryError`. Grants, keys, settings, quotas and
the `PATCH` and `DELETE` routes are Factory's own and not in that contract.

| Path below `/api/v1` | Methods |
|---|---|
| `/instance` | `GET` |
| `/namespaces`, `/namespaces/{id}` | `GET`, `POST`; `GET`, `PATCH`, `DELETE` |
| `/namespaces/{id}/repositories` | `GET`, `POST` |
| `/repositories/{id}` | `GET`, `PATCH`, `DELETE` |
| `/repositories/{id}/images`, `/repositories/{id}/images/{digest}` | `GET` |
| `/repositories/{id}/pins` | `GET`, `POST` |
| `/repositories/{id}/pins/{name}`, `/repositories/{id}/pins/{name}/delete` | `PUT`; `POST` |
| `/repositories/{id}/tag-policy` | `GET`, `PUT` |
| `/repositories/{id}/storage` | `GET` |
| `/retention-policy`, `/repositories/{id}/retention-policy` | `GET`, `PUT` |
| `/repositories/{id}/retention/preview`, `/repositories/{id}/retention/apply` | `POST` |
| `/repositories/{id}/gc` | `POST` |
| `/gc` | `POST` |
| `/grants`, `/grants/{id}` | `GET`, `POST`; `DELETE` |
| `/api-keys`, `/api-keys/{id}` | `GET`, `POST`; `DELETE` |
| `/settings` | `GET`, `PATCH` |

## Keep and collect

A **pin** keeps an image by its digest: `IMAGE_PIN_KIND_DEPLOYED`, `_ROLLBACK` or
`_RELEASE`. A **tag policy** makes the tags that match a pattern, such as `v*`,
immutable: they can be made, but not moved or deleted. Both protect the whole
image, with every platform and layer. Deleting any of it is refused (`403`), and
so is deleting the repository (`409`).

```sh
api /repositories/$REPO_ID/tag-policy -X PUT -d '{"immutable_patterns": ["v*"], "expected_revision": "1"}'
api /repositories/$REPO_ID/pins -d '{"pin_name": "rollback", "digest": "sha256:<running>", "kind": "IMAGE_PIN_KIND_ROLLBACK", "idempotency_key": "2"}'
api /repositories/$REPO_ID/pins/production -X PUT -d '{"digest": "sha256:<new>", "kind": "IMAGE_PIN_KIND_DEPLOYED", "expected_revision": "7"}'
```

Pin what runs as the rollback first, and then move the deployed pin, as above:
so the old image is protected all the time. A change names the revision that it
is based on, and fails with `409` if there is a newer one.

`POST /gc` with `{"mode": "GC_MODE_DRY_RUN"}` counts what no tag or pin leads to
in any repository, and `GC_MODE_SWEEP` deletes it. It needs `registry:gc` or
`registry:admin` on the service. What was pushed within `gc_grace_seconds` stays,
and so do signatures and other artifacts that refer to a kept image. Pushes and
changes wait meanwhile, for up to 10 seconds, and are then told to try again
(`503`, or `409` in the API). Pulls go on. `/repositories/{id}/gc` only deletes the
blobs of one repository that have no manifest there. It needs `registry:gc` on the repository
or its namespace, or `registry:admin` on the service.

### Old tags

A **retention policy** says which tags are old: all but the `keep_last_tags`
newest and those that changed in the last `max_age_days`. 0 is no limit, and a
tag that either limit keeps stays. So does everything that a pin or an immutable
tag protects, and what was pushed within `gc_grace_seconds`. Old tags are deleted
with the manifests that nothing leads to after that; no manifest is while an
upload to the repository is unfinished.

`/retention-policy` is the default of the service, for its admins. A repository
uses that, or has a `rule` of its own, even one that turns it off:

```sh
api /repositories/$REPO_ID/retention-policy -X PUT -d '{"source": "RETENTION_POLICY_SOURCE_CUSTOM", "rule": {"enabled": true, "keep_last_tags": 10, "max_age_days": 30}, "expected_revision": "1"}'
```

With `enabled`, old tags are deleted every 10 minutes, in steps, and the log says
which rule did it (`retention applied`). Without it, `/retention/preview` shows
what the rule would delete, and gives a `preview_token` for 15 minutes.
`/retention/apply` deletes only what the preview listed. It skips what was moved,
pushed again, protected or needed since, or is gone already, and names it in
`skipped_tags` and `skipped_manifests`. If the preview has expired or the policy
has changed, it deletes nothing (`409`). A preview of a `candidate_rule` has no token. This takes
`registry:admin` on the repository, its namespace or the service; `registry:gc`
alone doesn't allow it.

Layers stay, and count, until the next `/gc`. How much that would free also
depends on repositories that the caller may not see, so only who also has
`registry:admin` or `registry:gc` on the service is told.

### What is stored

`/repositories/{id}/storage` says what pins and immutable tags keep. Images share
layers, so its numbers overlap. `GET /v1/storage/usage` on both listeners (not
below `/api/v1`) is the `StorageUsage` that every WorkFort service has: the
repositories that the caller may read, the largest first. `fort_totals` needs
`registry:admin` or `registry:gc` on the service.

Bytes are counted as quotas are: a layer once in each repository that has it,
however many images there need it. A layer that was mounted from another
repository is a copy of its own and counts there too, even if the disk has it
only once.

## Storage

`--s3-endpoint` and the flags next to it say how to reach S3-compatible storage
such as Cloudflare R2. The setting `storage_mode` says what it is used for:

| `storage_mode` | Blobs are | Pulls |
|---|---|---|
| `local` | in `--data-dir` | from the disk |
| `s3` | in object storage | by a signed link (`307`) |
| `dual` | in `--data-dir`, and copied to object storage in the background | from the disk, or by a signed link if it isn't there |
| `db` | in the [database](#in-the-database) | from the database |

A database that has no mode yet starts with that of `--storage-mode`, or without that
with `s3` if object storage is configured, and else with `local`. If there are blobs
on the disk already it also starts with `local`: adding object storage changes nothing
until you choose a mode. Later `--storage-mode` changes nothing; the setting does.

```sh
api /settings -X PATCH -d '{"storage_mode": "dual"}'
```

An upload waits where the mode keeps blobs until it is complete: in `--data-dir`, in
the `s3` mode in object storage, below `uploads/`, or in the `db` mode in the database.
It is checked against its digest before it becomes a blob.

In the `dual` mode a push is answered (`201`) when the disk has the blob and the
database knows that it is still to be replicated. **Until that is done the disk
has the only copy.** What fails is tried again after 1 second to 5 minutes, also
after a restart. A blob that is missing on the disk is linked to, and fetched
back in the background: it is served from the disk again once its size and digest
were checked. Deletions go to both storages, and are repeated until both are done.

A signed link works for anyone who has it until it expires. Object storage must
have another host name than Factory, or clients may send it their registry token
too. Give the bucket a lifecycle rule that aborts incomplete multipart uploads,
since a process that is killed can leave some.

| Setting | Default | |
|---|---|---|
| `replication_concurrency` | 4 | uploads to object storage at a time, 1 to 32 |
| `hydration_concurrency` | 4 | downloads back to the disk at a time, 1 to 32 |
| `replication_stall_age_seconds` | 1800 | when waiting blobs count as stalled, at least 60 |

### In the database

The `db` mode keeps blobs and unfinished uploads in SQLite or PostgreSQL, next to
everything else, so a backup of the database is a backup of the registry. It needs
neither `--data-dir` nor object storage:

```sh
factory daemon --storage-mode db
```

Keep `--storage-mode db` at every start: without it, and without `--s3-endpoint`,
`--data-dir` gets its default and the directory is made, though nothing is kept there.

Blobs are stored in pieces of 4 MiB, so an upload or download takes little memory
however large the blob is, and a layer that is mounted from another repository is
stored once. Every pull goes through Factory and the database. For a busy registry,
or a large one, the other modes are faster. What is deleted makes room for new blobs,
but doesn't shrink the files of the database by itself: that takes a `VACUUM` of
SQLite, or a `VACUUM FULL` of PostgreSQL.

### Without a disk

With a `postgres://` URL in `--db`, and with `--s3-endpoint` or `--storage-mode db`,
leave `--data-dir` out:

```sh
factory daemon --db postgres://... --s3-endpoint https://... --s3-bucket images \
  --s3-access-key-id ... --s3-secret-key-file /run/secrets/s3
factory daemon --db postgres://... --storage-mode db
```

Factory then writes nothing to the disk, not even temporary files, and can run with
a read-only file system. With object storage an upload takes about 16 MiB of memory,
however large the blob is. Only the storage modes `s3` and `db` work: the others are
refused (`400`), and a database that is in one of them doesn't start without its
`--data-dir`. The
container image sets `FACTORY_DATA_DIR`, and `FACTORY_DB` to a file: set the first
to an empty value, and the second to the URL.

### Changing the mode

Changing to `dual` queues all blobs that object storage lacks. Changing to `s3` is
refused (`409`) while there are any, or while object storage has any
[encrypted](#encrypted-backup). The mode changes when the pushes under way
have ended, and others wait meanwhile, as during a collection. After leaving `s3`
or `dual`, keep object storage configured: blobs may only be there.

Nothing moves blobs into the database or out of it. So changing to `db`, or from it,
is refused (`409`) while there are any blobs, and uploads under way have to begin
again. To move a registry, start another Factory in the mode that you want, and copy
the images there [by their digest](#import-images-of-others).

`/metrics` has `factory_blob_replication_pending_blobs`, `_pending_bytes`,
`_oldest_age_seconds`, `_stalled` and `_total{result}`, and
`factory_blob_hydration_total{result}`, where `result` is `ok`, `error` or
`fenced` (the blob was deleted or pushed again meanwhile).
`factory_blob_durability_incidents_total` counts how often a blob was found
missing that has no good copy elsewhere. Its log line starts with
`DURABILITY INCIDENT` and names the blob; pushing it again repairs it. Alert on:

```yaml
- alert: FactoryReplicationStalled
  expr: factory_blob_replication_stalled == 1
  for: 5m
- alert: FactoryBlobLost
  expr: increase(factory_blob_durability_incidents_total[15m]) > 0
- alert: FactoryReplicationUnknown
  expr: absent(factory_blob_replication_stalled)
  for: 5m
```

### Encrypted backup

In the `dual` mode the copies in object storage can be encrypted before they leave,
so that whoever runs or reads the bucket learns only how many blobs there are, their
sizes and digests, and the IDs of namespaces, repositories and keys. The disk keeps
them in plain, and pulls from there are as fast as before.

`--s3-encryption-key-file` (`FACTORY_S3_ENCRYPTION_KEY_FILE`) names a file with the
keys. It is read at the start, and needs `--s3-endpoint`. Each line is
`<key ID>:<base64 of 32 random bytes>`; empty lines and those that start with `#`
don't count. IDs are 1 to 64 letters, digits, `.`, `_` and `-`, and each is used once.
The first key encrypts, and the others only decrypt.

```sh
echo "2026-01:$(openssl rand -base64 32)" > keys && chmod 400 keys
api /settings -X PATCH -d '{"storage_mode": "dual", "encrypt_remote_blobs": true}'
api /storage/status
```

**Keep a copy of the key file somewhere else than the backup, and than this machine.
Without its keys the backup is worth nothing, and nobody can recover it.** Keys are
never stored in the database, logged or shown by the API.

- **Turning it on** encrypts new pushes, and queues everything that object storage
  has in plain. A blob that is only there is fetched to the disk first. Each plain
  object stays until its encrypted copy was read back and checked, and is deleted
  then.
- **Pulls** of a blob that is missing on the disk get `503` with `Retry-After`
  instead of a link, while it is fetched, decrypted and checked. Clients that don't
  try again by themselves have to be started again.
- **Turning it off** changes only what is pushed from then on. What is encrypted
  stays encrypted, also when it is pushed again, and still needs its keys.
- **To decrypt the backup** turn it off, and then ask for it. Each encrypted object
  stays until its plain copy was read back and checked. The `s3` mode can be chosen
  once that is done.

  ```sh
  api /settings -X PATCH -d '{"encrypt_remote_blobs": false}'
  api /storage/decrypt -d '{"confirm": true}'
  ```

- **To change the key** put a new line first, keep the old ones, and restart. Blobs
  that were encrypted before keep their old key, so that has to stay in the file.
  Factory doesn't start without a key that a blob needs, also with the encryption
  turned off.

`GET /api/v1/storage/status` says how blobs are really stored, whatever the settings
ask for. The backup is encrypted when `plaintext_remote_blobs`, `unsynced_blobs` and
`pending_plaintext_removals` are all 0. `pending_plaintext_removals` counts plain
objects that have been replaced, or whose upload failed, and are still to be deleted;
`failed_plaintext_removals` are those of them where that failed at least once. It is
tried again every 10 minutes. `durability_incidents` counts since the last start.
`/metrics` has `factory_blob_remote_encrypted_blobs`,
`factory_blob_remote_plaintext_blobs` and `factory_blob_plaintext_cleanup_pending`.

What was in plain before may have been read, and may still be around:

- A signed link that was given out before works until it expires, after at most
  `signed_url_ttl_seconds`, or until its object is deleted. A client that starts a
  download by such a link after that gets `404`, and has to pull again.
- With versioning, object lock or a retention policy on the bucket, or a backup of
  it, deleting an object leaves its old versions there. Delete them yourself, by a
  lifecycle rule for noncurrent versions for example. Factory doesn't see them.

**To restore after the disk was lost** you need the database, which also has the
factory ID that the encryption is bound to, the key file and the bucket. Start with
an empty `--data-dir`. Pulls work at once, by fetching what they need, and this
fetches the rest:

```sh
api /storage/hydrate -X POST
```

It answers with how many blobs are missing (`queued_blobs`, `queued_bytes`). What is
queued is forgotten at a restart, and a fetch that failed isn't repeated by itself:
ask again until the answer is 0.

The three `/api/v1/storage` endpoints are for service admins. To go back to a version
before this one, decrypt the backup first: earlier versions take encrypted copies for
missing. The format is described in `internal/infra/blobcrypto`.

## Import images of others

Factory never fetches an image by itself. Copy it once, by its digest, with any
OCI client. This takes every platform along, and the digest stays the same:

```sh
crane copy docker.io/valkey/valkey@sha256:<digest> registry.example/library/valkey:v8.1.0
```

To record where it came from, attach an artifact of the type
`application/vnd.workfort.import.v1+json` with the annotations
`dev.workfort.import.source.ref` and `dev.workfort.import.source.digest`, for
example with `oras attach`. The API shows this under `client_metadata`, with
everything else that a client said: nobody checked it, and it is no build receipt.

## Access

Nothing is public. A grant gives a principal one capability on a repository, or
on a namespace with all its repositories:

| Capability | Allows |
|---|---|
| `registry:read` | pull |
| `registry:write` | push (clients need `registry:read` too) |
| `registry:admin` | manage it and its grants, and delete content |
| `registry:gc` | collect garbage; on the service, that of all repositories |
| `registry:pin` | manage the pins below its `pin_prefix`: see [Delegated pins](#delegated-pins) |

`registry:admin` on neither a namespace nor a repository makes a service admin, who
has every capability on the service and on all namespaces and repositories,
including those that later versions add. This needs no further grants: a service
admin can pull, push, delete and collect garbage anywhere.

Otherwise none implies another, except that the control API also shows what
`registry:admin` manages and where `registry:pin` applies.

Principals are `user:<sub>` (OIDC), `mtls:<name>` (client certificate),
`key:<id>` (a robot's API key) and `project:<id>`: the members of a Hive project,
as told by `--hive-url`. Projects can only be granted access to namespaces with
that `project_id`. A namespace without one is open only to principals that are
granted access by name.

```sh
api /api-keys -d '{"name": "ci"}'      # the answer has the key, once, and its principal
api /grants -d '{"principal": "key:<id>", "capability": "registry:read", "namespace_id": "<id>"}'
docker login registry.example -u ci    # the password is the key; any user name will do
```

`/v2/token` exchanges an API key, OIDC token or client certificate for a token
that is good for a few minutes, only on `/v2/`, and only for what was both asked
for and granted. Grants are checked again at every request, so taking one away
works at once.

### Delegated pins

`registry:pin` lets a deployment controller keep the images that it runs, without
`registry:admin`. It shows the repository, its images and its pins in the API, and
allows nothing else: pulling still takes `registry:read`.

```sh
api /grants -d '{"principal": "key:<id>", "capability": "registry:pin", "image_repo_id": "<id>", "pin_prefix": "berlin."}'
```

- Such a grant is on a repository or namespace, never on the service, and must have
  a `pin_prefix`: 2 to 127 of `a-z`, `0-9`, `.`, `_` and `-`, ending with one of the
  last three. No other capability has one.
- `berlin.` covers `berlin.deployed`, but neither `berlin.` itself nor
  `berlin2.deployed`.
- Prefixes can't overlap: with `berlin.` granted, `berlin.` and `berlin.eu.` are
  refused (`409`) for the same repository, for anyone. A grant on a namespace counts
  in all its repositories. Different repositories can have the same prefix.

A pin that is made this way belongs to its prefix, and only grants with exactly
that prefix, and admins, can change it. **Pins that an admin made, and all from
before there were prefixes, are for admins only, whatever their name.** To hand one
over, an admin sends `"owner_scope": "berlin."` when creating or updating it, and
`""` takes it back. Without `owner_scope` an update by an admin leaves the owner as
it is. Answers don't show it, since the contract has no field for it.

To rotate a credential, grant the same prefix to the new principal and name the old
grant. Both happen in one step, and the new principal has all pins of the prefix:

```sh
api /grants -d '{"principal": "key:<new>", "capability": "registry:pin", "image_repo_id": "<id>", "pin_prefix": "berlin.", "replaces_grant_id": "<old>"}'
```

Deleting the old grant first and then making the new one works too, with a gap.

**Give each installation a principal and a prefix of its own.** Several prefixes
granted to one credential that installations share don't isolate them: each can
then change the pins of all.

## Web UI

[Scope](https://github.com/Work-Fort/Scope) loads the UI from `/ui/remoteEntry.js`
and shows it at `/factory`: namespaces, repositories, images, pins, tag policies,
grants, API keys, clean-ups, and the storage with its encrypted backup. It can do
what the person who is signed in to Scope may do in the API. `/ui/health` answers
`200` with the UI's hash, or `267` from a binary that was built without the UI.

## Develop

`mise run ci` runs everything that CI does. `mise install` gets the tools, with
`crane` for the test of importing an image. Set `FACTORY_TEST_POSTGRES_DSN` to a
server where the tests may create databases to run them on PostgreSQL too.

The UI is in `web`: SolidJS with the components of `@voidable/ui`, and no CSS of
its own. `mise run web:build` builds it, and `build:release` embeds that.
`mise run build:dev` leaves it out. For `pnpm dev` in `web`, set `FACTORY_URL` to a
running Factory; requests are sent on without signing in, which Scope does otherwise.

The layout is hexagonal: `internal/domain` has the types and ports,
`internal/app` the rules, `internal/infra` the adapters, and `cmd/factory` wires
them. `TestNothingGoesAroundThePorts` keeps it that way.

## License

Licensed under the Apache License, Version 2.0. See [LICENSE](LICENSE).
