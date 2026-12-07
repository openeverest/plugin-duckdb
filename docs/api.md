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
- `spec.runtime.version` may pin the expected DuckDB version.
- `spec.runtime.image` may override the endpoint runtime image.
- `spec.query` declares transport-neutral timeout, row/byte, memory, spill, and
  concurrency bounds.
- `spec.quotas` bounds each authenticated identity and group and the endpoint's
  active jobs. See [Quotas and usage accounting](quotas.md).
- `spec.exposure` declares an internal query endpoint; public exposure is
  intentionally deferred.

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

`id` is optional, but clients that need to observe or cancel a running request
should generate a stable value containing only letters, numbers, hyphens, or
underscores. The server generates one when omitted.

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
`query_canceled` error when the endpoint observes the cancellation.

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

### Status

Status contains:

- `observedGeneration`;
- `resolvedTarget` (`type`, DuckDB version, revision, and capabilities only);
- endpoint address and ready replica information when available;
- the endpoint-owned query Secret reference, without its value;
- standard Kubernetes conditions.
- effective identity, group, and job quota policy.

The `Ready` condition reflects the endpoint Deployment rollout. A resolved
target whose workers are unavailable is reported as `WorkloadProgressing`.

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
