# API

## `DuckDBEndpoint`

`DuckDBEndpoint` is namespaced and belongs to
`duckdb.openeverest.io/v1alpha1`.

### Core fields

- `spec.target.adapter` names the target adapter. Phase 0 supports `generic`.
- `spec.target.connectionSecretRef` points to the normalized target Secret in
  the same namespace.
- `spec.accessMode` is `ReadOnly` (default) or `ReadWrite`.
- `spec.replicas` is a fixed endpoint worker count, defaulting to `1`.
- `spec.runtime.version` may pin the expected DuckDB version.
- `spec.runtime.image` may override the future runtime image.
- `spec.query` declares transport-neutral timeout and result bounds.
- `spec.exposure` declares an internal query endpoint; public exposure is
  intentionally deferred.

The CRD does not contain credentials, provider resource names, or OpenEverest
Instance types.

### Status

Status contains:

- `observedGeneration`;
- `resolvedTarget` (`type`, DuckDB version, revision, and capabilities only);
- endpoint address and ready replica information when available;
- standard Kubernetes conditions.

Credentials and complete target Secrets are never published in status.

## Validation

The CRD enforces structural limits. The controller performs cross-field and
Secret validation because Kubernetes schema validation cannot safely inspect a
referenced Secret.

`ReadWrite` is accepted structurally in Phase 0 but the target must advertise
the `write` capability. Runtime writer coordination is deferred to Phase 4.
