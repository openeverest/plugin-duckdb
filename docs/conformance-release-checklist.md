# DuckDB/DuckLake release checklist

## Stack and build

- [ ] Record the six lane tips and verify every declared base exists.
- [ ] Rebase lane branches bottom-up so each PR has one explicit predecessor.
- [ ] Rebase `feat/duckdb-conformance` on the final integrated plugin tip.
- [ ] Resolve provider, core, chart, plugin CRD, and UI schema compatibility.
- [ ] Run Go tests, frontend build, chart lint, generated-artifact verification,
      and the full integration suite in CI.

## Candidate installation

- [ ] Install OpenEverest and CRDs before the DuckLake provider.
- [ ] Install provider candidate, then seed catalog/object-store prerequisites.
- [ ] Install the integrated DuckDB plugin CRDs/chart and wait for both
      controllers/backends.
- [ ] Confirm no example fixture names, credentials, registry, or cluster IDs
      are release-specific.

## Required journeys

- [ ] Create/grant, ordinary Python client query, and PostgreSQL-wire `psql` query.
- [ ] Scale-to-zero activation sleeps at zero, wakes on the first query, and returns to zero after idle timeout.
- [ ] Read-only scale, quota rejection, and successful retry.
- [ ] PostgreSQL import, Parquet import/export, and query cancellation.
- [ ] Interrupted job runner and committed idempotency proof.
- [ ] Writer process crash during an active write, atomic result, and fresh-writer recovery.
- [ ] Connection credential rotation and observed worker rollout.
- [ ] Endpoint runtime upgrade and controller restart.
- [ ] Explicit previous-runtime image upgrade to the candidate and rollback,
      with the same existing lake readable after both transitions.
- [ ] Provider backup/PITR restore with restored data query.
- [ ] Inventory freshness and maintenance dry-run/report-first safety.

## Evidence and sign-off

- [ ] `conformance-evidence.json` has `passed: true`.
- [ ] All 17 named journeys have at least one `checks` entry.
- [ ] Evidence includes no token, password, URI credential, cloud identifier,
      or response body containing connection data.
- [ ] An old release can create/read its original DuckLake and endpoint objects
      after the candidate upgrade.
- [ ] Release notes link the compatibility matrix and the command above.
- [ ] `.github/workflows/release-conformance.yml` validated the explicit
      upgrade/rollback runtime images and the gate accepted all 17 journeys.
- [ ] A failure was reproduced by mutating at least one behavior in each new
      implementation branch's focused unit or integration test.

## Candidate evidence

`test/conformance/evidence/2026-12-17-provider-0.1.1-candidate.json` is the
sanitized Phase 1 evidence for PR #76. It has 27 checks, all 16 journeys, and
`passed: true`. It is not a release sign-off: rerun the workflow against the
published plugin chart after the PR lands.

## Suggested stack shape

1. DuckLake provider/backend lifecycle and recovery.
2. OpenEverest DuckLake inventory and public operation contracts.
3. DuckDB client connectivity and endpoint entitlements.
4. Read scaling and query quota enforcement.
5. Data movement, import/export, restart, and UI convenience.
6. This conformance suite, based on the resulting plugin tip.

This is dependency order, not a claim that any branch already exists.

`test/conformance/evidence/2026-12-18-provider-0.1.2-pr78.json` is the
sanitized Phase 1 evidence for PR #78. It has 27 checks, all 16 journeys, and
`passed: true`, including a 0.1.2 -> candidate endpoint upgrade, a live CRD
upgrade, controller-restart quota recovery, writer crash, and restore without a
provider restart. It is not a released-chart sign-off: rerun after v0.1.4 is
published.

`test/conformance/evidence/2026-12-18-provider-0.1.2-plugin-0.1.4.json` is the
published-release sign-off. It records 27 checks, all 16 journeys, and
`passed: true` for `provider-ducklake` 0.1.2 plus `plugin-duckdb` 0.1.4,
including live chart upgrades, CRD migration, controller-restart quota
recovery, writer crash, and restore-to-new-Instance.

The recorded evidence files above predate Phase 3 and cover the original
16-journey contract. They remain historical artifacts, but a Phase 3 evidence
run must include the plugin runtime upgrade/rollback journey before release
sign-off. DuckDB minor-format migration and snapshot rollback are covered by
the provider's storage compatibility suite.
