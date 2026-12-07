# Architecture

## Decision

The repository is a standalone DuckDB compute plugin with optional OpenEverest
integration. OpenEverest and DuckLake are adapters around the core rather than
dependencies of it.

## Components

1. **API** — the `DuckDBEndpoint` CRD represents desired endpoint compute.
2. **Controller** — resolves a target contract and reconciles endpoint-owned
   `Deployment`, `Service`, optional HPA, and supporting resources.
3. **Connection adapters** — normalize a referenced Secret into one internal
   contract without leaking adapter-specific types into the controller.
4. **Query runtime/gateway** — runs DuckDB and provides a transport-neutral query
   API. Its design begins in Phase 1.
5. **OpenEverest backend** — optional HTTP facade over Kubernetes and endpoint
   query APIs. It is the only component that depends on the host plugin
   contract.
6. **Frontend** — optional OpenEverest contribution point. It does not own
   durable state.

```text
Git / kubectl / OpenEverest UI
              |
        DuckDBEndpoint CR
              |
   neutral resolver + controller
         /             \
 generic adapter    DuckLake adapter
      |                    |
      +---- Secret contract ----+
              |
        DuckDB runtime + gateway
```

## Ownership

An endpoint owns only resources it creates for query compute. Target Secrets,
catalogs, databases, object-store prefixes, and other durable state are never
owned, deleted, or modified by endpoint reconciliation.

Endpoint-managed objects carry an owner reference to the `DuckDBEndpoint`.
Cross-namespace target references are not supported in the initial API.

External clients terminate at the OpenEverest plugin backend, not at endpoint
workers. The backend exchanges an existing user-management DuckLake access
grant credential for a bounded short-lived session and uses the endpoint-owned
worker token internally. It revalidates the grant on every operation and never
returns provider, catalog, storage, or worker credentials. An optional TLS
Ingress targets only this backend API path; endpoint Services remain
`ClusterIP`.

## Source of truth and GitOps

The Kubernetes `DuckDBEndpoint` spec is authoritative. Status reports observed
generation, resolved target metadata, readiness, and conditions. Reconciliation
is level-driven and safe to repeat.

OpenEverest UI actions create or update the same CRs a GitOps tool would apply.
UI-local state may contain drafts and presentation preferences, but not hidden
desired configuration.

## Standalone mode

The controller starts with no OpenEverest CRD or API dependency. A user creates
an endpoint and a versioned connection Secret in its namespace. OpenEverest
plugin resources can be omitted from the Helm render.

## OpenEverest mode

When enabled, the chart additionally installs the generic plugin frontend,
backend, and `Plugin` resource. The backend uses the host identity and RBAC
contract. This mode is a management adapter; it is not required by endpoint
reconciliation.

## Adapter rule

Adapters return one normalized `ResolvedConnection`. The core may consume only:

- contract and target identity;
- DuckDB runtime version;
- advertised capabilities;
- non-secret normalized startup configuration;
- the source Secret reference for runtime credential mounting.

Adapters may be strict about their own Secret shape. The controller does not
infer CNPG, BackupStorage, or provider-owned resource names.
The registry rejects an unknown adapter before reading or mounting any target
Secret. Adapter output is deliberately split into non-secret startup
configuration and a Secret mount reference; status receives neither.

## Safety defaults

- `ReadOnly` is the only supported default access mode.
- A target Secret is referenced and mounted, never copied into spec or status.
- Query or target credentials are not logged.
- Endpoint deletion cannot trigger target cleanup.
- Unknown contract versions fail closed with a status condition.
- ReadOnly autoscaling uses CPU HPA with explicit minimum and maximum bounds.
- HPA API or metric failure retains the last read target instead of dropping
  capacity; the endpoint remains one or more replicas.
- Scale-to-zero is not represented until an activation-capable gateway exists.
- ReadWrite remains a Lease-protected singleton and never autoscale.
