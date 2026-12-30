# OpenEverest adapter

OpenEverest mode adds a management backend and UI while leaving the Kubernetes
`DuckDBEndpoint` API authoritative. The backend never returns DuckLake catalog,
object-store, or endpoint query credentials to the browser.

## Authorization

Every API call requires an OpenEverest token for the caller: the delegated
user token the OpenEverest plugin proxy forwards in the
`OpenEverest-Delegated-Token` header, or, for a direct API client, its own
`Authorization: Bearer` token. The proxy never forwards the browser's
`Authorization` header. The delegated token can do only what both the user's
RBAC policy and the Plugin's `spec.access.delegated.permissions` allow.
Before an endpoint is listed, changed, queried, or deleted, the backend matches
it to a caller-visible DuckLake Instance and verifies access to that Instance's
connection endpoint. The caller also needs a DuckDB access grant for the lake,
including for read-only use: add a user named after your OpenEverest login in
the Instance's Access tab, provided by the User Management plugin. The endpoint
query token remains in the backend; only the query result reaches the browser.

The plugin backend has a ServiceAccount separate from the controller. It can
manage `DuckDBEndpoint` resources and read endpoint query-token Secrets, but it
cannot manage Deployments, Services, writer Leases, or provider connection
Secrets.

## Endpoint API

| Route | Purpose |
| --- | --- |
| `GET /api/instances` | List caller-visible DuckLake Instances without connection Secrets |
| `GET /api/setup/discovery` | List eligible ready PostgreSQL and S3 BackupStorage resources |
| `POST /api/setup` | Create a named DuckLake Instance on a selected catalog and storage, or reuse it if it already matches |
| `GET /api/sources/postgres?namespace=` | List ready PostgreSQL Instances to import from |
| `GET /api/sources/postgres/{namespace}/{instance}/tables` | List tables; needs access to the Instance connection details |
| `GET /api/endpoints` | List endpoints backed by caller-visible DuckLake Instances |
| `POST /api/endpoints` | Create an idempotent read-only endpoint |
| `DELETE /api/endpoints/{namespace}/{endpoint}` | Delete an authorized endpoint |
| `PATCH /api/endpoints/{namespace}/{endpoint}` | Resize workers (`small`, `medium`, `large`); `admin` |
| `POST /api/jobs` | Create an import job, or a scheduled SQL job (`name`, `schedule`, `sql`); `readWrite` |
| `PATCH /api/jobs/{namespace}/{job}` | Pause or resume a scheduled job; `readWrite` |
| `POST /api/jobs/{namespace}/{job}/run` | Run a scheduled job now; `readWrite` |
| `DELETE /api/jobs/{namespace}/{job}` | Delete a job, keeping its data; `readWrite` |
| `POST /api/query` | Submit a bounded endpoint query |
| `POST /api/endpoints/{namespace}/{endpoint}/upload?table=&format=` | Create a table from a file up to 100 MiB; `readWrite` |
| `POST /api/ducklake/explorer` | Submit one reviewed, bounded DuckLake metadata query |
| `GET /api/queries/{namespace}/{endpoint}/{id}` | Read query status/result |
| `DELETE /api/queries/{namespace}/{endpoint}/{id}` | Cancel an active query |

Endpoint creation defaults to `ReadOnly`. OpenEverest keeps mutating endpoint
creation disabled unless the caller has the required `readWrite` grant.
`autoscaling` is accepted for read-only endpoints and defaults its CPU request
to `250m`; callers may set an explicit `cpuRequest`. Autoscaling does not expand
authorization and is rejected for `ReadWrite`. Direct Kubernetes
administration can create `ReadWrite` endpoints only under the controller's
single-writer Lease policy.

A write endpoint takes `INSERT`, `UPDATE`, `DELETE`, `CREATE`, `DROP`, and
`ALTER` from the SQL editor. SQL lines cannot start with `.`, which the DuckDB
CLI would treat as its own command.

## Finding OpenEverest

The backend finds OpenEverest the way the
[OpenEverest extension contract](https://github.com/openeverest/openeverest/blob/main/api/contract/ENVIRONMENT.md#extensions-finding-core)
says every extension does: `OPENEVEREST_URL` (`openeverest.url`) is the API
server's base URL, and `OPENEVEREST_NAMESPACE` (`openeverest.namespace`) the
namespace OpenEverest runs in. Without the namespace, the backend assumes
OpenEverest runs in its own namespace (`POD_NAMESPACE`); without the URL, it
calls `http://openeverest-server.<namespace>.svc:8080`, OpenEverest's default
Service there. Plugin Hub sets both values when it installs the plugin.
Installed by hand into the namespace OpenEverest runs in (`openeverest-system`
on fresh installs, `everest-system` on installs migrated from v1), the plugin
needs neither. When it knows no namespace at all, the backend exits with an
error naming both variables, and an error reaching OpenEverest says where it
looked and what to set. Pods set `enableServiceLinks: false`: nothing reads the
variables Kubernetes injects for other Services.

## Discovery

`openeverest.clusterName` (`OPENEVEREST_CLUSTER_NAME`) selects the Kubernetes cluster represented by the
plugin installation (`main` by default). The backend lists namespaces and
DuckLake Instances through OpenEverest with the caller's JWT and never guesses
provider-owned CNPG or BackupStorage resource names. It only exposes an endpoint
when its target Secret matches an authorized DuckLake Instance in the same
namespace.

## Connect

**Connect** on an endpoint shows the [external client API](client-api.md) URL and
a ready-to-run query. It reports that external access is off until the client
ingress is enabled. It never displays access keys.

## Bounded browser model

The result explorer works only with rows returned by the endpoint. Search,
column profiles, distributions, bar/histogram/line/scatter charts, and CSV/JSON
exports do not issue follow-up queries. The UI warns when a result is truncated
and when returned data is large enough to make browser work expensive.

CSV cells are JSON-encoded before CSV quoting: for example, null is `null`,
false is `false`, and a string `"null"` contains a quoted JSON string. This
avoids silently converting types or nulls during export. The JSON format
contains the ordered columns, decoded rows, returned row count, and truncation
flag.

Redacted query worksheets are opt-in, capped to 12 entries, and stored only in
component state until the page closes or the option is disabled. They do not
persist credentials or result rows and are explicitly non-authoritative. The
redactor masks SQL literals and comments before adding an entry.

The snapshot/table explorer appears only when the endpoint reports the
`ducklake` target type with read capability. Its backend accepts a view enum,
not caller SQL, generates one fixed function call, and limits metadata output
to 100 rows. Selection of either view is an explicit query submission; there is
no hidden catalog/profile request. The endpoint and provider lifecycle remain
authoritative and no snapshot expiry, restore, or object-store mutation is
exposed.

## Configuration

| Value | Purpose |
| --- | --- |
| `openeverest.clusterName` | Kubernetes cluster name handled by this plugin installation |
| `openeverest.url` | OpenEverest API server URL (`OPENEVEREST_URL`); empty: `http://openeverest-server.<namespace>.svc:8080` |
| `openeverest.namespace` | Namespace OpenEverest runs in (`OPENEVEREST_NAMESPACE`); empty: the release's namespace |
| `openeverest.enabled` | Install backend, Plugin CR, and frontend |
| `compatibility.acknowledge.coreVersion` | OpenEverest release to run the plugin on although it isn't [compatible](https://openeverest.io/docs/next/extend/compatibility/) |
