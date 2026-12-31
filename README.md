# DuckDB plugin

Release/user-journey validation is documented in
[`test/conformance/README.md`](test/conformance/README.md). It includes the
portable cross-component runner, expected evidence, and failure gates. See the
[compatibility matrix](docs/conformance-compatibility.md) and
[release checklist](docs/conformance-release-checklist.md) before signing a
DuckDB/DuckLake release.

A Kubernetes-native DuckDB compute plugin for managed query endpoints. The
portable controller and query runtime do not require OpenEverest or DuckLake.
OpenEverest management and DuckLake target discovery are optional adapters.

## OpenEverest compatibility

| plugin-duckdb | OpenEverest contract | UI contract | DuckDB |
| --- | --- | --- | --- |
| `0.1.x` | `2.0.0-alpha.1.next` | `18.x` | `1.5.6` |
| `0.2.x` | `2.0.0-rc.1` | `18.x` | `1.5.6` |
| `0.3.x` | `2.0.0` | `18.x` | `1.5.6` |

The chart carries the contract version as `openeverest.io/contract-version` in
`Chart.yaml` and on the `Plugin`. To move to a new OpenEverest release, update it
together with `OPENEVEREST_VERSION` in `dev/.env.example` and `dev/Tiltfile`.

## External clients

The optional OpenEverest backend exposes a TLS-ingress-wired, versioned
`/client/v1` API. It exchanges existing DuckLake `InstanceUser` access keys for
endpoint-scoped 15-minute sessions, revalidates grants for every operation,
supports bounded paged results and cancellation, and never discloses provider,
catalog, or object-storage credentials. See
[the client API guide](docs/client-api.md) and
[`examples/client.py`](examples/client.py).

The `/client/v1` transport is HTTP/JSON. Endpoints can also opt into a
cluster-internal PostgreSQL v3 wire listener for compatible clients and BI
tools. Its stable address and username are published in endpoint status; the
password is the endpoint-owned token in `status.querySecretRef`. A referenced
Kubernetes TLS Secret enables PostgreSQL TLS negotiation. This compatibility
surface executes DuckDB SQL rather than claiming the PostgreSQL SQL dialect.

## Project boundary

The plugin owns DuckDB endpoint compute only:

- endpoint reconciliation and query gateway lifecycle;
- DuckDB runtime, limits, sessions, and query admission;
- a versioned connection adapter contract;
- optional OpenEverest UI and backend integration.

It does not own target databases, DuckLake catalogs, object storage, backups,
retention, or cleanup of data referenced by an endpoint.

## Installation modes

| Mode | Required components | Target use |
| --- | --- | --- |
| Standalone | CRD, controller, endpoint workload | Generic DuckDB or referenced connection Secret |
| OpenEverest | Standalone components plus optional plugin backend/frontend | Managed UI and OpenEverest target discovery |

The Kubernetes API is the source of truth in both modes. The UI is optional
convenience and never stores authoritative endpoint desired state.

The Helm chart keeps `DuckDBEndpoint` and `DuckDBJob` CRDs current on both
install and upgrade through a pre-install/pre-upgrade hook. Set
`crdUpgrade.enabled=false` only when another system owns and applies those
CRDs.

## Phase 1B status

The controller resolves and validates connection Secrets, then reconciles one
endpoint-owned `Deployment` and `Service`. The runtime embeds the pinned DuckDB
1.5.6 executable and exposes a bearer-authenticated query API backed by one
long-lived DuckDB process per replica. Queries use prepared statements,
server-enforced timeouts, row limits, read-only transactions, and concurrency
admission.

Read-only endpoints can optionally use a CPU HPA with explicit 1+ minimum and
maximum bounds. The controller retains capacity when metrics or the HPA API
are unavailable, drains rolling replacements without admitting new work, and
never applies autoscaling to the Lease-protected ReadWrite replica.

Read-only endpoints can instead opt into scale-to-zero through an
activation-capable gateway and KEDA. The stable HTTP/PostgreSQL endpoint remains
available while DuckDB workers sleep at zero; the first query is held while KEDA
wakes a worker. See [activation](docs/activation.md).

See [the architecture](docs/architecture.md) and the
[connection contract](docs/connection-contract.md). See
[the runtime policy](docs/runtime.md) for image, version, and extension rules.
See [quotas and usage accounting](docs/quotas.md) for hard admission controls,
redacted accounting, and defaults.

## Development

```bash
make generate
make test
make lint
make build
make helm-template
```

## Example

```yaml
apiVersion: duckdb.openeverest.io/v1alpha1
kind: DuckDBEndpoint
metadata:
  name: analytics
spec:
  target:
    adapter: generic
    connectionSecretRef:
      name: analytics-connection
  accessMode: ReadOnly
  replicas: 1
```

CPU autoscaling requires a positive runtime CPU request:

```yaml
spec:
  accessMode: ReadOnly
  autoscaling:
    minReplicas: 2
    maxReplicas: 12
  podTemplate:
    resources:
      requests:
        cpu: 250m
```

The referenced Secret is described in
[docs/connection-contract.md](docs/connection-contract.md). The `ducklake`
adapter consumes the provider's published OpenEverest connection Secret and
rolls endpoint workers when its scoped credentials or contract revision change.
See [OpenEverest adapter](docs/openeverest.md) for endpoint discovery,
authorization, and query proxy behavior.

The OpenEverest UI includes a DuckDB Explorer route and a tab on DuckLake
Instances. It can create a read-only endpoint, run/cancel SQL, browse schemas,
tables, columns, and preview bounded rows. Returned rows can be searched,
profiled, charted, and downloaded as CSV or JSON. Truncated and large bounded
results are labeled as samples. CSV data cells use JSON scalar encoding so
strings, numbers, booleans, objects, empty strings, and `null` remain
distinguishable; JSON downloads retain the original decoded values.

Query history is disabled by default. When explicitly enabled, redacted
worksheets are held only in React state for the current browser session; there
is no storage, credential, result, or server-side history persistence. History
entries are review aids rather than authoritative audit records. The DuckLake
metadata explorer is available only to read-capable DuckLake endpoints and
submits fixed, reviewed snapshot/table queries when the user selects a view.
Profiling and visualization operate over rows already returned and never issue
hidden aggregate queries. Query and table-management writes remain disabled.

`DuckDBJob` resources provide one-shot and scheduled SQL, bounded CSV/JSON and
PostgreSQL/Parquet imports, exact-object Parquet/CSV exports, and incremental
PostgreSQL append or primary-key merge movement on a write-capable endpoint. Runs use
Secret-mounted credentials and transactional idempotency checkpoints so a
retried import does not repeat committed work. See [job examples and limits](docs/jobs.md).

The endpoint query token is stored in the endpoint-owned Secret
`<endpoint>-duckdb-auth` under key `token`. Retrieve it only through a
namespace-scoped client that is authorized to read Secrets; the token is never
copied into the endpoint spec or status.
