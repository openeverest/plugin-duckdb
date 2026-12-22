import type { ReactNode } from "react";
import { useEffect, useMemo, useRef, useState } from "react";
import CloseIcon from "@mui/icons-material/Close";
import CloudUploadIcon from "@mui/icons-material/CloudUpload";
import StorageIcon from "@mui/icons-material/Storage";
import {
  Alert,
  Box,
  Button,
  Chip,
  CircularProgress,
  Divider,
  Drawer,
  FormControl,
  IconButton,
  InputLabel,
  LinearProgress,
  MenuItem,
  Select,
  Stack,
  TextField,
  ToggleButton,
  ToggleButtonGroup,
  Typography,
} from "@mui/material";
import type {
  DuckDBEndpoint,
  DuckDBJob,
  DuckLakeInstance,
  ImportConnector,
  ImportDestination,
} from "./api";
import { PostgresTablePicker } from "./postgres-picker";

const SQL_IDENTIFIER = /^[A-Za-z_][A-Za-z0-9_]*$/;

export interface ImportSourceFieldsProps {
  values: Record<string, string>;
  setValue: (name: string, value: string) => void;
  namespace?: string;
}

export interface ImportSourceAdapter {
  id: string;
  label: string;
  description: string;
  defaults: Record<string, string>;
  fields: (props: ImportSourceFieldsProps) => ReactNode;
  validate: (values: Record<string, string>) => string | undefined;
  buildConnector: (
    values: Record<string, string>,
    destination: ImportDestination,
  ) => ImportConnector;
}

export const IMPORT_SOURCE_ADAPTERS: ImportSourceAdapter[] = [
  {
    id: "Postgres",
    label: "PostgreSQL",
    description: "Copy a table from an existing PostgreSQL database.",
    defaults: {
      secretName: "",
      connectionKey: "uri",
      sourceSchema: "public",
      sourceTable: "",
      importMode: "full",
      watermarkColumn: "",
      tieBreakerColumn: "",
      tieBreakerType: "BigInt",
      checkpointKey: "",
      watermarkType: "BigInt",
      initialValue: "",
      initialTieBreakerValue: "",
      mergeColumns: "",
      maxRows: "100000",
    },
    fields: ({ values, setValue, namespace }) => (
      <Stack spacing={2}>
        {namespace && (
          <PostgresTablePicker namespace={namespace} values={values} setValue={setValue} />
        )}
        {!values.sourceInstance && (
          <>
            <TextField
              required
              label="Connection Secret"
              helperText="Kubernetes Secret in the lakehouse namespace"
              value={values.secretName ?? ""}
              onChange={(event) => setValue("secretName", event.target.value)}
            />
            <TextField
              required
              label="Secret key"
              value={values.connectionKey ?? "uri"}
              onChange={(event) => setValue("connectionKey", event.target.value)}
            />
            <Stack direction={{ xs: "column", sm: "row" }} spacing={2}>
              <TextField
                required
                fullWidth
                label="Source schema"
                value={values.sourceSchema ?? "public"}
                onChange={(event) => setValue("sourceSchema", event.target.value)}
              />
              <TextField
                required
                fullWidth
                label="Source table"
                value={values.sourceTable ?? ""}
                onChange={(event) => setValue("sourceTable", event.target.value)}
              />
            </Stack>
          </>
        )}
        <ToggleButtonGroup
          exclusive
          fullWidth
          size="small"
          value={values.importMode ?? "full"}
          onChange={(_, value: string | null) => value && setValue("importMode", value)}
          aria-label="PostgreSQL import mode"
        >
          <ToggleButton value="full">Full table</ToggleButton>
          <ToggleButton value="incremental">Incremental append</ToggleButton>
          <ToggleButton value="merge">Incremental merge</ToggleButton>
        </ToggleButtonGroup>
        {(values.importMode === "incremental" || values.importMode === "merge") && (
          <Stack spacing={2}>
            <Stack direction={{ xs: "column", sm: "row" }} spacing={2}>
              <TextField
                required
                fullWidth
                label="Watermark column"
                value={values.watermarkColumn ?? ""}
                onChange={(event) => setValue("watermarkColumn", event.target.value)}
              />
              <TextField
                required
                fullWidth
                label="Tie-breaker column"
                helperText="Unique deterministic key for equal watermarks"
                value={values.tieBreakerColumn ?? ""}
                onChange={(event) => setValue("tieBreakerColumn", event.target.value)}
              />
              <FormControl fullWidth>
                <InputLabel id="tie-breaker-type-label">Tie-breaker type</InputLabel>
                <Select
                  labelId="tie-breaker-type-label"
                  label="Tie-breaker type"
                  value={values.tieBreakerType ?? "BigInt"}
                  onChange={(event) => setValue("tieBreakerType", event.target.value)}
                >
                  <MenuItem value="BigInt">BigInt</MenuItem>
                  <MenuItem value="Timestamp">Timestamp</MenuItem>
                  <MenuItem value="String">String</MenuItem>
                </Select>
              </FormControl>
              <FormControl fullWidth>
                <InputLabel id="watermark-type-label">Watermark type</InputLabel>
                <Select
                  labelId="watermark-type-label"
                  label="Watermark type"
                  value={values.watermarkType ?? "BigInt"}
                  onChange={(event) => setValue("watermarkType", event.target.value)}
                >
                  <MenuItem value="BigInt">BigInt</MenuItem>
                  <MenuItem value="Timestamp">Timestamp</MenuItem>
                  <MenuItem value="String">String</MenuItem>
                </Select>
              </FormControl>
            </Stack>
            <TextField
              required
              label="Checkpoint key"
              helperText="Stable, unique key shared by every scheduled run"
              value={values.checkpointKey ?? ""}
              onChange={(event) => setValue("checkpointKey", event.target.value)}
            />
            {values.importMode === "merge" && (
              <TextField
                required
                label="Primary key columns"
                helperText="Comma-separated source columns; use the production primary key"
                value={values.mergeColumns ?? ""}
                onChange={(event) => setValue("mergeColumns", event.target.value)}
              />
            )}
            <Stack direction={{ xs: "column", sm: "row" }} spacing={2}>
              <TextField
                required
                fullWidth
                label="Initial value"
                helperText="Exclusive lower bound for the first run"
                value={values.initialValue ?? ""}
                onChange={(event) => setValue("initialValue", event.target.value)}
              />
              <TextField
                required
                fullWidth
                label="Initial tie-breaker"
                value={values.initialTieBreakerValue ?? ""}
                onChange={(event) => setValue("initialTieBreakerValue", event.target.value)}
              />
              <TextField
                required
                fullWidth
                type="number"
                label="Rows per run"
                inputProps={{ min: 1, max: 100000 }}
                value={values.maxRows ?? "100000"}
                onChange={(event) => setValue("maxRows", event.target.value)}
              />
            </Stack>
          </Stack>
        )}
      </Stack>
    ),
    validate: (values) => {
      if (!values.secretName?.trim()) return "Connection Secret is required.";
      if (!values.connectionKey?.trim()) return "Secret key is required.";
      if (!SQL_IDENTIFIER.test(values.sourceSchema ?? "")) return "Source schema is invalid.";
      if (!SQL_IDENTIFIER.test(values.sourceTable ?? "")) return "Source table is invalid.";
      if (values.importMode === "incremental" || values.importMode === "merge") {
        if (!SQL_IDENTIFIER.test(values.watermarkColumn ?? "")) return "Watermark column is invalid.";
        if (!SQL_IDENTIFIER.test(values.tieBreakerColumn ?? "")) return "Tie-breaker column is invalid.";
        if (!values.checkpointKey?.trim()) return "Checkpoint key is required.";
        if (!values.initialValue?.trim()) return "Initial watermark is required.";
        if (!values.initialTieBreakerValue?.trim()) return "Initial tie-breaker is required.";
        if (values.importMode === "merge") {
          const columns = (values.mergeColumns ?? "")
            .split(",")
            .map((column) => column.trim())
            .filter(Boolean);
          if (!columns.length || columns.length > 16 || columns.some((column) => !SQL_IDENTIFIER.test(column))) {
            return "Primary key columns are invalid.";
          }
          if (new Set(columns).size !== columns.length) return "Primary key columns must be unique.";
        }
        const maxRows = Number(values.maxRows);
        if (!Number.isInteger(maxRows) || maxRows < 1 || maxRows > 100000) {
          return "Rows per run must be between 1 and 100,000.";
        }
      }
      return undefined;
    },
    buildConnector: (values, destination) => ({
      type: "Postgres",
      secretRef: { name: values.secretName.trim() },
      postgres: {
        connectionKey: values.connectionKey.trim(),
        schema: values.sourceSchema.trim(),
        table: values.sourceTable.trim(),
        ...(values.importMode === "incremental" || values.importMode === "merge"
          ? {
              incremental: {
                watermarkColumn: values.watermarkColumn.trim(),
                tieBreakerColumn: values.tieBreakerColumn.trim(),
                tieBreakerType: values.tieBreakerType as "BigInt" | "Timestamp" | "String",
                checkpointKey: values.checkpointKey.trim(),
                watermarkType: values.watermarkType as
                  | "BigInt"
                  | "Timestamp"
                  | "String",
                initialValue: values.initialValue.trim(),
                initialTieBreakerValue: values.initialTieBreakerValue.trim(),
                ...(values.importMode === "merge"
                  ? {
                      mergeColumns: values.mergeColumns
                        .split(",")
                        .map((column) => column.trim())
                        .filter(Boolean),
                    }
                  : {}),
                maxRows: Number(values.maxRows),
              },
            }
          : {}),
      },
      destination:
        values.importMode === "incremental" || values.importMode === "merge"
          ? { ...destination, mode: values.importMode === "merge" ? "Merge" : "Append" }
          : destination,
    }),
  },
  {
    id: "Parquet",
    label: "Parquet / S3",
    description: "Read one or more Parquet files from HTTP or object storage.",
    defaults: {
      sourceKind: "uri",
      uri: "",
      secretName: "",
      uriKey: "uri",
      allowedHosts: "",
    },
    fields: ({ values, setValue }) => (
      <Stack spacing={2}>
        <ToggleButtonGroup
          exclusive
          fullWidth
          size="small"
          value={values.sourceKind ?? "uri"}
          onChange={(_, value: string | null) => value && setValue("sourceKind", value)}
          aria-label="Parquet source"
        >
          <ToggleButton value="uri">URL or path</ToggleButton>
          <ToggleButton value="secret">Secret</ToggleButton>
        </ToggleButtonGroup>
        {values.sourceKind === "secret" ? (
          <Stack direction={{ xs: "column", sm: "row" }} spacing={2}>
            <TextField
              required
              fullWidth
              label="Source Secret"
              value={values.secretName ?? ""}
              onChange={(event) => setValue("secretName", event.target.value)}
            />
            <TextField
              required
              fullWidth
              label="Secret key"
              value={values.uriKey ?? "uri"}
              onChange={(event) => setValue("uriKey", event.target.value)}
            />
          </Stack>
        ) : (
          <TextField
            required
            label="Parquet URI"
            placeholder="s3://bucket/path/*.parquet"
            helperText="Public S3/HTTP URI or a path visible to the DuckDB runtime"
            value={values.uri ?? ""}
            onChange={(event) => setValue("uri", event.target.value)}
          />
        )}
        <TextField
          label="Allowed HTTP hosts"
          helperText="Comma-separated; required for HTTP(S)"
          value={values.allowedHosts ?? ""}
          onChange={(event) => setValue("allowedHosts", event.target.value)}
        />
      </Stack>
    ),
    validate: (values) => {
      if (values.sourceKind === "secret") {
        if (!values.secretName?.trim()) return "Source Secret is required.";
        if (!values.uriKey?.trim()) return "Secret key is required.";
      } else if (!values.uri?.trim()) {
        return "Parquet URI is required.";
      }
      if (/^https?:\/\//i.test(values.uri ?? "") && !values.allowedHosts?.trim()) {
        return "Allowed HTTP hosts are required.";
      }
      return undefined;
    },
    buildConnector: (values, destination) =>
      values.sourceKind === "secret"
        ? {
            type: "Parquet",
            secretRef: { name: values.secretName.trim() },
            parquet: {
              uriKey: values.uriKey.trim(),
              ...(values.allowedHosts?.trim()
                ? { allowedHosts: values.allowedHosts.split(",").map((host) => host.trim()).filter(Boolean) }
                : {}),
            },
            destination,
          }
        : {
            type: "Parquet",
            parquet: {
              uri: values.uri.trim(),
              ...(values.allowedHosts?.trim()
                ? { allowedHosts: values.allowedHosts.split(",").map((host) => host.trim()).filter(Boolean) }
                : {}),
            },
            destination,
          },
  },
  ...(["CSV", "JSON"] as const).map((kind) => ({
    id: kind,
    label: kind,
    description:
      kind === "CSV"
        ? "Import a bounded CSV file from public HTTP or object storage."
        : "Import a bounded JSON array or newline-delimited document.",
    defaults: {
      sourceKind: "uri",
      uri: "",
      secretName: "",
      uriKey: "uri",
      delimiter: ",",
      jsonFormat: "auto",
      maxRows: "100000",
      allowedHosts: "",
    },
    fields: ({ values, setValue }: ImportSourceFieldsProps) => (
      <Stack spacing={2}>
        <ToggleButtonGroup
          exclusive
          fullWidth
          size="small"
          value={values.sourceKind ?? "uri"}
          onChange={(_, value: string | null) => value && setValue("sourceKind", value)}
          aria-label={`${kind} source`}
        >
          <ToggleButton value="uri">Public URL</ToggleButton>
          <ToggleButton value="secret">Secret</ToggleButton>
        </ToggleButtonGroup>
        {values.sourceKind === "secret" ? (
          <Stack direction={{ xs: "column", sm: "row" }} spacing={2}>
            <TextField
              required
              fullWidth
              label="Source Secret"
              value={values.secretName ?? ""}
              onChange={(event) => setValue("secretName", event.target.value)}
            />
            <TextField
              required
              fullWidth
              label="Secret key"
              value={values.uriKey ?? "uri"}
              onChange={(event) => setValue("uriKey", event.target.value)}
            />
          </Stack>
        ) : (
          <TextField
            required
            label={`${kind} URI`}
            placeholder={kind === "CSV" ? "https://data.example/events.csv" : "s3://bucket/events.json"}
            value={values.uri ?? ""}
            onChange={(event) => setValue("uri", event.target.value)}
          />
        )}
        {kind === "CSV" ? (
          <TextField
            required
            label="Delimiter"
            value={values.delimiter ?? ","}
            onChange={(event) => setValue("delimiter", event.target.value)}
          />
        ) : (
          <FormControl fullWidth>
            <InputLabel id={`json-format-${kind}`}>JSON format</InputLabel>
            <Select
              labelId={`json-format-${kind}`}
              label="JSON format"
              value={values.jsonFormat ?? "auto"}
              onChange={(event) => setValue("jsonFormat", event.target.value)}
            >
              <MenuItem value="auto">Auto</MenuItem>
              <MenuItem value="newline_delimited">Newline-delimited</MenuItem>
              <MenuItem value="array">Array</MenuItem>
            </Select>
          </FormControl>
        )}
        <TextField
          required
          type="number"
          label="Maximum rows"
          inputProps={{ min: 1, max: 1000000 }}
          value={values.maxRows ?? "100000"}
          onChange={(event) => setValue("maxRows", event.target.value)}
        />
        <TextField
          label="Allowed HTTP hosts"
          helperText="Comma-separated exact hosts; required for HTTP(S), unused for object storage"
          value={values.allowedHosts ?? ""}
          onChange={(event) => setValue("allowedHosts", event.target.value)}
        />
      </Stack>
    ),
    validate: (values: Record<string, string>) => {
      if (values.sourceKind === "secret") {
        if (!values.secretName?.trim()) return "Source Secret is required.";
        if (!values.uriKey?.trim()) return "Secret key is required.";
      } else if (!values.uri?.trim()) {
        return `${kind} URI is required.`;
      }
      if (kind === "CSV" && [...(values.delimiter ?? "")].length !== 1) {
        return "CSV delimiter must be one character.";
      }
      const maxRows = Number(values.maxRows);
      if (!Number.isInteger(maxRows) || maxRows < 1 || maxRows > 1000000) {
        return "Maximum rows must be between 1 and 1,000,000.";
      }
      if (/^https?:\/\//i.test(values.uri ?? "") && !values.allowedHosts?.trim()) {
        return "Allowed HTTP hosts are required.";
      }
      return undefined;
    },
    buildConnector: (values: Record<string, string>, destination: ImportDestination) => {
      const file = {
        ...(values.sourceKind === "secret"
          ? { uriKey: values.uriKey.trim() }
          : { uri: values.uri.trim() }),
        maxRows: Number(values.maxRows),
        ...(values.allowedHosts?.trim()
          ? { allowedHosts: values.allowedHosts.split(",").map((host) => host.trim()).filter(Boolean) }
          : {}),
        ...(kind === "CSV"
          ? { delimiter: values.delimiter, header: true }
          : { jsonFormat: values.jsonFormat as "auto" | "newline_delimited" | "array" }),
      };
      return {
        type: kind,
        ...(values.sourceKind === "secret"
          ? { secretRef: { name: values.secretName.trim() } }
          : {}),
        ...(kind === "CSV" ? { csv: file } : { json: file }),
        destination,
      } as ImportConnector;
    },
  })),
];

export function ImportJobProgress({ job }: { job: DuckDBJob }) {
  const phase = job.phase ?? "Pending";
  const isFinished = phase === "Succeeded" || phase === "Failed";
  const progress =
    phase === "Succeeded" ? 100 : phase === "Failed" ? 100 : phase === "Running" ? 65 : 20;

  return (
    <Stack spacing={2}>
      <Stack direction="row" spacing={1} alignItems="center" justifyContent="space-between">
        <Typography variant="h6">Importing data</Typography>
        <Chip
          label={phase}
          color={
            phase === "Succeeded"
              ? "success"
              : phase === "Failed"
                ? "error"
                : phase === "Running"
                  ? "primary"
                  : "default"
          }
        />
      </Stack>
      <LinearProgress
        variant={isFinished ? "determinate" : "indeterminate"}
        value={progress}
        color={phase === "Failed" ? "error" : phase === "Succeeded" ? "success" : "primary"}
      />
      <Typography color="text.secondary">
        Job <strong>{job.name}</strong> is{" "}
        {phase === "Succeeded"
          ? "complete. The imported table will open automatically."
          : phase === "Failed"
            ? "waiting for your attention."
            : "running against a dedicated write endpoint."}
      </Typography>
      {job.destination && (
        <Alert severity="info" icon={<StorageIcon />}>
          Destination: <strong>{job.destination.schema}.{job.destination.table}</strong> ·{" "}
          {job.destination.mode}
        </Alert>
      )}
      {job.progressKnown && (
        <Typography color="text.secondary">
          Processed {(job.rowsProcessed ?? 0).toLocaleString()} rows
          {job.bytesKnown ? ` · ${job.bytesProcessed?.toLocaleString() ?? 0} bytes` : " · bytes unavailable"}
        </Typography>
      )}
      {job.message && <Alert severity={phase === "Failed" ? "error" : "info"}>{job.message}</Alert>}
      {phase === "Succeeded" && (
        <Stack direction="row" spacing={1} alignItems="center" color="success.main">
          <CircularProgress size={18} color="inherit" />
          <Typography>Loading your data preview…</Typography>
        </Stack>
      )}
    </Stack>
  );
}

export function ImportDataDrawer({
  open,
  instance,
  writerEndpoint,
  activeJob,
  canImport,
  sourceAdapters = IMPORT_SOURCE_ADAPTERS,
  onClose,
  onCreate,
}: {
  open: boolean;
  instance?: DuckLakeInstance;
  writerEndpoint?: DuckDBEndpoint;
  activeJob?: DuckDBJob;
  canImport: boolean;
  sourceAdapters?: ImportSourceAdapter[];
  onClose: () => void;
  onCreate: (
    connector: ImportConnector,
    schedule: string,
  ) => Promise<DuckDBJob>;
}) {
  const [sourceID, setSourceID] = useState(sourceAdapters[0]!.id);
  const source = useMemo(
    () => sourceAdapters.find((adapter) => adapter.id === sourceID) ?? sourceAdapters[0]!,
    [sourceAdapters, sourceID],
  );
  const [values, setValues] = useState<Record<string, string>>({ ...source.defaults });
  const [destination, setDestination] = useState<ImportDestination>({
    schema: "lake",
    table: "",
    mode: "Create",
  });
  const [schedule, setSchedule] = useState("");
  const [error, setError] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const [createdJob, setCreatedJob] = useState<DuckDBJob>();
  const job = activeJob ?? createdJob;
  const scheduledCreate = destination.mode === "Create" && schedule.trim() !== "";

  useEffect(() => {
    setValues({ ...source.defaults });
    setError("");
  }, [source]);

  useEffect(() => {
    if (!open) {
      setCreatedJob(undefined);
      setError("");
    }
  }, [open]);

  useEffect(() => {
    if (values.importMode === "incremental" || values.importMode === "merge") {
      setDestination((current) => ({
        ...current,
        mode: values.importMode === "merge" ? "Merge" : "Append",
      }));
    }
  }, [values.importMode]);

  // Default the destination to the source table name until the user edits it.
  const suggestedTable = useRef("");
  useEffect(() => {
    const table = values.sourceTable ?? "";
    const previous = suggestedTable.current;
    suggestedTable.current = table;
    setDestination((current) =>
      current.table === previous ? { ...current, table } : current,
    );
  }, [values.sourceTable]);

  const selectSource = (id: string) => {
    setSourceID(id);
  };
  const setValue = (name: string, value: string) =>
    setValues((current) => ({ ...current, [name]: value }));

  const submit = async () => {
    const validationError =
      source.validate(values) ??
      (!SQL_IDENTIFIER.test(destination.schema)
        ? "Destination schema is invalid."
        : !SQL_IDENTIFIER.test(destination.table)
          ? "Destination table is invalid."
          : undefined);
    if (validationError) {
      setError(validationError);
      return;
    }
    setSubmitting(true);
    setError("");
    try {
      setCreatedJob(await onCreate(source.buildConnector(values, destination), schedule.trim()));
    } catch (submitError) {
      setError(submitError instanceof Error ? submitError.message : String(submitError));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <Drawer
      anchor="right"
      open={open}
      onClose={submitting ? undefined : onClose}
      PaperProps={{ sx: { width: { xs: "100%", sm: 520 }, p: 3 } }}
    >
      <Stack direction="row" justifyContent="space-between" alignItems="center">
        <Box>
          <Typography variant="h5">Import data</Typography>
          <Typography variant="body2" color="text.secondary">
            {instance ? `${instance.namespace}/${instance.name}` : "Choose a lakehouse first"}
          </Typography>
        </Box>
        <IconButton aria-label="Close import drawer" onClick={onClose} disabled={submitting}>
          <CloseIcon />
        </IconButton>
      </Stack>
      <Divider sx={{ my: 2 }} />

      {job ? (
        <ImportJobProgress job={job} />
      ) : (
        <Stack spacing={3}>
          {!canImport && (
            <Alert severity="warning">
              Your DuckDB grant does not allow imports. Ask a lakehouse administrator for write
              access.
            </Alert>
          )}
          <Alert severity="info" icon={<CloudUploadIcon />}>
            {writerEndpoint
              ? `Imports use ${writerEndpoint.name}; source credentials stay in Secrets.`
              : "A dedicated ReadWrite endpoint will be created for this import."}
          </Alert>
          {error && <Alert severity="error">{error}</Alert>}

          <Box>
            <Typography variant="subtitle1" gutterBottom>
              Data source
            </Typography>
            <FormControl fullWidth size="small">
              <InputLabel id="import-source-label">Source</InputLabel>
              <Select
                labelId="import-source-label"
                label="Source"
                value={sourceID}
                onChange={(event) =>
                  selectSource(event.target.value)
                }
              >
                {sourceAdapters.map((adapter) => (
                  <MenuItem key={adapter.id} value={adapter.id}>
                    {adapter.label}
                  </MenuItem>
                ))}
              </Select>
            </FormControl>
            <Typography variant="body2" color="text.secondary" mt={1}>
              {source.description}
            </Typography>
          </Box>
          {source.fields({ values, setValue, namespace: instance?.namespace })}

          <Divider />
          <Typography variant="subtitle1">Destination</Typography>
          <Stack direction={{ xs: "column", sm: "row" }} spacing={2}>
            <TextField
              required
              fullWidth
              label="Destination catalog or schema"
              helperText="Use lake for a DuckLake table"
              value={destination.schema}
              onChange={(event) =>
                setDestination((current) => ({ ...current, schema: event.target.value }))
              }
            />
            <TextField
              required
              fullWidth
              label="Table"
              value={destination.table}
              onChange={(event) =>
                setDestination((current) => ({ ...current, table: event.target.value }))
              }
            />
          </Stack>
          <FormControl fullWidth size="small">
            <InputLabel id="import-mode-label">Write mode</InputLabel>
            <Select
              labelId="import-mode-label"
              label="Write mode"
              value={destination.mode}
              onChange={(event) =>
                setDestination((current) => ({
                  ...current,
                  mode: event.target.value as ImportDestination["mode"],
                }))
              }
            >
              <MenuItem
                value="Create"
                disabled={
                  sourceID === "Postgres" &&
                  (values.importMode === "incremental" || values.importMode === "merge")
                }
              >
                Create new table
              </MenuItem>
              <MenuItem value="Append">Append to existing table</MenuItem>
              <MenuItem
                value="Merge"
                disabled={
                  sourceID !== "Postgres" || values.importMode !== "merge"
                }
              >
                Merge by primary key
              </MenuItem>
            </Select>
          </FormControl>
          <TextField
            label="Schedule (optional)"
            placeholder="0 2 * * *"
            error={scheduledCreate}
            helperText={
              scheduledCreate
                ? "A new table can only be created once. Choose Append to schedule this import."
                : "Five-field cron expression; leave empty for a one-time import"
            }
            value={schedule}
            onChange={(event) => setSchedule(event.target.value)}
          />

          <Button
            size="large"
            variant="contained"
            startIcon={
              submitting ? <CircularProgress size={18} color="inherit" /> : <CloudUploadIcon />
            }
            disabled={!instance || !canImport || submitting || scheduledCreate}
            onClick={() => void submit()}
          >
            {submitting ? "Starting import" : "Start import"}
          </Button>
        </Stack>
      )}
    </Drawer>
  );
}
