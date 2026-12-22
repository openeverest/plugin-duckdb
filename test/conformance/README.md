# DuckDB/DuckLake release conformance

This suite drives release behavior through OpenEverest, the DuckDB plugin, the
Kubernetes API, the DuckDB query endpoint, and real Python/job clients. It does
not depend on a cloud vendor and does not install an individual epic's
implementation.

## Prerequisites

- One Kubernetes cluster with OpenEverest, `provider-ducklake`, and the
  integrated `plugin-duckdb` candidate installed.
- A DuckDB/DuckLake catalog dependency, PostgreSQL import source, S3-compatible
  object store, and values that satisfy the provider's published schemas.
- A user token with instance create, backup, restore, and maintenance permissions.
- A local Python image available to the cluster and `kubectl` connectivity.
- No token or credential in the configuration or request fixtures.

The PostgreSQL Secret must be in the conformance namespace and contain key
`uri`. `fixtureManifest` must seed exactly three deterministic rows into
PostgreSQL and Parquet; the supplied Job does this without embedding
credentials. The token is read only from `DUCKDB_CONFORMANCE_TOKEN`. The rotated
storage credential is read only from the environment variable named by
`rotationValueEnv`.

## Configure and run

Copy `config.example.json` and replace the portable example values. Replace
the release-specific bodies in `fixtures/`, especially the PITR timestamp and
provider backup/restore kinds. The operation paths deliberately use public
OpenEverest APIs; do not put a cloud resource name in a fixture.

The plugin runtime upgrade/rollback journey requires explicit `upgradeImage` and
`rollbackImage` values. `previousRuntimeImage` is accepted as an explicit alias
when the release process names the rollback image by its source role, but the
two fields must agree if both are present. These values are image references,
not version declarations: the harness never parses a version from an image
name and never changes `spec.runtime.version`. Both images must contain the
plugin runtime and its pinned executable for the DuckDB version advertised by
the existing connection contract. Configure compatible runtime images; this
journey is not a way to change the provider/connection runtime-version
contract.

Port-forward OpenEverest and the plugin backend, set credentials, then run:

```sh
export DUCKDB_CONFORMANCE_TOKEN='...'
export DUCKDB_CONFORMANCE_ROTATED_CREDENTIAL='...'
make test-conformance \
  CONFORMANCE_CONFIG=test/conformance/config.example.json \
  CONFORMANCE_EVIDENCE=conformance-evidence.json
```

Validate fixtures without cluster access and gate completed evidence with:

```sh
make conformance-validate
make conformance-gate CONFORMANCE_EVIDENCE=conformance-evidence.json
```

Run one diagnostic journey without weakening release mode:

```sh
jq '.journeys=["query-cancellation"]' config.json > conformance-one.json
make test-conformance CONFORMANCE_CONFIG=conformance-one.json
```

A full release run is always `journeys` omitted or empty. A journey failure is
fatal; missing APIs or branches cannot be treated as skipped conformance.

## Journeys and expected evidence

Every successful check writes a timestamped record to the evidence file. The
file is mode `0600` and never records tokens or credential values.

| Journey | Behavior that must happen | Evidence that remains |
| --- | --- | --- |
| `create-and-grant` | OpenEverest accepts the DuckLake Instance, grants authorize the subject, endpoint becomes ready | HTTP 201/200 and ready replica count |
| `legacy-object-upgrade` | A minimal old endpoint shape remains serviceable after candidate reconciliation | current generation and fresh rollout |
| `external-python-client` | An ordinary Python process submits a query using the full service DNS address | answer hash plus runtime metric outcome |
| `postgres-wire-client` | A stock `psql` process authenticates to the optional PostgreSQL wire endpoint and executes DuckDB SQL | endpoint address, username, and bounded result |
| `scale-to-zero-activation` | An idle endpoint reaches zero workers, keeps its PostgreSQL address stable, and wakes on the first query | sleeping/ready state and worker transitions |
| `read-scaling` | Read-only endpoint reaches the requested replicas and serves a query while ready | ready replica count and successful query |
| `quota-rejection-retry` | One of two concurrent queries is rejected with 429; retry later succeeds | both HTTP results and retry answer |
| `imports-and-export` | Seeded PostgreSQL and Parquet jobs produce exact values; export preserves them | exact row count and aggregates |
| `query-cancellation` | Cancellation of an active query terminates it with conflict | DELETE and query HTTP statuses |
| `job-restart-idempotency` | Deleting an active runner retries the Job without duplicating committed data | interrupted Pod and row count one |
| `writer-crash-recovery` | Killing the only writer during a write leaves no partial commit and a fresh writer accepts work | old Pod UID, request outcome, and atomic row counts |
| `credential-rotation` | Secret rotation rolls workers and a new query succeeds | old/new observed Secret resource versions |
| `endpoint-upgrade-controller-restart` | Runtime image rollout and controller Pod restart preserve service | controller Pod count and candidate image |
| `plugin-runtime-upgrade-rollback` | A configured previous plugin runtime upgrades to the candidate, then rolls back; the same seeded lake remains readable throughout | exact runtime rollouts and matching lake row aggregates after upgrade and rollback |
| `backup-pitr-restore` | Backup completes, primary gets a sentinel, and a separate restored target lacks it | terminal state and restored-target aggregates |
| `inventory-freshness` | Mutated state appears through inventory and a named provider metric remains published | instance presence and metric value |
| `maintenance-safety` | Dry-run is immutable and a destructive request stays report-only while the recovery contract is unsupported | resource version, effective mode, state, and preserved UID |

## Failure triage

The harness exits non-zero at the first failed journey. Inspect the JSON
`error`, endpoint/job status, the controller events, and the active runner Pod.
Rerun only after correcting the integrated candidate; do not relax expected
statuses. For a timeout, increase `-timeout`, not the expected behavior:

```sh
go run ./test/conformance -config ... -timeout 30m
```

All generated evidence is local release material. Do not attach a file that has
been manually edited or that contains a real request/response body.
