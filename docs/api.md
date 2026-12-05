# API

## `DuckDBEndpoint`

`DuckDBEndpoint` is namespaced and belongs to
`duckdb.openeverest.io/v1alpha1`.

### Core fields

- `spec.target.adapter` names the target adapter. Supported values are `generic`
  and `ducklake`.
- `spec.target.connectionSecretRef` points to the normalized target Secret in
  the same namespace.
- `spec.accessMode` is `ReadOnly` (default) or `ReadWrite`.
- `spec.replicas` is a fixed endpoint worker count, defaulting to `1`.
- `spec.runtime.version` may pin the expected DuckDB version.
- `spec.runtime.image` may override the endpoint runtime image.
- `spec.query` declares transport-neutral timeout and result bounds.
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

{"sql":"SELECT $1 AS value","parameters":[42]}
```

Successful responses contain ordered column names and JSON rows:

```json
{
  "columns": ["value"],
  "rows": [{"value": 42}],
  "rowCount": 1,
  "truncated": false
}
```

The server caps request size, wraps row-producing queries in prepared
statements, applies the CRD row limit plus one-row truncation detection, and
uses the configured wall-clock timeout. `ReadOnly` endpoints execute queries in
a DuckDB read-only transaction. One long-lived DuckDB process is reused for
that replica's queries; cancellation terminates and recreates the session.

Stable statuses are:

| Status | Meaning |
| --- | --- |
| `200` | Query completed |
| `400` | Invalid JSON shape or missing SQL |
| `401` | Missing or invalid bearer token |
| `413` | Request exceeds 1 MiB |
| `422` | DuckDB rejected the SQL or a parameter |
| `429` | Endpoint concurrency bound reached |
| `504` | Query timeout |
| `503` | DuckDB process unavailable |

### Status

Status contains:

- `observedGeneration`;
- `resolvedTarget` (`type`, DuckDB version, revision, and capabilities only);
- endpoint address and ready replica information when available;
- standard Kubernetes conditions.

The `Ready` condition reflects the endpoint Deployment rollout. A resolved
target whose workers are unavailable is reported as `WorkloadProgressing`.

Credentials and complete target Secrets are never published in status.

## Validation

The CRD enforces structural limits. The controller performs cross-field and
Secret validation because Kubernetes schema validation cannot safely inspect a
referenced Secret.

`ReadWrite` is accepted structurally in Phase 1 but the target must advertise
the `write` capability. This mode accepts a single DDL or DML statement and
returns any bounded result metadata DuckDB emits. Runtime writer coordination
is deferred to Phase 4.
Read-only requests reject obvious mutating, session-changing, and extension
install/loading statements before DuckDB execution and additionally run inside
a read-only transaction.
