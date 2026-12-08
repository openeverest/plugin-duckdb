export interface DownloadableResult {
  queryId: string;
  columns: string[];
  rows: Record<string, unknown>[];
  rowCount: number;
  truncated: boolean;
}

export type DuckLakeExplorerView = "snapshots" | "tables";

export interface ExactDuckDBNumber {
  $duckdbType: "number";
  value: string;
}

export function isExactDuckDBNumber(value: unknown): value is ExactDuckDBNumber {
  if (typeof value !== "object" || value === null) return false;
  const candidate = value as Partial<ExactDuckDBNumber>;
  return (
    candidate.$duckdbType === "number" &&
    typeof candidate.value === "string" &&
    /^-?(?:0|[1-9]\d*)(?:\.\d+)?(?:e[+-]?\d+)?$/i.test(candidate.value)
  );
}

export function finiteNumericValue(value: unknown): number | undefined {
  if (typeof value === "number") return Number.isFinite(value) ? value : undefined;
  if (!isExactDuckDBNumber(value)) return undefined;
  const numeric = Number(value.value);
  return Number.isFinite(numeric) && Math.abs(numeric) <= Number.MAX_SAFE_INTEGER
    ? numeric
    : undefined;
}

function quoteCSVCell(text: string): string {
  return `"${text.replaceAll('"', '""')}"`;
}

function typedCSVCell(value: unknown): string {
  if (isExactDuckDBNumber(value)) return quoteCSVCell(value.value);
  const encoded =
    value === undefined ? "null" : JSON.stringify(value);
  return quoteCSVCell(encoded);
}

export function resultToCSV(result: DownloadableResult): string {
  const header = result.columns.map(quoteCSVCell).join(",");
  const rows = result.rows.map((row) =>
    result.columns.map((column) => typedCSVCell(row[column])).join(","),
  );
  return [header, ...rows].join("\r\n");
}

function losslessJSONStringify(value: unknown, indentation = 0): string {
  const space = "  ".repeat(indentation);
  const childSpace = "  ".repeat(indentation + 1);
  if (isExactDuckDBNumber(value)) return value.value;
  if (value === null || typeof value !== "object") return JSON.stringify(value);
  if (Array.isArray(value)) {
    if (value.length === 0) return "[]";
    return `[\n${value.map((item) =>
      `${childSpace}${losslessJSONStringify(item, indentation + 1)}`,
    ).join(",\n")}\n${space}]`;
  }
  const entries = Object.entries(value).filter(([, item]) => item !== undefined);
  if (entries.length === 0) return "{}";
  return `{\n${entries.map(([key, item]) =>
    `${childSpace}${JSON.stringify(key)}: ${losslessJSONStringify(item, indentation + 1)}`,
  ).join(",\n")}\n${space}}`;
}

export function resultToJSON(result: DownloadableResult): string {
  return losslessJSONStringify({
    columns: result.columns,
    rows: result.rows,
    rowCount: result.rowCount,
    truncated: result.truncated,
  });
}

export function redactSQL(sql: string): string {
  let redacted = "";
  let index = 0;
  while (index < sql.length) {
    if (sql.startsWith("--", index)) {
      const end = sql.indexOf("\n", index);
      redacted += "-- redacted";
      index = end === -1 ? sql.length : end;
      continue;
    }
    if (sql.startsWith("/*", index)) {
      const end = sql.indexOf("*/", index + 2);
      redacted += "/* redacted */";
      index = end === -1 ? sql.length : end + 2;
      continue;
    }
    if (sql[index] === "'") {
      index += 1;
      while (index < sql.length) {
        if (sql[index] === "\\") {
          index = Math.min(index + 2, sql.length);
          continue;
        }
        if (sql[index] === "'" && sql[index + 1] === "'") {
          index += 2;
          continue;
        }
        if (sql[index] === "'") {
          index += 1;
          break;
        }
        index += 1;
      }
      redacted += "'<redacted>'";
      continue;
    }
    if (sql[index] === "$") {
      const marker = sql.slice(index).match(/^\$[A-Za-z_][A-Za-z0-9_]*\$|^\$\$/)?.[0];
      if (marker) {
        const end = sql.indexOf(marker, index + marker.length);
        redacted += "'<redacted>'";
        index = end === -1 ? sql.length : end + marker.length;
        continue;
      }
    }
    const number = sql.slice(index).match(
      /^(?:0x[0-9a-f]+|\d+(?:\.\d+)?(?:e[+-]?\d+)?|\.\d+(?:e[+-]?\d+)?)/i,
    )?.[0];
    if (number && !/[A-Za-z0-9_$]/.test(sql[index - 1] ?? "")) {
      redacted += "?";
      index += number.length;
      continue;
    }
    redacted += sql[index];
    index += 1;
  }
  return redacted.replace(/\s+$/g, "");
}

export function resultEncodedBytes(result: DownloadableResult): number {
  return new TextEncoder().encode(losslessJSONStringify(result.rows)).length;
}

export function canExploreDuckLakeHistory(endpoint: {
  adapter: string;
  capabilities?: string[];
  target?: { type?: string; capabilities?: string[] };
}): boolean {
  const capabilities = endpoint.target?.capabilities ?? endpoint.capabilities ?? [];
  return (
    endpoint.adapter === "ducklake" &&
    endpoint.target?.type === "ducklake" &&
    capabilities.includes("read")
  );
}

export function duckLakeExplorerSQL(view: DuckLakeExplorerView): string {
  if (view === "snapshots") {
    return "SELECT snapshot_id, schema_version, changes\n" +
      "FROM ducklake_snapshots('lake')\n" +
      "ORDER BY snapshot_id DESC\nLIMIT 100";
  }
  return "SELECT table_name, file_count, file_size_bytes\n" +
    "FROM ducklake_table_info('lake')\n" +
    "ORDER BY table_name\nLIMIT 100";
}
