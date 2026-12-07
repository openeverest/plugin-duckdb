# DuckDB jobs

`DuckDBJob` is the declarative control plane for one-shot and scheduled work on
a `ReadWrite` endpoint. The controller creates a Kubernetes Job or CronJob;
it never embeds endpoint credentials in the custom resource or job status.

## Import data in the Explorer

The DuckDB Explorer's **Import data** drawer creates connector jobs without
asking users to write a `DuckDBJob` manifest. PostgreSQL sources reference a
connection Secret; Parquet sources can use a public URI or a Secret-backed URI.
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

## Idempotency and retries

The runtime writes job checkpoints in the same transactional target as the SQL:

- DuckLake: `lake.__plugin_duckdb_job_checkpoints`;
- generic durable targets: `main.__plugin_duckdb_job_checkpoints`.

It inserts the idempotency key, executes the prepared statement, marks the
checkpoint complete, and commits in one DuckDB transaction. A retry after a
crash sees the committed key and returns success without rerunning the SQL. A
failure rolls back the checkpoint and data change together. Generic in-memory
targets are therefore not durable across endpoint replacement.

Raw jobs support one statement DuckDB can `PREPARE`, including `INSERT`,
`COPY`, and other data-modifying queries where supported. Connector jobs use a
separate internal statement mode so their fixed `CREATE TABLE ... AS` or
`INSERT ... SELECT` template can bind source parameters safely. Arbitrary DDL
and multi-statement scripts remain outside the raw job API; use target
initialization or a connector for supported table creation.

## Status

`DuckDBJob.status` summarizes Kubernetes run objects without storing query text
or secrets:

- phase and active/last run;
- run, success, and failure counts;
- last start/completion time;
- controller condition and failure reason.
- endpoint quota delay reason when the concurrency bound is full.

The Kubernetes Job/CronJob objects retain detailed operational state and are
garbage-collected by their owner references with the `DuckDBJob`.

## Source credentials

PostgreSQL credentials and secret Parquet/S3 source URIs are referenced through
Secrets. The controller projects only the selected key into the job runner as a
read-only Secret volume. It never copies source values into `spec`, status, Pod
environment variables, or logs.
