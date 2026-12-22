# Release conformance compatibility

This matrix is the release contract for the six DuckDB/DuckLake epic lanes. A
`required` cell is a gate, not an optional test.

| Journey | Client/API lane | Quota lane | Scaling lane | Data movement lane | UI/analyst lane | DuckLake operations lane | Minimum contract |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Create and grant | required | — | — | — | required | required | OpenEverest create + plugin entitlement + ready endpoint |
| Legacy endpoint upgrade | required | — | required | — | — | — | Minimal old object reconciles with current generation and fresh Pods |
| Python client query | required | — | required | — | — | required | stock client, bearer query, real result |
| PostgreSQL wire client | required | — | — | — | — | required | `psql` authenticates, negotiates SSL mode, and executes DuckDB SQL |
| Scale-to-zero activation | required | — | required | — | — | required | zero-worker sleep, buffered first query, wake, and idle return to zero |
| Read-only scale | required | — | required | — | — | — | requested replicas ready and queryable |
| Quota/retry | required | required | — | — | — | — | deterministic 429 then successful retry |
| Import/export | — | — | — | required | required | required | PostgreSQL + Parquet + independent export read |
| Query cancel | required | required | — | — | required | — | cancellation reaches terminal canceled state |
| Job restart | — | — | — | required | — | required | retry preserves exactly-once durable effect |
| Writer crash | required | — | required | — | — | required | kill-in-flight leaves an atomic result and a fresh writer |
| Credential rotation | required | — | required | — | — | required | observed Secret revision changes and query survives |
| Upgrade/restart | required | — | required | — | — | — | endpoint rollout + controller restart, service survives |
| Plugin runtime upgrade/rollback | required | — | required | — | — | required | explicit previous image → candidate → previous; existing lake reads identically |
| Backup/PITR | required | — | — | — | — | required | terminal backup/restore + data verification |
| Inventory | required | — | — | — | required | required | mutation visible before freshness deadline and provider metric published |
| Maintenance | — | — | — | — | required | required | dry-run immutable; unsafe destructive request stays report-only |

## Integration rule

The conformance branch must not guess which epic branch exists. Integrate only
published or local branch tips, resolve conflicts at the earliest lane, and
rebase this suite last. Additive API changes are allowed if the suite's public
behavior remains true. Renaming a route, resource, role, or expected state is a
compatibility change and requires updating this matrix and the release
fixtures in the same stack.

Supported API pairs:

| Component | Minimum candidate shape |
| --- | --- |
| OpenEverest | `/v1/clusters/...` instance, backup, restore, and dry-run APIs |
| Provider | DuckLake connection envelope `v1`, backup class, recovery contract |
| Plugin CRD | `DuckDBEndpoint` with `ReadOnly`/`ReadWrite`, replicas, query limits |
| Plugin jobs | connector jobs, parameterized raw SQL, durable idempotency |
| Query protocol | bearer POST query and GET/DELETE query-state routes |

The test configuration is the compatibility adapter. Product code is never
detected by a string/branch constant.

Endpoint readiness is accepted only when replicas, `observedGeneration`, and
the `Ready=True` condition match the current object generation. Rollouts must
also replace every affected Pod UID.

Plugin runtime upgrade/rollback images are explicit release inputs. The harness patches
only `spec.runtime.image`; it neither infers a DuckDB version from an image
reference nor changes `spec.runtime.version` or the connection Secret
contract. The previous and candidate images therefore must both implement the
same pinned DuckDB/runtime contract. This journey can detect image-data
compatibility regressions but cannot validate a major runtime-version
migration.
