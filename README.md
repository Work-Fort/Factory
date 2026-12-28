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
- **Blobs:** in `--data-dir`, or in S3-compatible storage with `--s3-endpoint`
  and the settings next to it. With S3, clients download blobs from the storage
  by short-lived signed links (`307`). A link works for anyone who has it until
  it expires. The storage must have another host name than Factory, or clients
  may send it their registry token too. Uploads go through `--data-dir`.
- **TLS:** `--tls-cert` for the main listener, and `--mtls-addr` for one that
  signs callers in by client certificate. Renewed files are read by themselves.
- Behind a proxy that ends TLS, set `--public-url`: clients get their tokens there.
- Run one process per database and data directory. Its locks keep garbage
  collection and pushes apart.

`/v1/health`, `/ui/health` and `/metrics` need no sign-in.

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
`page_token`). Errors are a `FactoryError`. Grants, keys, settings, quotas and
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
in any repository, and `GC_MODE_SWEEP` deletes it. It needs `registry:gc` on the
service. What was pushed within `gc_grace_seconds` stays, and so do signatures
and other artifacts that refer to a kept image. Pushes and changes wait
meanwhile, for up to 10 seconds, and are then told to try again (`503`, or `409`
in the API). Pulls go on. `/repositories/{id}/gc` only deletes the blobs of one
repository that have no manifest there.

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

None implies another, except that the control API also shows what `registry:admin`
manages. `registry:admin` on neither a namespace nor a repository makes a service
admin, who manages and sees everything but can't pull any image without a grant.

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

## Develop

`mise run ci` runs everything that CI does. `mise install` gets the tools, with
`crane` for the test of importing an image. Set `FACTORY_TEST_POSTGRES_DSN` to a
server where the tests may create databases to run them on PostgreSQL too.

The layout is hexagonal: `internal/domain` has the types and ports,
`internal/app` the rules, `internal/infra` the adapters, and `cmd/factory` wires
them. `TestNothingGoesAroundThePorts` keeps it that way.

## License

Licensed under the Apache License, Version 2.0. See [LICENSE](LICENSE).
