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
api /namespaces/$NAMESPACE_ID/repositories -d '{"name": "valkey"}'
```

| Path below `/api/v1` | Methods |
|---|---|
| `/instance` | `GET` |
| `/namespaces`, `/namespaces/{id}` | `GET`, `POST`; `GET`, `PATCH`, `DELETE` |
| `/namespaces/{id}/repositories` | `GET`, `POST` |
| `/repositories/{id}` | `GET`, `PATCH`, `DELETE` |
| `/repositories/{id}/gc` | `POST` |
| `/grants`, `/grants/{id}` | `GET`, `POST`; `DELETE` |
| `/api-keys`, `/api-keys/{id}` | `GET`, `POST`; `DELETE` |
| `/settings` | `GET`, `PATCH` |

## Access

Nothing is public. A grant gives a principal one capability on a repository, or
on a namespace with all its repositories:

| Capability | Allows |
|---|---|
| `registry:read` | pull |
| `registry:write` | push (clients need `registry:read` too) |
| `registry:admin` | manage it and its grants, and delete content |
| `registry:gc` | collect garbage |

None implies another. `registry:admin` on neither a namespace nor a repository
makes a service admin, who manages everything but can't read any image without a
grant.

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

`mise run ci` runs everything that CI does. Set `FACTORY_TEST_POSTGRES_DSN` to a
server where the tests may create databases to run them on PostgreSQL too.

The layout is hexagonal: `internal/domain` has the types and ports,
`internal/app` the rules, `internal/infra` the adapters, and `cmd/factory` wires
them. `TestNothingGoesAroundThePorts` keeps it that way.

## License

Licensed under the Apache License, Version 2.0. See [LICENSE](LICENSE).
