# External client API

OpenEverest applications can query an authorized DuckDB endpoint without
receiving its DuckLake catalog, object-store, or worker-Service credentials.
This HTTP/JSON API is not PostgreSQL wire, JDBC, or an ODBC endpoint.

## Enable TLS ingress

Enable the optional ingress only in OpenEverest mode:

```yaml
openeverest:
  enabled: true
  externalClient:
    trustedProxyCIDRs:
      - 10.42.0.0/16 # ingress-controller Pod/node source CIDRs only
    ingress:
      enabled: true
      className: nginx
      host: everest.example.test
      tlsSecretName: everest-tls
```

The chart creates a TLS `Ingress` for only `/client/v1` and targets the
plugin backend Service. It never exposes endpoint worker Services. Production
deployments must use a trusted TLS certificate and keep the backend Service as
`ClusterIP`. Additional authentication, body-size, rate-limit, and timeout
policies at the ingress are recommended.

Ingress wiring forces the HTTP-to-HTTPS redirect and HSTS. The backend also
rejects plain requests with `426 tls_required`. It trusts forwarded protocol
headers only from the explicitly configured proxy CIDRs, so an application
cannot spoof HTTPS by adding `X-Forwarded-Proto`. With no CIDRs configured,
the external API fails closed; enabling Ingress without them is a Helm render
error.

The base URL is `https://everest.example.test/client/v1`. The OpenAPI 3.1
description is served from `/client/v1/openapi.yaml`; its source is
`cmd/plugin-backend/openapi-client.yaml`.

## Credentials and sessions

`plugin-user-management` publishes a long-lived `oe_duckdb_...` access key for
each DuckLake `InstanceUser`. That key is a credential for an existing
Instance-scoped access grant, not a second user directory or a catalog
credential.

Exchange the key for an endpoint-scoped session:

```http
POST /client/v1/sessions
Authorization: Bearer oe_duckdb_...
Content-Type: application/json

{"namespace":"team","endpoint":"analytics-duckdb"}
```

The returned `oe_duckdb_session_...` bearer token lasts 15 minutes and is
scoped to that namespace and endpoint. The backend rechecks the original
grant, role, and credential Secret before every operation. Deleting the
`InstanceUser`, deleting its access grant, removing the role, rotating the
referenced credential, or deleting the endpoint therefore revokes access
without waiting for session expiry.

Sessions are an in-memory, bounded revocation-aware cache. A backend restart
invalidates all issued sessions, which is expected; clients repeat the
exchange. The runtime's provider, catalog, and storage credentials are never
returned.

After DuckLake attachment, the runtime removes every startup `SET VARIABLE`,
including the provider's catalog password and storage access key/secret.
Credential cleanup and secret/filesystem lockdown are complete before the
HTTP query listener accepts requests. Client SQL cannot call `getvariable`,
DuckDB secret/variable introspection, or direct remote file/table functions.

## Query and pagination

Submit a query with:

```http
POST /client/v1/endpoints/team/analytics-duckdb/queries
Authorization: Bearer oe_duckdb_session_...
Content-Type: application/json

{"id":"daily-report","sql":"SELECT * FROM events WHERE day = $1","parameters":["2026-12-07"],"pageSize":100}
```

The response contains the first typed page:

```json
{
  "queryId": "daily-report",
  "columns": ["day", "event_count"],
  "rows": [{"day": "2026-12-07", "event_count": 42}],
  "rowCount": 1,
  "totalRowCount": 1,
  "truncated": false,
  "offset": 0
}
```

When `nextCursor` is present, retrieve retained pages with:

```http
GET /client/v1/endpoints/team/analytics-duckdb/queries/daily-report?cursor=100&pageSize=100
Authorization: Bearer oe_duckdb_session_...
```

Pagination divides the already-bounded runtime result; it does not re-run SQL.
`truncated: true` means the endpoint's configured row cap was reached. Page
size is at most 1,000. The worker retains status/results for a bounded period,
and the backend rejects incomplete or oversized runtime responses.

Query IDs can be canceled:

```http
DELETE /client/v1/endpoints/team/analytics-duckdb/queries/daily-report
Authorization: Bearer oe_duckdb_session_...
```

The endpoint CRD continues to enforce request, row, byte, execution-time,
memory, spill, and concurrency bounds. Clients disconnected from a query POST
or explicitly canceled queries have their DuckDB session terminated and
recreated.

## Python example

Keep the key in the environment and use standard-library Python 3.10+:

```bash
export OPENEVEREST_DUCKDB_ACCESS_KEY='oe_duckdb_...'
python3 examples/client.py \
  --url https://everest.example.test/client/v1 \
  --namespace team \
  --endpoint analytics-duckdb \
  --query-id daily-report \
  "SELECT * FROM events"
```

The example follows cursors until all retained, bounded pages have been
printed. It deliberately uses a direct HTTPS URL and does not disable
certificate verification.

The client reads the URL's certificate normally and sends access keys only to
HTTPS URLs. Treat the access key as a long-lived secret; store it in a secret
manager rather than source control or shell history.

## Revocation and failure semantics

Authorization and revocation are denied as stable JSON errors. Runtime
streaming failures and responses larger than the backend bound return
`runtime_stream_failed` or `runtime_response_too_large`; clients must not
consume partial data. Invalid JSON, unknown fields, multiple JSON values, and
invalid pagination are rejected before query execution.

Read-only sessions cannot target a `ReadWrite` endpoint unless the access grant
includes `readWrite` or `admin`. External clients cannot submit arbitrary
statements; the internal import-job connector is the only path that enables a
single remote source statement. Neither endpoint role grants access to the
provider, catalog, or storage credential Secret.

## Remote access

Interactive client SQL is deliberately not a generic network client. The
runtime denies HTTP, object-store, PostgreSQL, variable, and secret
introspection functions regardless of whether the destination is a literal,
parameter, concatenation, or computed expression. Approved import jobs use a
separate internal connector capability, which must match a fixed
parameterized connector statement and validated source destination. This keeps
DuckLake's own attached catalog/storage reads separate from arbitrary client
network access.
