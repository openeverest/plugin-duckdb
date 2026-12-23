import { pluginFetch } from "./plugin-runtime";
import type { DuckLakeExplorerView } from "./result-utils";

export interface DuckLakeInstance {
  k8sCluster: string;
  namespace: string;
  name: string;
  provider: string;
  grantedRoles?: string[];
}

export interface SetupResource {
  namespace: string;
  name: string;
  provider?: string;
  ready: boolean;
}

export interface SetupNamespace {
  namespace: string;
  catalogs: SetupResource[];
  storages: SetupResource[];
}

export interface SetupDiscovery {
  k8sCluster: string;
  namespaces: SetupNamespace[];
  lakes: SetupResource[];
}

export interface DuckDBEndpoint {
  name: string;
  namespace: string;
  k8sCluster: string;
  instance: string;
  provider: string;
  adapter: string;
  accessMode: "ReadOnly" | "ReadWrite";
  capabilities?: string[];
  grantedRoles?: string[];
  replicas: number;
  desiredReplicas: number;
  readyReplicas: number;
  autoscaling?: {
    minReplicas?: number;
    maxReplicas?: number;
    targetCPUUtilizationPercentage?: number;
    scaleDownStabilizationSeconds?: number;
    scaleToZero?: {
      startupTimeout?: string;
      idleTimeout?: string;
      pollingInterval?: string;
      targetConcurrency?: number;
    };
  };
  autoscalingStatus?: {
    currentReplicas: number;
    desiredReplicas: number;
    lastScaleTime?: string;
  };
  activation?: {
    state: "Unavailable" | "Sleeping" | "Starting" | "Ready";
    gatewayReadyReplicas: number;
    workerReplicas: number;
  };
  endpoint?: string;
  target?: {
    type?: string;
    duckDBVersion?: string;
    capabilities?: string[];
  };
}

export interface QueryResult {
  queryId: string;
  columns: string[];
  rows: Record<string, unknown>[];
  rowCount: number;
  truncated: boolean;
}

export interface TableRef {
  catalog: string;
  schema: string;
  name: string;
  type: string;
}

export interface ColumnRef {
  ordinal: number;
  name: string;
  type: string;
  nullable: boolean;
}

export interface DuckDBJob {
  name: string;
  namespace: string;
  endpoint: string;
  schedule?: string;
  connector?: string;
  destination?: ImportDestination;
  phase?: "Pending" | "Running" | "Succeeded" | "Failed" | "Suspended";
  message?: string;
  activeRun?: string;
  lastRun?: string;
  runCount: number;
  succeededRuns: number;
  failedRuns: number;
  lastScheduleTime?: string;
  lastStartTime?: string;
  lastCompletionTime?: string;
  rowsProcessed?: number;
  bytesProcessed?: number;
  bytesKnown?: boolean;
  progressKnown?: boolean;
}

export interface ImportDestination {
  schema: string;
  table: string;
  mode: "Create" | "Append" | "Merge";
}

export interface PostgresImportConnector {
  type: "Postgres";
  secretRef: { name: string };
  postgres: {
    connectionKey: string;
    schema: string;
    table: string;
    incremental?: PostgresIncremental;
  };
  destination: ImportDestination;
}

export interface ParquetImportConnector {
  type: "Parquet";
  secretRef?: { name: string };
  parquet: {
    uri?: string;
    uriKey?: string;
    allowedHosts?: string[];
    maxBytes?: number;
    maxRows?: number;
  };
  destination: ImportDestination;
}

export interface FileImportConnector {
  type: "CSV" | "JSON";
  secretRef?: { name: string };
  csv?: FileSource;
  json?: FileSource;
  destination: ImportDestination;
}

export interface FileSource {
  uri?: string;
  uriKey?: string;
  allowedHosts?: string[];
  maxBytes?: number;
  delimiter?: string;
  header?: boolean;
  jsonFormat?: "auto" | "newline_delimited" | "array";
  maxRows?: number;
}

export interface PostgresIncremental {
  watermarkColumn: string;
  tieBreakerColumn: string;
  tieBreakerType?: "BigInt" | "Timestamp" | "String";
  checkpointKey: string;
  watermarkType: "BigInt" | "Timestamp" | "String";
  initialValue: string;
  initialTieBreakerValue: string;
  mergeColumns?: string[];
  maxRows?: number;
}

export interface ExportConnector {
  type: "Export";
  secretRef?: { name: string };
  export: {
    uri?: string;
    uriKey?: string;
    format: "Parquet" | "CSV";
    maxRows?: number;
  };
  destination: ImportDestination;
}

export type ImportConnector =
  | PostgresImportConnector
  | ParquetImportConnector
  | FileImportConnector
  | ExportConnector;

export interface CreateImportJobRequest {
  namespace: string;
  endpoint: string;
  connector: ImportConnector;
  schedule?: string;
}

async function apiFetch(path: string, init?: RequestInit): Promise<unknown> {
  const response = await pluginFetch(`/api${path}`, init);
  if (!response.ok) {
    const payload = await response.text().catch(() => "");
    try {
      const parsed = JSON.parse(payload) as { error?: string | { message?: string } };
      const message =
        typeof parsed.error === "string" ? parsed.error : parsed.error?.message;
      throw new Error(message || `HTTP ${response.status}`);
    } catch (error) {
      if (error instanceof Error && error.message) throw error;
      throw new Error(payload || `HTTP ${response.status}`);
    }
  }
  if (response.status === 204) return undefined;
  return response.json();
}

export async function setJobSuspended(job: DuckDBJob, suspend: boolean): Promise<void> {
  await apiFetch(`/jobs/${job.namespace}/${job.name}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ suspend }),
  });
}

export async function runJobNow(job: DuckDBJob): Promise<void> {
  await apiFetch(`/jobs/${job.namespace}/${job.name}/run`, { method: "POST" });
}

export async function createSQLJob(
  endpoint: DuckDBEndpoint,
  job: { name: string; schedule: string; sql: string },
): Promise<void> {
  await apiFetch("/jobs", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ namespace: endpoint.namespace, endpoint: endpoint.name, ...job }),
  });
}

export async function deleteJob(job: DuckDBJob): Promise<void> {
  await apiFetch(`/jobs/${job.namespace}/${job.name}`, { method: "DELETE" });
}

export async function resizeEndpoint(endpoint: DuckDBEndpoint, size: string): Promise<void> {
  await apiFetch(`/endpoints/${endpoint.namespace}/${endpoint.name}`, {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ size }),
  });
}

export async function deleteEndpoint(endpoint: DuckDBEndpoint): Promise<void> {
  await apiFetch(`/endpoints/${endpoint.namespace}/${endpoint.name}`, { method: "DELETE" });
}

export async function uploadTable(
  endpoint: DuckDBEndpoint,
  table: string,
  format: string,
  file: Blob,
): Promise<void> {
  const params = new URLSearchParams({ table, format });
  await apiFetch(`/endpoints/${endpoint.namespace}/${endpoint.name}/upload?${params}`, {
    method: "POST",
    headers: { "Content-Type": "application/octet-stream" },
    body: file,
  });
}

export async function fetchClientURL(): Promise<string> {
  const data = (await apiFetch("/v1/info")) as { clientURL?: string };
  return data.clientURL ?? "";
}

export function instanceKey(instance: DuckLakeInstance): string {
  return `${instance.k8sCluster}/${instance.namespace}/${instance.name}`;
}

export function endpointKey(endpoint: DuckDBEndpoint): string {
  return `${endpoint.namespace}/${endpoint.name}`;
}

export async function fetchInstances(): Promise<DuckLakeInstance[]> {
  const data = (await apiFetch("/instances")) as { instances?: DuckLakeInstance[] };
  return data.instances ?? [];
}

export async function fetchSetupDiscovery(): Promise<SetupDiscovery> {
  return (await apiFetch("/setup/discovery")) as SetupDiscovery;
}

export interface PostgresSourceTable {
  schema: string;
  table: string;
}

export async function fetchPostgresSources(namespace: string): Promise<string[]> {
  const params = new URLSearchParams({ namespace });
  const data = (await apiFetch(`/sources/postgres?${params}`)) as { instances?: string[] };
  return data.instances ?? [];
}

export async function fetchPostgresTables(
  namespace: string,
  instance: string,
): Promise<{ secretName: string; connectionKey: string; tables: PostgresSourceTable[] }> {
  return (await apiFetch(
    `/sources/postgres/${encodeURIComponent(namespace)}/${encodeURIComponent(instance)}/tables`,
  )) as { secretName: string; connectionKey: string; tables: PostgresSourceTable[] };
}

export async function createSetup(
  namespace: string,
  catalog: string,
  storage: string,
  name: string,
): Promise<SetupResource> {
  const data = (await apiFetch("/setup", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ namespace, catalog, storage, name }),
  })) as { instance: SetupResource };
  return data.instance;
}

export async function fetchEndpoints(): Promise<DuckDBEndpoint[]> {
  const data = (await apiFetch("/endpoints")) as { endpoints?: DuckDBEndpoint[] };
  return data.endpoints ?? [];
}

export async function fetchJobs(endpoint: DuckDBEndpoint): Promise<DuckDBJob[]> {
  const params = new URLSearchParams({
    namespace: endpoint.namespace,
    endpoint: endpoint.name,
  });
  const data = (await apiFetch(`/jobs?${params}`)) as { jobs?: DuckDBJob[] };
  return data.jobs ?? [];
}

export async function createReadOnlyEndpoint(
  instance: DuckLakeInstance,
  autoscaling?: DuckDBEndpoint["autoscaling"],
): Promise<DuckDBEndpoint> {
  return createEndpoint(instance, "ReadOnly", undefined, autoscaling);
}

export async function createReadWriteEndpoint(
  instance: DuckLakeInstance,
): Promise<DuckDBEndpoint> {
  const suffix = "-duckdb-writer";
  const name = `${instance.name.slice(0, 63 - suffix.length)}${suffix}`;
  return createEndpoint(instance, "ReadWrite", name);
}

export async function waitForEndpointReady(
  target: DuckDBEndpoint,
  timeoutMs = 120_000,
): Promise<DuckDBEndpoint> {
  const key = endpointKey(target);
  const deadline = Date.now() + timeoutMs;
  let current = target;
  while (
    (current.readyReplicas === 0 && current.activation === undefined) &&
    Date.now() < deadline
  ) {
    await new Promise((resolve) => window.setTimeout(resolve, 2_000));
    const endpoints = await fetchEndpoints();
    current = endpoints.find((item) => endpointKey(item) === key) ?? current;
  }
  if (
    current.readyReplicas === 0 &&
    (current.activation === undefined || current.activation.state === "Unavailable")
  ) {
    throw new Error(`Endpoint ${target.name} did not become ready in time.`);
  }
  return current;
}

async function createEndpoint(
  instance: DuckLakeInstance,
  accessMode: DuckDBEndpoint["accessMode"],
  name?: string,
  autoscaling?: DuckDBEndpoint["autoscaling"],
): Promise<DuckDBEndpoint> {
  return (await apiFetch("/endpoints", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      k8sCluster: instance.k8sCluster,
      namespace: instance.namespace,
      instance: instance.name,
      name,
      accessMode,
      autoscaling,
    }),
  })) as DuckDBEndpoint;
}

export async function createImportJob(
  request: CreateImportJobRequest,
): Promise<DuckDBJob> {
  return (await apiFetch("/jobs", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(request),
  })) as DuckDBJob;
}

export async function runQuery(
  endpoint: DuckDBEndpoint,
  sql: string,
  parameters: unknown[] = [],
  id = crypto.randomUUID(),
): Promise<{ query: QueryResult; id: string }> {
  const result = (await apiFetch("/query", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      namespace: endpoint.namespace,
      endpoint: endpoint.name,
      id,
      sql,
      parameters,
    }),
  })) as QueryResult;
  return { query: result, id: result.queryId || id };
}

export async function cancelQuery(endpoint: DuckDBEndpoint, id: string): Promise<void> {
  await apiFetch(
    `/queries/${encodeURIComponent(endpoint.namespace)}/${encodeURIComponent(endpoint.name)}/${encodeURIComponent(id)}`,
    { method: "DELETE" },
  );
}

export async function runDuckLakeExplorer(
  endpoint: DuckDBEndpoint,
  view: DuckLakeExplorerView,
  id = crypto.randomUUID(),
): Promise<{ query: QueryResult; id: string }> {
  const result = (await apiFetch("/ducklake/explorer", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      namespace: endpoint.namespace,
      endpoint: endpoint.name,
      id,
      view,
    }),
  })) as QueryResult;
  return { query: result, id: result.queryId || id };
}

function quoteIdentifier(value: string): string {
  return `"${value.replaceAll("\"", "\"\"")}"`;
}

function sqlLiteral(value: unknown): string {
  if (typeof value === "number" && Number.isFinite(value)) return String(value);
  if (typeof value === "boolean") return value ? "TRUE" : "FALSE";
  const text = typeof value === "object" ? JSON.stringify(value) : String(value);
  return `'${text.replaceAll("'", "''")}'`;
}

export function buildTableFilterSQL(
  table: TableRef,
  column: string,
  value: unknown,
  limit = 100,
): string {
  const relation = [
    table.catalog,
    table.schema,
    table.name,
  ].map(quoteIdentifier).join(".");
  const predicate =
    value === null || value === undefined
      ? `${quoteIdentifier(column)} IS NULL`
      : `${quoteIdentifier(column)} = ${sqlLiteral(value)}`;
  return `SELECT * FROM ${relation} WHERE ${predicate} LIMIT ${limit}`;
}

export async function fetchTables(endpoint: DuckDBEndpoint): Promise<TableRef[]> {
  const { query } = await runQuery(
    endpoint,
    `SELECT table_catalog, table_schema, table_name, table_type
     FROM information_schema.tables
     WHERE table_schema NOT IN ('information_schema', 'pg_catalog')
       AND NOT starts_with(table_name, '__plugin_duckdb_')
     ORDER BY table_catalog, table_schema, table_name`,
  );
  return query.rows.map((row) => ({
    catalog: String(row.table_catalog ?? ""),
    schema: String(row.table_schema ?? ""),
    name: String(row.table_name ?? ""),
    type: String(row.table_type ?? ""),
  }));
}

export async function fetchColumns(
  endpoint: DuckDBEndpoint,
  table: TableRef,
): Promise<ColumnRef[]> {
  const { query } = await runQuery(
    endpoint,
    `SELECT ordinal_position, column_name, data_type, is_nullable
     FROM information_schema.columns
     WHERE table_catalog = $1 AND table_schema = $2 AND table_name = $3
     ORDER BY ordinal_position`,
    [table.catalog, table.schema, table.name],
  );
  return query.rows.map((row) => ({
    ordinal: Number(row.ordinal_position ?? 0),
    name: String(row.column_name ?? ""),
    type: String(row.data_type ?? ""),
    nullable: String(row.is_nullable ?? "").toUpperCase() === "YES",
  }));
}

export async function fetchPreview(
  endpoint: DuckDBEndpoint,
  table: TableRef,
  limit = 100,
): Promise<{ query: QueryResult; sql: string }> {
  const sql = `SELECT * FROM ${quoteIdentifier(table.catalog)}.${quoteIdentifier(table.schema)}.${quoteIdentifier(table.name)} LIMIT ${limit}`;
  const result = await runQuery(endpoint, sql);
  return { query: result.query, sql };
}
