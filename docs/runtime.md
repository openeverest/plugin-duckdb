# Runtime policy

## Supported DuckDB version

Phase 1 supports DuckDB `1.5.6`.

The plugin image embeds DuckDB from the upstream multi-architecture image:

```text
docker.io/duckdb/duckdb@sha256:6f42e04517e2445b525d105dcfd12ef774c30d29f7e124c72daaf655fcffc0bb
```

The image installs the pinned `postgres`, `httpfs`, and `ducklake` extensions at build
time. Runtime pods load them from their non-root home before restricting local
paths and disabling extension autoinstall; connector execution does not
download extensions at query time.

The endpoint runtime starts by executing `duckdb --version` and refuses to
start if that binary does not match the contract-advertised version.

## Runtime image

By default, every endpoint uses the same plugin image as the controller. The
chart passes that exact deployment image through
`--default-runtime-image`.

An explicit `spec.runtime.image` is an advanced override. Compatible images
must provide:

- `/runtime`, the plugin endpoint runtime executable;
- `/duckdb-launcher`, the Landlock sandbox launcher;
- `/duckdb`, the supported DuckDB executable;
- a non-root runtime suitable for a read-only root filesystem.

Production installs should pin the plugin image by digest. Release tags are
intended for immutable published artifacts; development tags are not a
compatibility guarantee.

## Extensions

The supported connector image installs the pinned `postgres`, `httpfs`, and `ducklake`
extensions at build time and has no runtime extension-download path. The CRD
accepts a future `spec.runtime.extensions` list, but a non-empty list remains
rejected with `UnsupportedRuntime`.

## Startup and health

The endpoint runtime exposes:

- `GET /healthz` — process liveness;
- `GET /readyz` — readiness after the DuckDB version check;
- `GET /metrics` — bounded-cardinality Prometheus runtime metrics;
- `GET /api/v1/info` — non-secret endpoint, runtime, and access-mode metadata;
- `POST /api/v1/query` — authenticated, bounded query execution;
- `GET /api/v1/queries/{id}` — query status and retained result;
- `DELETE /api/v1/queries/{id}` — cancel an active query.

The runtime starts one `/duckdb -json -batch -no-init` process and keeps it for
the lifetime of the replica. Each row-producing query is prepared and executed
inside a transaction. `ReadOnly` endpoints use a read-only `SELECT` wrapper and
roll back. `ReadWrite` endpoints commit one prepared SQL statement and are
limited to one replica by a target-scoped controller Lease.
The gateway adds a random response marker and reads only that bounded command
result. The server enforces row and encoded-byte limits, while DuckDB is
configured with explicit memory and temporary-directory limits. Client or
explicit cancellation terminates and recreates the DuckDB session.

## PostgreSQL wire compatibility

The runtime can optionally listen for PostgreSQL v3 wire-protocol clients when
started with `--postgres-listen-address`. Clients authenticate with the fixed
warehouse username configured by `--postgres-username` and the same
endpoint-owned query token used by the HTTP query API. The listener supports
simple queries plus prepared statements and portals through PostgreSQL's
extended protocol.

PostgreSQL statements are translated into the existing bounded query request;
they do not bypass DuckDB version, timeout, result, quota, read-only, audit, or
credential-lockdown policy. The protocol is a compatibility surface for clients
issuing DuckDB SQL, not a claim of PostgreSQL SQL or extension compatibility.

When the runtime is given `--postgres-tls-cert-file` and
`--postgres-tls-key-file`, it requires TLS negotiation before PostgreSQL
startup. Plain connections receive a fatal `SSL is required` response. The
endpoint controller mounts a referenced same-namespace TLS Secret read-only and
passes these paths to the runtime. Without a TLS Secret the listener is intended
for a trusted cluster network only.

On `SIGTERM`, readiness changes to `503` before HTTP shutdown begins. New
queries are rejected with `endpoint_draining` and `Retry-After: 1`, while
already-admitted requests may finish during the grace period. The Deployment
keeps one replacement surge slot and zero unavailable slots during rolling
replacement. Read replicas are disposable; query-status records remain
replica-local for bounded retention and routing works while that owner is
alive. Once a pod is removed, its state is unavailable, while every successful
POST remains a read-only, retry-safe operation.

Every endpoint also owns a headless peer Service. The runtime encrypts the
executing replica identity into a returned, opaque query ID using a key derived
from the endpoint query token. Later status and cancellation operations are
relayed directly to that owner. Requests containing a caller's original
logical ID are broadcast only within the private peer Service so an in-flight
query can be canceled before the POST response exposes its opaque ID. The
implementation publishes no pod IP or peer DNS name to clients.

## Observability

The runtime exposes query counts by fixed outcome (`succeeded`, `failed`,
`timed_out`, `canceled`, and `rejected`), active queries, duration, returned
rows, and response bytes. Labels never include SQL, parameters, query IDs,
endpoint names, or Secret-derived values.

The controller exports `duckdb_endpoint_replicas{state="desired|ready"}` for
each endpoint and records `ScalingActive`, HPA, and workload transition events.
Events contain policy state, not SQL, credentials, or target data.

For endpoints created with an OpenEverest lakehouse label, the controller also
reconciles an optional Prometheus Operator `PodMonitor`. If the `PodMonitor` CRD
is unavailable, endpoint reconciliation continues without it. The monitor is
owned by the endpoint and scoped to its runtime pods.

The plugin backend records redacted OpenEverest lifecycle events for interactive
query submission, completion, rejection, failure, and cancellation. Job phase
changes are recorded by the controller. Notes contain actor attribution,
endpoint/Instance identity, a truncated SQL fingerprint, timing, row count, or
an error code; they never contain SQL text, parameters, result data, tokens, or
provider/source Secrets.

The controller creates an endpoint-owned query token Secret. The runtime mounts
the token and requires a matching bearer token for every query. The connection
Secret remains a separate read-only mount consumed only by adapter-approved
startup SQL. Immediately after adapter startup, the runtime restricts DuckDB
local filesystem access with Linux Landlock to the DuckDB binary, packaged
extensions, system libraries, DNS/TLS files, and its spill directory. Startup
file references are resolved from the mounted connection Secret before the
untrusted query process is launched, so mounted Secrets and other pod-local
paths are outside the child process sandbox. The runtime also disables
extension autoinstall, persistent-secret storage, and unredacted-secret output
before accepting user queries. Remote target access remains available.
