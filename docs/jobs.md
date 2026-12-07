# DuckDB jobs

`DuckDBJob` is the declarative control plane for one-shot and scheduled work on
a `ReadWrite` endpoint. The controller creates a Kubernetes Job or CronJob;
it never embeds endpoint credentials in the custom resource or job status.

## Example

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

## Idempotency and retries

The runtime writes job checkpoints in the same transactional target as the SQL:

- DuckLake: `lake.__plugin_duckdb_job_checkpoints`;
- generic durable targets: `main.__plugin_duckdb_job_checkpoints`.

It inserts the idempotency key, executes the prepared statement, marks the
checkpoint complete, and commits in one DuckDB transaction. A retry after a
crash sees the committed key and returns success without rerunning the SQL. A
failure rolls back the checkpoint and data change together. Generic in-memory
targets are therefore not durable across endpoint replacement.

The first release supports statements DuckDB can `PREPARE`, including
`INSERT`, `COPY` and other data-modifying queries where supported. DDL and
multi-statement scripts are outside this API; use target initialization or the
later table-management feature for those.

## Status

`DuckDBJob.status` summarizes Kubernetes run objects without storing query text
or secrets:

- phase and active/last run;
- run, success, and failure counts;
- last start/completion time;
- controller condition and failure reason.

The Kubernetes Job/CronJob objects retain detailed operational state and are
garbage-collected by their owner references with the `DuckDBJob`.

## Source credentials

This core job resource embeds SQL/parameters only. Connector support for
PostgreSQL, S3, and other external systems must reference credentials through
Secrets and generate appropriate read-only mounted configuration. The job
controller must never copy source credentials into `spec`, `status`, or logs.
