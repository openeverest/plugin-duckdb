import { pluginFetch } from "./plugin-runtime";

export interface DuckLakeInstance {
  k8sCluster: string;
  namespace: string;
  name: string;
  provider: string;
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
  readyReplicas: number;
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
  return response.json();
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
): Promise<DuckDBEndpoint> {
  return (await apiFetch("/endpoints", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      k8sCluster: instance.k8sCluster,
      namespace: instance.namespace,
      instance: instance.name,
      accessMode: "ReadOnly",
    }),
  })) as DuckDBEndpoint;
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

function quoteIdentifier(value: string): string {
  return `"${value.replaceAll("\"", "\"\"")}"`;
}

export async function fetchTables(endpoint: DuckDBEndpoint): Promise<TableRef[]> {
  const { query } = await runQuery(
    endpoint,
    `SELECT table_catalog, table_schema, table_name, table_type
     FROM information_schema.tables
     WHERE table_schema NOT IN ('information_schema', 'pg_catalog')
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
