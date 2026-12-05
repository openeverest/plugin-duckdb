# Runtime policy

## Supported DuckDB version

Phase 1 supports DuckDB `1.5.6`.

The plugin image embeds DuckDB from the upstream multi-architecture image:

```text
docker.io/duckdb/duckdb@sha256:6f42e04517e2445b525d105dcfd12ef774c30d29f7e124c72daaf655fcffc0bb
```

The endpoint runtime starts by executing `duckdb --version` and refuses to
start if that binary does not match the contract-advertised version.

## Runtime image

By default, every endpoint uses the same plugin image as the controller. The
chart passes that exact deployment image through
`--default-runtime-image`.

An explicit `spec.runtime.image` is an advanced override. Compatible images
must provide:

- `/runtime`, the plugin endpoint runtime executable;
- `/duckdb`, the supported DuckDB executable;
- a non-root runtime suitable for a read-only root filesystem.

Production installs should pin the plugin image by digest. Release tags are
intended for immutable published artifacts; development tags are not a
compatibility guarantee.

## Extensions

Phase 1A does not install extensions at startup. This avoids runtime network
access, non-reproducible extension selection, and an extension/image mismatch.
The CRD accepts a future `spec.runtime.extensions` list, but a non-empty list is
currently rejected with `UnsupportedRuntime`.

DuckLake and other extension-backed adapters will require a later, explicit
policy for build-time extension packaging and offline installation.

## Startup and health

The endpoint runtime exposes:

- `GET /healthz` — process liveness;
- `GET /readyz` — readiness after the DuckDB version check;
- `GET /api/v1/info` — non-secret endpoint, runtime, and access-mode metadata.

Query execution is added in Phase 1B. The stable runtime process and health
surface intentionally exist before query transport is implemented.
