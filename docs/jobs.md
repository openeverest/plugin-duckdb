# DuckDB jobs

`DuckDBJob` is the declarative control plane for one-shot and scheduled work on
a `ReadWrite` endpoint. The controller creates a Kubernetes Job or CronJob;
it never embeds endpoint credentials in the custom resource or job status.

## Import data in the Explorer

The DuckDB Explorer's **Import data** drawer creates connector jobs without
asking users to write a `DuckDBJob` manifest. For PostgreSQL, pick a ready
PostgreSQL Instance in the lakehouse namespace and then a table, or name a
connection Secret for any other database. File sources can use a public URI or a
Secret-backed URI.
The UI creates or reuses a `ReadWrite` endpoint, waits for it to become ready,
and then submits the import.

Job progress remains visible in the drawer while the Explorer polls status. When
a one-shot import succeeds, the Explorer opens the destination as a bounded
preview and profiles the returned sample in the browser. The Column Explorer
shows completeness, distinct counts, ranges, and numeric histograms or frequent
values. Results can be searched and sorted locally; selecting a frequent value
filters the sample and generates a quoted table query in the SQL editor. None of
these browser interactions runs a hidden or additional query. The connector
shape and source credentials remain out of the job summary returned to the UI.

## Upload a file

**Upload file** in the Explorer creates a new lakehouse table from a CSV, JSON,
or Parquet file of up to 100 MiB. The file goes to a write endpoint, is loaded,
and is deleted. Uploads need `readWrite` access and do not create a job; use a
connector job for larger files or repeated loads.

## PostgreSQL connector example

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: source-postgres
  namespace: analytics
stringData:
  uri: postgresql://reader:password@postgres.example/app
---
apiVersion: duckdb.openeverest.io/v1alpha1
kind: DuckDBJob
metadata:
  name: import-events
  namespace: analytics
spec:
  endpointRef:
    name: analytics-writer
  connector:
    type: Postgres
    secretRef:
      name: source-postgres
    postgres:
      connectionKey: uri
      schema: public
      table: events
    destination:
      schema: lake
      table: events
      mode: Create
  idempotencyKey: events-full-import
```

The runner mounts only `connectionKey`, converts the source into a
`postgres_scan` query, and uses `Create` for table creation or `Append` for
`INSERT INTO ... SELECT`. The connection value never enters the
`DuckDBJob`, generated Job, Pod environment, status, or logs.

## Parquet and S3 connector example

```yaml
apiVersion: duckdb.openeverest.io/v1alpha1
kind: DuckDBJob
metadata:
  name: import-events
  namespace: analytics
spec:
  endpointRef:
    name: analytics-writer
  connector:
    type: Parquet
    secretRef:
      name: event-source-url
    parquet:
      uriKey: uri
    destination:
      schema: lake
      table: events
      mode: Append
```

For a public or non-sensitive source, set `connector.parquet.uri` instead of
`secretRef`. S3 or HTTP URIs may be mounted from a Secret, for example as a
pre-signed URL, and are passed as bound query parameters rather than SQL text.
The endpoint runtime remains responsible for any persistent S3 configuration.

## Bounded CSV and JSON

`CSV` and `JSON` accept the same public-URI/Secret-backed split as `Parquet`.
Every run is bounded by `maxRows` (default 100,000; maximum 1,000,000):

```yaml
spec:
  connector:
    type: CSV
    csv:
      uri: https://data.example/region/events.csv
      allowedHosts:
        - data.example
      delimiter: ","
      header: true
      maxRows: 50000
    destination:
      schema: lake
      table: events_csv
      mode: Create
```

For newline-delimited JSON, use `type: JSON` and
`json.jsonFormat: newline_delimited`; `array` and `auto` are also supported.
Only HTTP(S) and approved object schemes are accepted. HTTP(S) requires an
explicit `allowedHosts` list. The runtime resolves every host and redirect,
rejects loopback/private/link-local/multicast/metadata addresses, pins each
connection to a validated IP address, and limits downloads to `maxBytes`
(16 MiB by default, 64 MiB maximum). Local files, URI
credentials, fragments, and `.`/`..` path components are rejected. Wildcard
inputs are supported for imports only.

## Exact object export

Export identifies the source table in `destination` and writes at most
`export.maxRows` rows to one exact object:

```yaml
spec:
  connector:
    type: Export
    export:
      uri: s3://analytics-exports/daily/events.parquet
      format: Parquet
      maxRows: 100000
    destination:
      schema: lake
      table: events
      mode: Create
```

For a sensitive destination, replace `export.uri` with `secretRef` and
`export.uriKey`; the value must still be an `s3://` object URI. Directory paths,
wildcards, non-S3 schemes, local paths, and traversal components are rejected.
DuckDB writes an operation-stable immutable staging object, then the runtime
publishes it with S3 conditional copy (`If-None-Match: *`). A matching
operation marker makes a restarted operation a no-op; an existing unrelated
object fails. Staging is deleted on success and every failure path. The
configured S3 endpoint, bucket credentials, and path style come from the target
connection Secret. These external copy phases are not one transaction:
checkpoint completion occurs only after conditional publication. If crash
timing leaves a final object but no checkpoint, a retry verifies its operation
marker before completing idempotently. The `destination.mode` field is retained
for the shared connector API but does not alter an export.

Runner pods receive an egress `NetworkPolicy`: DNS plus the selected DuckDB
endpoint are allowed, while direct source and destination egress is denied.
HTTP retrieval and S3 publication therefore occur inside the runtime behind
the resolver/allowlist and object-store controls above.

## Incremental PostgreSQL import

Incremental PostgreSQL movement is explicit and watermark-based. Use `Append`
for immutable event streams:

```yaml
spec:
  connector:
    type: Postgres
    secretRef:
      name: source-postgres
    postgres:
      schema: public
      table: events
      incremental:
        watermarkColumn: updated_at
        tieBreakerColumn: id
        tieBreakerType: BigInt
        checkpointKey: analytics-public-events-updated-at
        watermarkType: Timestamp
        initialValue: "1970-01-01T00:00:00Z"
        initialTieBreakerValue: "0"
        maxRows: 100000
    destination:
      schema: lake
      table: events
      mode: Append
```

`watermarkType` is `BigInt`, `Timestamp`, or `String`. Both lower bounds are
exclusive as a tuple. The source is ordered by `(watermark, tie-breaker)` and
limited each run. The tie-breaker must be unique and deterministic for equal
watermarks, so a tie at the batch boundary advances safely without skipping or
duplicating rows. The checkpoint is derived from the exact temporary source
batch, never from the destination table's global state. `Create` is rejected.

For mutable operational tables, use `Merge` and declare one or more primary-key
columns:

```yaml
spec:
  connector:
    type: Postgres
    secretRef:
      name: source-postgres
    postgres:
      schema: public
      table: accounts
      incremental:
        watermarkColumn: updated_at
        tieBreakerColumn: id
        tieBreakerType: BigInt
        checkpointKey: analytics-public-accounts
        watermarkType: Timestamp
        initialValue: "1970-01-01T00:00:00Z"
        initialTieBreakerValue: "0"
        mergeColumns: [id]
        maxRows: 100000
    destination:
      schema: lake
      table: accounts
      mode: Merge
```

Merge creates an empty destination table from the source schema when it is
missing. Each bounded batch atomically removes rows matching
`mergeColumns` and inserts the latest source rows, then advances the
watermark checkpoint. Thus inserts and in-place updates are mirrored without
duplicates. The declared key must be unique in PostgreSQL; one through sixteen
columns are accepted. This is still not CDC: hard deletes and rows whose
watermark moves backward are not discovered.

Each successful incremental run stores a pipeline checkpoint separately from
the per-run idempotency checkpoint. Data insertion, the watermark update, row
progress, and idempotency completion are multiple internal phases inside the
same DuckDB transaction. A failed or canceled run rolls them all back; a
restarted operation observes the committed idempotency key and does not insert
its rows again. This is not CDC: deletes, in-place historical corrections, and
arbitrary PostgreSQL replication are unsupported.

## Raw SQL example

```yaml
apiVersion: duckdb.openeverest.io/v1alpha1
kind: DuckDBJob
metadata:
  name: load-events
  namespace: analytics
spec:
  endpointRef:
    name: analytics-writer
  sql: |
    INSERT INTO lake.events
    SELECT * FROM read_parquet($1)
  parameters:
    - s3://backups/import/events-2026-12-07.parquet
  idempotencyKey: events-2026-12-07
  retries: 2
  timeout: 30m
```

The endpoint connection Secret must advertise `write`, the endpoint must be
ready, and its access mode must be `ReadWrite`. Job pods receive only the
endpoint-owned query token as a read-only mounted Secret and call the existing
bounded query API.

## Scheduled jobs

Set `spec.schedule` to a standard five-field cron expression. Scheduled runs use
`ForbidConcurrent` and inherit the normal retry, timeout, resource, and
idempotency settings. The Kubernetes Job name is appended to the idempotency
key so each scheduled run is independent.
The endpoint's `spec.quotas.maxConcurrentJobs` bounds active jobs across
one-shot and scheduled objects. Excess runs are delayed by the controller and,
as a second hard admission boundary, the query gateway returns a retryable
quota error that the runner waits on.

In the Explorer, **Schedule** turns the SQL in the editor into a scheduled job.
**Run now** starts one run outside the schedule; with `kubectl`, set the
`duckdb.openeverest.io/run-requested` annotation to a new value.

## Idempotency and retries

The runtime writes job checkpoints in the same transactional target as the SQL:

- DuckLake: `lake.__plugin_duckdb_job_checkpoints`;
- generic durable targets: `main.__plugin_duckdb_job_checkpoints`.

It inserts the idempotency key, executes the statement, marks the
checkpoint complete, and commits in one DuckDB transaction. A retry after a
crash sees the committed key and returns success without rerunning the SQL. A
failure rolls back the checkpoint and data change together. Generic in-memory
targets are therefore not durable across endpoint replacement.

Raw jobs run exactly one statement, such as `INSERT`, `DELETE`, `MERGE`, `COPY`
or `CREATE OR REPLACE TABLE ... AS SELECT`. Multi-statement scripts are not
accepted. Connector jobs build their own statement and bind source parameters.

On DuckLake endpoints the lake is the default database, so `orders` and
`lake.main.orders` name the same table. A job can write only to the lake.

Retries cover retryable HTTP submission failures with bounded backoff; a
Kubernetes Job retries the whole operation according to `spec.retries`.
Cancellation closes the query context and stops the DuckDB process, forcing a
transaction rollback. Runtime query status carries row progress and whether
byte progress is available; the current engine does not expose exact remote
object byte counts, so byte metadata is marked unavailable rather than
guessed.

## Status

`DuckDBJob.status` summarizes Kubernetes run objects without storing query text
or secrets:

- phase and active/last run;
- run, success, and failure counts;
- last start/completion time;
- controller condition and failure reason. For a failed raw SQL job this is the
  database error, with literals and credentials redacted.
- endpoint quota delay reason when the concurrency bound is full.

The Kubernetes Job/CronJob objects retain detailed operational state and are
garbage-collected by their owner references with the `DuckDBJob`.

## Source credentials

PostgreSQL credentials and secret Parquet/S3 source URIs are referenced through
Secrets. The controller projects only the selected key into the job runner as a
read-only Secret volume. It never copies source values into `spec`, status, Pod
environment variables, or logs.

The connector extension bundle is taken from the existing pinned DuckDB runtime
image. Neither `pg_duckdb` nor CDC is installed or enabled.
