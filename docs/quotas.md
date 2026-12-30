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
identity, and group value wins. Identity and group names are hashed into
reservation Lease names and are not Prometheus labels, event annotations,
logs, or status values.

Requests that reach the backend through the OpenEverest plugin proxy carry a
delegated token whose groups are sealed: OpenEverest doesn't let a plugin read
the user's groups. For those requests the group scope doesn't apply, and an
access grant matches the user, not the user's groups. Grant access to users
for requests made from the OpenEverest UI. Group quotas and grants apply to
client API requests, whose Bearer tokens carry the groups.

OpenEverest chart defaults add bounded namespace and DuckLake Instance scopes:
32 and 16 active queries, respectively. The chart also exposes duration,
row, and byte ceilings for namespace, Instance, identity, and group scopes.
Edit `quotas.*` in values and validate them with the included values schema.
Admission is implemented with atomic Kubernetes `Lease` reservation slots in
the backend release namespace. Two backend pods and rolling replacements use
the same slots, so there is no independent process-local counter or rollover
window. Each reservation expires after the effective query timeout plus a
30-second fail-closed grace period. A backend crash therefore leaves a brief
stale reservation; retrying clients receive `429 Retry-After: 1` until expiry.
Successful and canceled requests delete their reservations immediately.

## Job limits

`spec.quotas.maxConcurrentJobs` defaults to 2. One-shot runs reserve a shared
Lease atomically before their Kubernetes Job is created. Scheduled Job
templates are initially suspended; when a Kubernetes Job is actually created,
the controller atomically reserves a slot and only then unsuspends that run.
Concurrent reconciles and separate schedules cannot bypass the limit. The
endpoint runtime also rejects excess active job requests with a retryable
`429`; the job runner honors `Retry-After` until its existing timeout.
Scheduled jobs retain `ForbidConcurrent` within each schedule.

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

Query status and cancellation are bound to a durable, redacted owner claim
stored in a fixed-size pool of Kubernetes Lease slots. The pool is hard-bounded
at 4,096 claims with bounded probing; exhaustion fails closed with retryable
`429`. Claims survive backend restart and expire after ten minutes. A caller
with an expired or unknown ownership claim cannot observe or cancel that query;
`admin` grants may operate on unknown query IDs for recovery. Jobs created
through OpenEverest carry only a redacted actor annotation; raw identity
remains in the entitlement grant, where authorization already resolves.

## Composability

The plugin admits a request only after Kubernetes RBAC and the existing
OpenEverest endpoint grant have authorized it. Kubernetes object quotas may
still prevent workload creation, and pod eviction may occur if container
resources are undersized. The quota/accounting interfaces use fixed scope keys,
so future cluster-wide or externally durable accounting can replace the
Lease reservation manager with another shared implementation without copying
usage data into labels or CR status.
