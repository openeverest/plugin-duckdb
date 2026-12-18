# DuckDB compute threat model

## Purpose

This model describes the trust boundaries for `plugin-duckdb` when it provides
compute for an OpenEverest DuckLake. It covers the controller, backend, endpoint
runtime, DuckDB child process, jobs and their Kubernetes networking. It does
not make the plugin the owner of catalog backup, Parquet retention or lake
recovery; those remain in `provider-ducklake`.

## Assets

- DuckLake catalog and retained Parquet data;
- catalog and object-store credentials;
- endpoint query tokens and OpenEverest client sessions;
- SQL, query results, saved worksheets and activity metadata;
- endpoint control-plane objects and runtime images;
- endpoint availability, memory, CPU, spill disk and outbound network.

## Actors

- an OpenEverest user with a read or read-write endpoint grant;
- an operator with the ability to create or edit `DuckDBEndpoint`,
  `DuckDBJob`, connection Secrets or runtime images;
- another workload in an endpoint's Kubernetes namespace;
- a process that has replaced or compromised the DuckDB child;
- a network attacker with access to the cluster network;
- a namespace/cluster administrator and a compromised Kubernetes control plane;
- a malicious or compromised container image, extension or upstream dependency.

## Trust boundaries

1. **OpenEverest user to plugin backend.** The backend derives identity and
   endpoint grants from the OpenEverest token. Client state is not authority for
   Kubernetes objects.
2. **Plugin backend to endpoint.** The backend authenticates to the endpoint
   with an endpoint-owned Secret. It proxies bounded query and job operations.
3. **Controller to endpoint pod.** The controller resolves a versioned
   connection contract, validates the adapter and creates the pod, auth Secret,
   Services and policy.
4. **Endpoint runtime to DuckDB child.** The Go runtime performs validation,
   admission, accounting and cancellation around a separate DuckDB process.
5. **DuckDB child to data plane.** Startup SQL attaches the catalog and object
   store. The child runs before its sandbox is restricted only for the
   provider-approved startup sequence.
6. **Endpoint namespace to cluster/network.** Kubernetes policy limits endpoint
   egress to DNS, same-namespace workload traffic and resolved adapter targets.

## Controls

### Identity and authorization

- OpenEverest user/grant checks are enforced by the backend, not only by UI
  visibility.
- Every endpoint has an opaque query token stored in a Secret.
- Read-only endpoints use a read-only transaction wrapper. Read-write endpoints
  require the write capability and a single-writer Lease.
- Job requests must carry a bounded job workload capability.

### Process and filesystem isolation

- The endpoint image runs non-root with a read-only root filesystem, dropped
  capabilities and a runtime-default seccomp profile.
- The DuckDB child is launched under Linux Landlock. It can read the executable,
  packaged extensions, system libraries and DNS/TLS files, and can write only
  its temporary spill tree. It cannot read mounted endpoint or connection
  Secrets.
- Startup resolves Secret-backed files before the child is restricted and
  unsets credential variables after adapter startup.

### SQL and remote access

- Client SQL cannot call remote filesystem functions or use remote URL schemes.
- `INSTALL` and `LOAD` commands are rejected for client and job queries.
  Supported extensions are packaged in the image and loaded during startup.
- Trusted connector jobs use fixed SQL shapes, bounded source/row counts and
  approved host rules; they cannot turn a client query into arbitrary fetch.
- HTTP fetching rejects credentials in URLs, non-HTTPS, private/resolved-private
  targets and hosts outside the explicit allowlist.

### Resource and lifecycle isolation

- Query, identity and job concurrency limits are enforced server-side.
- Per-query timeout, result row/byte limits, memory and spill-disk limits apply
  to the DuckDB child.
- Cancellation terminates and replaces the DuckDB session.
- Read-write endpoints use `Recreate` and a Lease-protected writer; scale-to-zero
  paths retain the same bounded runtime and token.

### Network isolation

- Endpoint pods have an egress-only `NetworkPolicy`: DNS, same-namespace
  workload traffic and exact CIDRs resolved from adapter-declared catalog and
  storage targets.
- Job runners have a separate egress policy to DNS and their selected endpoint.
- Endpoint exposure remains cluster-internal in the API. Query-token
  authentication protects direct ingress. TLS is required before exposing the
  PostgreSQL protocol through an Ingress or gateway.

### Secrets, logs and events

- Provider connection Secrets are mounted read-only and never copied into
  endpoint specs, status, events or browser state.
- Runtime errors sanitize quoted values, credential assignments and connection
  URLs. Events use fingerprinted SQL metadata and actor hashes, not SQL text,
  parameters or result data.
- Metrics use fixed labels and never include SQL, query IDs, endpoint names or
  Secret-derived values.

## Assumptions

- The Kubernetes NetworkPolicy implementation enforces policy for the selected
  pods. A CNI without enforcement is a configuration failure, not protection.
- Provider connection Secrets and custom runtime images are operator-trusted.
- The endpoint namespace is a shared trust boundary. Same-namespace service
  reachability remains allowed so existing catalog/storage Services and
  OpenEverest-created jobs continue to work.
- DNS records for declared external targets are controlled by the storage
  operator. The controller refreshes resolved CIDRs during endpoint reconcile.
- Storage bucket versioning, lifecycle and recovery attestation are verified by
  `provider-ducklake`, not by this plugin.

## Out of scope

- A namespace admin, cluster admin or compromised node can already read Secrets,
  alter policy or replace workloads. Kubernetes admission and RBAC must limit
  those identities separately.
- Kernel, container-runtime and DuckDB extension vulnerabilities require
  upstream security updates and are not eliminated by policy.
- This is not a multi-tenant VM. A user with authorization to run arbitrary
  read-write jobs shares the endpoint's table and credential authority with
  other authorized users of that endpoint.
- Custom runtime images are not audited by this repository. Their version,
  extension set and behavior are the operator's responsibility.
- The plugin does not provide backup, PITR, durable object retention or catalog
  disaster recovery.

## Review trigger

Review this model when a new connector, adapter, extension-loading path,
external client protocol, exposure mode or network destination is added.
Security-sensitive behavior needs a negative test: the forbidden operation must
fail when the control is present and the test must fail when the control is
removed.

## Evidence

`test/conformance/evidence/2026-12-18-phase2-negative.json` records a live
Phase 2 endpoint run. It verifies the egress policy and proves that a mounted
Secret path, an unapproved extension load and a metadata-network URL are all
rejected. Unit mutation checks separately remove Landlock denial, extension
rejection and external target rules and verify the tests fail.
