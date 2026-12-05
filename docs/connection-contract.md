# Connection contract

Phase 0 defines a small common envelope. Target-specific adapters can consume
additional Secret keys, but the core does not need to interpret them.

## Common `v1` Secret keys

| Key | Required | Description |
| --- | --- | --- |
| `contractVersion` | yes | Contract version. Currently `v1`. |
| `targetType` | yes | Stable target identity, for example `duckdb` or `ducklake`. |
| `duckdbVersion` | yes | DuckDB runtime version required by the target. |
| `capabilities` | yes | Comma-separated subset of `read` and `write`. |
| `revision` | no | Opaque target/credential revision used for rollout observation. |
| `startupSQL` | no | Non-secret startup statements; may reference mounted files. |

All other keys belong to the selected adapter. They may be sensitive. The
controller validates the common envelope without copying, logging, or returning
these values.

The generic adapter interprets `startupSQL` as validated, non-secret runtime
configuration and returns a mount reference for the referenced Secret. The
startup SQL is limited to 64 KiB and is passed to the endpoint pod as
configuration. Provider credentials remain only in the read-only Secret volume
mounted at `/var/run/plugin-duckdb/connection`; they are never copied into the
endpoint spec, status, logs, or events.

Startup SQL can consume mounted values with DuckDB's file functions. For
example, a trusted adapter may read
`/var/run/plugin-duckdb/connection/catalogPassword` without embedding its
contents into the SQL string. Credential-shaped Secret keys must not appear
as SQL literals. Validation ignores identifiers, comments, and mounted-file
paths so short credential values do not conflict with extension names or
provider-owned initialization keywords.

## Example

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: analytics-connection
  namespace: data
type: Opaque
stringData:
  contractVersion: v1
  targetType: duckdb
  duckdbVersion: "1.5.6"
  capabilities: read
  revision: initial
  startupSQL: ""
```

## Resolution rules

1. The Secret must be in the endpoint namespace.
2. Unknown or missing common keys fail closed.
3. `ReadOnly` endpoints require the `read` capability.
4. `ReadWrite` endpoints require both `read` and `write`.
5. A `DuckDBEndpoint.spec.runtime.version` value, when present, must equal the
   advertised `duckdbVersion`.
6. A future adapter may add an adapter-specific version check but cannot weaken
   the common envelope.
7. Rotation is represented by a changed `revision` or Secret resource version.
   Runtime rollout behavior is defined in Phase 4.

## DuckLake compatibility

The DuckLake adapter will map the provider's published `Instance` connection
Secret into this envelope. Provider-specific keys such as catalog and storage
credentials are adapter data and are not modeled in the endpoint API.

The existing DuckLake prototype may publish its type through OpenEverest's
connection-details envelope rather than every internal Secret. Phase 2 must
therefore resolve the consumer-facing Secret, not infer CNPG or BackupStorage
resources.

## Evolution

- Additive keys are compatible within a major contract version.
- Renames, removals, or semantic changes require a new major contract version.
- The endpoint CRD API version and connection contract version evolve
  independently.
