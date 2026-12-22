import { useEffect, useState } from "react";
import { Alert, Autocomplete, MenuItem, TextField } from "@mui/material";
import { fetchPostgresSources, fetchPostgresTables, type PostgresSourceTable } from "./api";

export function PostgresTablePicker({
  namespace,
  values,
  setValue,
}: {
  namespace: string;
  values: Record<string, string>;
  setValue: (name: string, value: string) => void;
}) {
  const [instances, setInstances] = useState<string[]>([]);
  const [tables, setTables] = useState<PostgresSourceTable[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const instance = values.sourceInstance ?? "";

  useEffect(() => {
    let current = true;
    fetchPostgresSources(namespace)
      .then((names) => current && setInstances(names))
      // The manual Secret fields still work without the list.
      .catch(() => current && setInstances([]));
    return () => {
      current = false;
    };
  }, [namespace]);

  const selectInstance = (name: string) => {
    setValue("sourceInstance", name);
    setValue("secretName", "");
    setValue("connectionKey", "uri");
    setValue("sourceSchema", "public");
    setValue("sourceTable", "");
  };

  useEffect(() => {
    setTables([]);
    setError("");
    if (!instance) return;
    let current = true;
    setLoading(true);
    fetchPostgresTables(namespace, instance)
      .then((source) => {
        if (!current) return;
        setTables(source.tables);
        setValue("secretName", source.secretName);
        setValue("connectionKey", source.connectionKey);
      })
      .catch((failure: unknown) => {
        if (current) setError(failure instanceof Error ? failure.message : String(failure));
      })
      .finally(() => current && setLoading(false));
    return () => {
      current = false;
    };
    // setValue is recreated on every render.
  }, [namespace, instance]);

  return (
    <>
      <TextField
        select
        label="PostgreSQL instance"
        value={instance}
        onChange={(event) => selectInstance(event.target.value)}
        SelectProps={{ displayEmpty: true }}
        InputLabelProps={{ shrink: true }}
      >
        <MenuItem value="">Other database (connection Secret)</MenuItem>
        {instances.map((name) => (
          <MenuItem key={name} value={name}>
            {name}
          </MenuItem>
        ))}
      </TextField>
      {error && <Alert severity="error">{error}</Alert>}
      {instance && (
        <Autocomplete
          options={tables}
          loading={loading}
          getOptionLabel={(table) => `${table.schema}.${table.table}`}
          isOptionEqualToValue={(a, b) => a.schema === b.schema && a.table === b.table}
          value={
            tables.find(
              (table) =>
                table.schema === values.sourceSchema && table.table === values.sourceTable,
            ) ?? null
          }
          onChange={(_, table) => {
            setValue("sourceSchema", table?.schema ?? "public");
            setValue("sourceTable", table?.table ?? "");
          }}
          renderInput={(params) => <TextField {...params} required label="Table" />}
        />
      )}
    </>
  );
}
