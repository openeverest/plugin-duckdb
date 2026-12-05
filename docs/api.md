# API

## `DuckDBEndpoint`

`DuckDBEndpoint` is namespaced and belongs to
`duckdb.openeverest.io/v1alpha1`.

### Core fields

- `spec.target.adapter` names the target adapter. Phase 1 supports `generic`.
- `spec.target.connectionSecretRef` points to the normalized target Secret in
  the same namespace.
- `spec.accessMode` is `ReadOnly` (default) or `ReadWrite`.
- `spec.replicas` is a fixed endpoint worker count, defaulting to `1`.
- `spec.runtime.version` may pin the expected DuckDB version.
- `spec.runtime.image` may override the endpoint runtime image.
- `spec.query` declares transport-neutral timeout and result bounds.
- `spec.exposure` declares an internal query endpoint; public exposure is
  intentionally deferred.

The CRD does not contain credentials, provider resource names, or OpenEverest
Instance types.

`spec.runtime.image` is an advanced override for an image that contains both
`/runtime` and the supported `/duckdb` executable. The chart normally supplies
the same pinned plugin image to the controller and each endpoint.

### Status

Status contains:

- `observedGeneration`;
- `resolvedTarget` (`type`, DuckDB version, revision, and capabilities only);
- endpoint address and ready replica information when available;
- standard Kubernetes conditions.

The `Ready` condition reflects the endpoint Deployment rollout. A resolved
target whose workers are unavailable is reported as `WorkloadProgressing`.

Credentials and complete target Secrets are never published in status.

## Validation

The CRD enforces structural limits. The controller performs cross-field and
Secret validation because Kubernetes schema validation cannot safely inspect a
referenced Secret.

`ReadWrite` is accepted structurally in Phase 1 but the target must advertise
the `write` capability. Runtime writer coordination is deferred to Phase 4.
