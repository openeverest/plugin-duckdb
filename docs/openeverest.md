# OpenEverest adapter

OpenEverest mode adds a management backend and UI while leaving the Kubernetes
`DuckDBEndpoint` API authoritative. The backend never returns DuckLake catalog,
object-store, or endpoint query credentials to the browser.

## Authorization

Every API call requires the caller bearer token forwarded by the OpenEverest
plugin proxy. The backend also accepts the legacy `X-Everest-User` header.
Before an endpoint is listed, changed, queried, or deleted, the backend matches
it to a caller-visible DuckLake Instance and verifies access to that Instance's
connection endpoint. The endpoint query token remains in the backend; only the
query result reaches the browser.

The plugin backend has a ServiceAccount separate from the controller. It can
manage `DuckDBEndpoint` resources and read endpoint query-token Secrets, but it
cannot manage Deployments, Services, writer Leases, or provider connection
Secrets.

## Endpoint API

| Route | Purpose |
| --- | --- |
| `GET /api/instances` | List caller-visible DuckLake Instances without connection Secrets |
| `GET /api/endpoints` | List endpoints backed by caller-visible DuckLake Instances |
| `POST /api/endpoints` | Create an idempotent read-only endpoint |
| `DELETE /api/endpoints/{namespace}/{endpoint}` | Delete an authorized endpoint |
| `POST /api/query` | Submit a bounded endpoint query |
| `GET /api/queries/{namespace}/{endpoint}/{id}` | Read query status/result |
| `DELETE /api/queries/{namespace}/{endpoint}/{id}` | Cancel an active query |

Endpoint creation defaults to `ReadOnly`. OpenEverest keeps mutating endpoint
creation disabled unless the caller has the required `readWrite` grant.
`autoscaling` is accepted for read-only endpoints and defaults its CPU request
to `250m`; callers may set an explicit `cpuRequest`. Autoscaling does not expand
authorization and is rejected for `ReadWrite`. Direct Kubernetes
administration can create `ReadWrite` endpoints only under the controller's
single-writer Lease policy.

## Discovery

`openeverest.clusterName` selects the Kubernetes cluster represented by the
plugin installation (`main` by default). The backend lists namespaces and
DuckLake Instances through OpenEverest with the caller's JWT and never guesses
provider-owned CNPG or BackupStorage resource names. It only exposes an endpoint
when its target Secret matches an authorized DuckLake Instance in the same
namespace.

## Configuration

| Value | Purpose |
| --- | --- |
| `openeverest.clusterName` | Kubernetes cluster name handled by this plugin installation |
| `openeverest.apiURL` | Optional OpenEverest API URL override |
| `openeverest.enabled` | Install backend, Plugin CR, and frontend |
