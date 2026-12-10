# API

## `DuckDBEndpoint`

`DuckDBEndpoint` is namespaced and belongs to
`duckdb.openeverest.io/v1alpha1`.

### Core fields

- `spec.target.adapter` names the target adapter: `generic` or `ducklake`.
- `spec.target.connectionSecretRef` points to the normalized target Secret in
  the same namespace.
- `spec.accessMode` is `ReadOnly` (default) or `ReadWrite`. `ReadWrite` means
  single writer: it requires one replica and the controller acquires a
  target-scoped Lease.
- `spec.replicas` is a fixed endpoint worker count, defaulting to `1`.
- `spec.autoscaling` optionally replaces the fixed count for `ReadOnly`
  endpoints with a controller-owned CPU HPA. It defaults to `minReplicas: 1`,
  `maxReplicas: 10`, 70% CPU utilization, and a 300-second scale-down
  stabilization window. A positive container CPU request is required.
- `spec.autoscaling.scaleToZero` switches from the CPU HPA to an activation
  gateway plus KEDA. It is available only to `ReadOnly` endpoints, keeps the
  stable endpoint at all times, and allows DuckDB workers to reach zero.
- `spec.runtime.version` may pin the expected DuckDB version.
- `spec.runtime.image` may override the endpoint runtime image.
- `spec.query` declares transport-neutral timeout, row/byte, memory, spill, and
  concurrency bounds.
- `spec.quotas` bounds each authenticated identity and group and the endpoint's
  active jobs. See [Quotas and usage accounting](quotas.md).
- `spec.exposure` declares an internal query endpoint; public exposure is
  intentionally deferred.
- `spec.exposure.postgres` optionally enables a PostgreSQL v3 wire endpoint.
  `port` defaults to `5432`; `tlsSecretRef` enables server-side TLS from a
  same-namespace Kubernetes TLS Secret.

The CRD does not contain credentials, provider resource names, or OpenEverest
Instance types.

`spec.runtime.image` is an advanced override for an image that contains both
`/runtime` and the supported `/duckdb` executable. The chart normally supplies
the same pinned plugin image to the controller and each endpoint.

## `POST /api/v1/query`

The endpoint Service exposes an internal query API. Every query request requires
the endpoint-owned bearer token from the `<endpoint>-duckdb-auth` Secret:

```http
POST /api/v1/query
Authorization: Bearer <token>
Content-Type: application/json

{"id":"report-42","sql":"SELECT $1 AS value","parameters":[42]}
```

Successful responses contain ordered column names and JSON rows:

```json
{
  "queryId": "report-42",
  "columns": ["value"],
  "rows": [{"value": 42}],
  "rowCount": 1,
  "truncated": false
}
```

Numbers outside JavaScript's exact integer range and decimal/exponent values
are emitted as tagged wire values:

```json
{"$duckdbType":"number","value":"9007199254740993"}
```

The `value` is the exact DuckDB JSON numeric token. Browser result tools decode
the tag without converting it to a JavaScript number and strip the transport
tag only while serializing lossless CSV/JSON exports. Safe integer tokens retain
the ordinary JSON number representation.

`id` is optional, but clients that need to observe or cancel a running request
should generate a stable value containing only letters, numbers, hyphens, or
underscores. The server generates one when omitted. A scaled runtime returns an
opaque `queryId` whose ownership token is encrypted with the endpoint's shared
query credential. Status and cancellation requests carrying that returned ID
are routed directly to the replica that owns the query record. A caller that
knows only its submitted logical ID can still inspect or cancel an active query;
the receiving replica relays the request across the endpoint's private
headless-Service peers. Replica addresses are never returned to clients.

The server caps request size, wraps row-producing queries in prepared
statements, applies the CRD row limit plus one-row truncation detection, and
uses the configured wall-clock timeout and encoded response-byte limit.
`ReadOnly` endpoints execute queries in a DuckDB read-only transaction. One
long-lived DuckDB process is reused for that replica's queries; cancellation
terminates and recreates the session.

DuckDB is configured with the endpoint's `maxMemoryBytes` and
`maxSpillBytes`. The latter also becomes the size limit of the replica's
temporary `emptyDir`, so spill cannot consume unbounded node-local storage.

## Query status and cancellation

Query state is available while the POST is running and for a bounded retention
window after it completes:

```http
GET /api/v1/queries/report-42
Authorization: Bearer <token>
```

The state is `running`, `canceling`, `succeeded`, `canceled`, `timed_out`, or
`failed`. Terminal records include timestamps, duration, and either the bounded
result or a stable error object. Query records do not store SQL or parameters.

An in-flight query with a known ID can be canceled from another request:

```http
DELETE /api/v1/queries/report-42
Authorization: Bearer <token>
```

Cancellation is accepted while active. The original POST completes with a
`query_canceled` error when the endpoint observes the cancellation. During a
rolling replacement, terminating replicas remain discoverable until their pod
is removed so cancellation can be relayed before graceful shutdown completes.

Stable statuses are:

| Status | Meaning |
| --- | --- |
| `200` | Query completed |
| `400` | Invalid JSON shape or missing SQL |
| `401` | Missing or invalid bearer token |
| `413` | Request exceeds 1 MiB |
| `422` | DuckDB rejected the SQL/parameter or the result byte limit was exceeded |
| `429` | Endpoint, namespace, Instance, identity, group, or job quota reached; retry |
| `404` | Query status record is unknown or expired |
| `409` | Query ID conflict, completed-query cancel, or explicit cancellation |
| `504` | Query timeout |
| `503` | DuckDB process unavailable |

## Reviewed DuckLake explorer query

The OpenEverest backend additionally exposes `POST /api/ducklake/explorer`.
The request contains only:

```json
{
  "namespace": "team",
  "endpoint": "analytics-duckdb",
  "id": "history-42",
  "view": "snapshots"
}
```

`view` is `snapshots` or `tables`. The backend rejects caller-supplied SQL and
unknown views, requires the endpoint's existing read authorization and a
resolved DuckLake read capability, and proxies one reviewed metadata query:

- snapshots: `ducklake_snapshots('lake')`, newest snapshot first;
- tables: `ducklake_table_info('lake')`, ordered by table name.

Both are bounded with `LIMIT 100` and return the normal query response. The
route is read-only and does not expire snapshots, restore tables, or mutate
provider-owned storage or lifecycle state.

### Status

Status contains:

- `observedGeneration`;
- `resolvedTarget` (`type`, DuckDB version, revision, and capabilities only);
- endpoint address and ready replica information when available;
- desired replica and HPA current/desired/last-scale state when available;
- the endpoint-owned query Secret reference, without its value;
- standard Kubernetes conditions.
- effective identity, group, and job quota policy.
- `postgresEndpoint` and `postgresUsername` when PostgreSQL wire exposure is
  enabled; the password is the endpoint-owned token in `querySecretRef`.

The `Ready` condition reflects the endpoint Deployment rollout. A resolved
target whose workers are unavailable is reported as `WorkloadProgressing`.
For an autoscaled endpoint, `Ready` requires the configured minimum rather than
requiring an in-progress scale-up target. `ScalingActive` reports whether the
HPA is active, waiting for metrics, or unavailable.

Credentials and complete target Secrets are never published in status.

Applications must use the OpenEverest plugin backend's `/client/v1` API rather
than connecting to this worker-Service API. The backend exchanges an existing
DuckLake access grant for an endpoint-scoped, short-lived session, paginates
bounded results, and rechecks revocation for every request. The worker token
shown in this section is an implementation detail read only by the backend.
See [the external client API](client-api.md) for its typed contract and TLS
ingress configuration.

## Validation

The CRD enforces structural limits. The controller performs cross-field and
Secret validation because Kubernetes schema validation cannot safely inspect a
referenced Secret.

`ReadWrite` requires the target connection Secret to advertise the `write`
capability and exactly one endpoint replica. A shared Lease named from the
target connection Secret allows at most one plugin-managed writer endpoint per
namespace. A conflicting endpoint is rejected without changing the active
writer. On endpoint deletion, the controller scales the writer to zero and
waits until no replicas remain before releasing the Lease. Pod loss or restart
does not transfer the Lease to another endpoint; an operator replaces or
deletes the endpoint explicitly. Orphaned or manually altered Leases fail closed
until an administrator resolves them.

Lease coordination prevents concurrent plugin-managed writers but does not add
storage durability. A failover to a generic in-memory target starts from that
target's own durable state; only adapters such as DuckLake carry catalog and
object data across endpoint replacement. Generic local data must be treated as
ephemeral unless an adapter explicitly provides durable target storage.

Writer-capable endpoints commit a single prepared SQL statement per transaction.
Read-only endpoints execute bounded `SELECT` wrappers in read-only transactions
and roll them back. Externally coordinated and uncoordinated multi-writer modes
are not supported by the CRD; users must not represent them with `ReadWrite`.

## Read autoscaling

Autoscaling is deliberately limited to read-only workers:

```yaml
spec:
  accessMode: ReadOnly
  autoscaling:
    minReplicas: 2
    maxReplicas: 12
    targetCPUUtilizationPercentage: 70
    scaleDownStabilizationSeconds: 300
  podTemplate:
    resources:
      requests:
        cpu: 250m
```

The controller validates that bounds are positive, `minReplicas` does not
exceed `maxReplicas`, and the CPU target is valid. Bounds default to 1 and 10
and are capped at 100. Kubernetes HPA CPU utilization requires resource
requests. `ReadWrite` never honors this policy: it remains exactly one replica
and keeps the target-scoped Lease.

The HPA owns the Deployment scale subresource only while the policy exists.
Metric absence leaves the last Deployment target intact and is reported as
`MetricsUnavailable`. If the HPA API is unavailable, the controller continues
at the last target (or the configured minimum for a new policy) and reports
`AutoscalerUnavailable`.

Rolling replacements use `maxUnavailable: 0`, `maxSurge: 1`, a five-second
minimum-ready period, and graceful runtime draining. During termination, the
runtime immediately reports not-ready and rejects new queries with
`503 endpoint_draining` plus `Retry-After: 1`. A transport failure through the
plugin backend uses `503 endpoint_unavailable` and the same retry signal.
Queries are read-only, so clients can retry these transient failures.

Scale-to-zero is intentionally unsupported. An ordinary Service with no
endpoints is not an activation gateway: there is no component that can queue,
admit, or wake a workload. A future activation gateway must provide those
semantics before any zero minimum is accepted.
