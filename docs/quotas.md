# Quotas and usage accounting

plugin-duckdb applies quotas in the query and job gateways. Kubernetes
`ResourceQuota`, pod resources, and LimitRanges remain complementary: none can
replace request-time admission or attributable accounting.

## Query limits

`DuckDBEndpoint.spec.query` is the endpoint ceiling. Its defaults are:

| Limit | Default |
| --- | ---: |
| wall-clock duration | 30 seconds |
| concurrent queries per replica | 4 |
| result rows | 1,000 |
| encoded result bytes | 4 MiB |
| DuckDB process memory | 512 MiB |
| spill storage per replica | 4 GiB |

Duration, rows, bytes, memory, and spill are hard limits. DuckDB memory and
spill settings are applied to the process; spill is also constrained by the
runtime `emptyDir`. Pod memory and CPU requests/limits should still be set with
`spec.podTemplate.resources`.

`spec.quotas.identity` and `spec.quotas.group` can lower endpoint limits for
each authenticated subject and each of that subject's groups. Their default
concurrency is 2 and 8 respectively. The lowest applicable endpoint, chart,
identity, and group value wins. Identity and group names are used only as
in-process quota keys and are not Prometheus labels, event annotations, logs,
or status values.

OpenEverest chart defaults add bounded namespace and DuckLake Instance scopes:
32 and 16 active queries, respectively. The chart also exposes duration,
row, and byte ceilings for namespace, Instance, identity, and group scopes.
Edit `quotas.*` in values and validate them with the included values schema.
The backend is intentionally single-replica while these admission counters are
process-local; use an external accounting service for a shared multi-process
counter when required.

## Job limits

`spec.quotas.maxConcurrentJobs` defaults to 2 and applies to active Kubernetes
Jobs plus running query-gateway job requests. The controller delays a new
endpoint job when the Kubernetes run count is full and the runtime rejects
excess job submissions with a retryable `429`. The job runner honors
`Retry-After` until its existing job timeout. Scheduled jobs retain
`ForbidConcurrent`.

## Errors and retry

Quota rejection is a retryable `429` with `Retry-After: 1` and one of:

- `quota_exceeded` — endpoint, namespace, Instance, identity, or group;
- `job_quota_exceeded` — job concurrency.

Clients should use bounded exponential retry. A query timeout remains `504`;
an oversized encoded result remains `422`.

## Accounting and redaction

Gateway and runtime metrics account for active work, outcomes, durations, rows,
and encoded bytes. Metrics labels are bounded to fixed scope and outcome names:
endpoint, namespace, Instance, identity, group, and Kubernetes object names are
never labels. Endpoint status reports the effective endpoint quota policy only.

Lifecycle events identify the endpoint or job and contain a truncated SHA-256
actor identifier, operation outcome, duration, rows, and stable quota code.
Events and metrics never include SQL, parameters, results, source URIs,
connection strings, or Secret values. Query fingerprinting is one-way, and it
does not replace authorization.

Query status and cancellation are bound to the authenticated owner in the
backend. `admin` grants may operate on unknown query IDs, which supports
recovery after a backend restart. Jobs created through OpenEverest carry only a
redacted actor annotation; raw identity remains in the entitlement grant,
where authorization already resolves.

## Composability

The plugin admits a request only after Kubernetes RBAC and the existing
OpenEverest endpoint grant have authorized it. Kubernetes object quotas may
still prevent workload creation, and pod eviction may occur if container
resources are undersized. The quota/accounting interfaces use fixed scope keys,
so future cluster-wide or externally durable accounting can replace the
in-process counter without copying usage data into labels or CR status.
