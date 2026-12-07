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
`uri`. The token is read only from `DUCKDB_CONFORMANCE_TOKEN`. The rotated
storage credential is read only from the environment variable named by
`rotationValueEnv`.

## Configure and run

Copy `config.example.json` and replace the portable example values. Replace
the release-specific bodies in `fixtures/`, especially the PITR timestamp and
provider backup/restore kinds. The operation paths deliberately use public
OpenEverest APIs; do not put a cloud resource name in a fixture.

Port-forward OpenEverest and the plugin backend, set credentials, then run:

```sh
export DUCKDB_CONFORMANCE_TOKEN='...'
export DUCKDB_CONFORMANCE_ROTATED_CREDENTIAL='...'
make test-conformance \
  CONFORMANCE_CONFIG=test/conformance/config.example.json \
  CONFORMANCE_EVIDENCE=conformance-evidence.json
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
| `external-python-client` | An ordinary Python process, with no DuckDB SDK, submits a query and reads a row | Python stdout with query ID and answer |
| `read-scaling` | Read-only endpoint reaches the requested replicas and serves a query while ready | ready replica count and successful query |
| `quota-rejection-retry` | One of two concurrent queries is rejected with 429; retry later succeeds | both HTTP results and retry answer |
| `imports-and-export` | PostgreSQL and Parquet jobs produce tables; Parquet export can be read | row results from all three behaviors |
| `query-cancellation` | Cancellation of an active query terminates it with conflict | DELETE and query HTTP statuses |
| `job-restart-idempotency` | Deleting an active runner retries the Job without duplicating committed data | interrupted Pod and row count one |
| `credential-rotation` | Secret rotation rolls workers and a new query succeeds | old/new observed Secret resource versions |
| `endpoint-upgrade-controller-restart` | Runtime image rollout and controller Pod restart preserve service | controller Pod count and candidate image |
| `backup-pitr-restore` | Provider backup and PITR restore reach terminal state and restored data matches | API terminal state and verification rows |
| `inventory-freshness` | Mutated instance state and current status appear through inventory | current instance and optional metric probe |
| `maintenance-safety` | Dry-run leaves resource version unchanged; rejected destructive action leaves UID intact | dry-run and destructive operation results |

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
