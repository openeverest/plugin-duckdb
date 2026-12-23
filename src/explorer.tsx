import { useCallback, useEffect, useMemo, useState } from "react";
import CloudUploadIcon from "@mui/icons-material/CloudUpload";
import HistoryIcon from "@mui/icons-material/History";
import PlayArrowIcon from "@mui/icons-material/PlayArrow";
import RefreshIcon from "@mui/icons-material/Refresh";
import StopIcon from "@mui/icons-material/Stop";
import StorageIcon from "@mui/icons-material/Storage";
import {
  Alert,
  Box,
  Button,
  Chip,
  CircularProgress,
  Divider,
  FormControlLabel,
  FormControl,
  IconButton,
  InputLabel,
  List,
  ListItemButton,
  ListItemText,
  ListSubheader,
  MenuItem,
  Paper,
  Select,
  Stack,
  Switch,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  TextField,
  Tooltip,
  Typography,
} from "@mui/material";
import {
  buildTableFilterSQL,
  cancelQuery,
  createImportJob,
  createReadOnlyEndpoint,
  createReadWriteEndpoint,
  createSQLJob,
  uploadTable,
  endpointKey,
  fetchColumns,
  fetchEndpoints,
  fetchInstances,
  fetchJobs,
  fetchPreview,
  fetchTables,
  instanceKey,
  runDuckLakeExplorer,
  runQuery,
  waitForEndpointReady,
  type ColumnRef,
  type DuckDBEndpoint,
  type DuckDBJob,
  type DuckLakeInstance,
  type ImportConnector,
  type QueryResult,
  type TableRef,
} from "./api";
import { ConnectButton } from "./connect";
import { CreateEndpointDialog } from "./endpoint-dialog";
import { endpointAcceptsQueries, endpointState } from "./endpoint-state";
import { EndpointActions, JobActions } from "./manage";
import {
  ImportDataDrawer,
  type ImportSourceAdapter,
} from "./import-drawer";
import {
  ResultExplorer,
  type ResultExplorerView,
  type ResultExplorerViewID,
} from "./result-explorer";
import {
  canExploreDuckLakeHistory,
  duckLakeExplorerSQL,
  redactSQL,
  type DuckLakeExplorerView,
} from "./result-utils";
import { ScheduleDialog } from "./schedule-dialog";
import { SetupWizard } from "./setup-wizard";
import { UploadDialog } from "./upload-dialog";

const DEFAULT_SQL = "SELECT 1 AS value";

function tableKey(table: TableRef): string {
  return `${table.catalog}.${table.schema}.${table.name}`;
}

export function DuckDBExplorer({
  initialInstanceKey,
  resultViews,
  importSourceAdapters,
}: {
  initialInstanceKey?: string;
  resultViews?: ResultExplorerView[];
  importSourceAdapters?: ImportSourceAdapter[];
}) {
  const [instances, setInstances] = useState<DuckLakeInstance[]>([]);
  const [endpoints, setEndpoints] = useState<DuckDBEndpoint[]>([]);
  const [selectedInstance, setSelectedInstance] = useState(initialInstanceKey ?? "");
  const [selectedEndpoint, setSelectedEndpoint] = useState("");
  const [tables, setTables] = useState<TableRef[]>([]);
  const [jobs, setJobs] = useState<DuckDBJob[]>([]);
  const [selectedTable, setSelectedTable] = useState<TableRef>();
  const [columns, setColumns] = useState<ColumnRef[]>([]);
  const [sql, setSQL] = useState(DEFAULT_SQL);
  const [result, setResult] = useState<QueryResult>();
  const [error, setError] = useState("");
  const [queryError, setQueryError] = useState("");
  const [loading, setLoading] = useState(true);
  const [creating, setCreating] = useState(false);
  const [createEndpointOpen, setCreateEndpointOpen] = useState(false);
  const [firstQuerySucceeded, setFirstQuerySucceeded] = useState(false);
  const [running, setRunning] = useState(false);
  const [activeQueryID, setActiveQueryID] = useState("");
  const [importOpen, setImportOpen] = useState(false);
  const [uploadOpen, setUploadOpen] = useState(false);
  const [resultView, setResultView] = useState<ResultExplorerViewID>("data");
  const [rememberQueries, setRememberQueries] = useState(false);
  const [queryHistory, setQueryHistory] = useState<Array<{
    id: string;
    at: string;
    status: "succeeded" | "failed";
    sql: string;
    rowCount?: number;
  }>>([]);
  const [trackedImport, setTrackedImport] = useState<{
    job: DuckDBJob;
    destination: DuckDBJob["destination"];
    endpointKey: string;
  }>();

  const endpoint = useMemo(
    () => endpoints.find((item) => endpointKey(item) === selectedEndpoint),
    [endpoints, selectedEndpoint],
  );
  const instance = useMemo(
    () => instances.find((item) => instanceKey(item) === selectedInstance),
    [instances, selectedInstance],
  );
  const instanceEndpoints = useMemo(
    () =>
      endpoints.filter(
        (item) =>
          item.k8sCluster === instance?.k8sCluster &&
          item.namespace === instance?.namespace &&
          item.instance === instance?.name,
      ),
    [endpoints, instance],
  );
  const writerEndpoint = useMemo(
    () => instanceEndpoints.find((item) => item.accessMode === "ReadWrite"),
    [instanceEndpoints],
  );
  const canImport = useMemo(
    () =>
      Boolean(
        instance?.grantedRoles?.some((role) => role === "readWrite" || role === "admin") ||
          instanceEndpoints.some((item) =>
            item.grantedRoles?.some((role) => role === "readWrite" || role === "admin"),
          ),
      ),
    [instance, instanceEndpoints],
  );
  const activeImportJob = useMemo(
    () =>
      trackedImport
        ? jobs.find((job) => job.name === trackedImport.job.name) ?? trackedImport.job
        : undefined,
    [jobs, trackedImport],
  );
  const canExploreHistory = Boolean(endpoint && canExploreDuckLakeHistory(endpoint));
  const selectedEndpointState = endpoint
    ? running && endpoint.activation?.state === "Sleeping"
      ? "Starting"
      : endpointState(endpoint)
    : undefined;
  const endpointUsable = endpoint ? endpointAcceptsQueries(endpoint) : false;

  const rememberQuery = (
    queryID: string,
    status: "succeeded" | "failed",
    rowCount?: number,
  ) => {
    if (!rememberQueries) return;
    setQueryHistory((current) => [
      {
        id: queryID,
        at: new Date().toLocaleTimeString(),
        status,
        sql: redactSQL(sql),
        rowCount,
      },
      ...current,
    ].slice(0, 12));
  };

  const refresh = useCallback(async () => {
    setLoading(true);
    setError("");
    try {
      const [nextInstances, nextEndpoints] = await Promise.all([
        fetchInstances(),
        fetchEndpoints(),
      ]);
      setInstances(nextInstances);
      setEndpoints(nextEndpoints);
      setSelectedInstance((current) => {
        if (current && nextInstances.some((item) => instanceKey(item) === current)) {
          return current;
        }
        return nextInstances[0] ? instanceKey(nextInstances[0]) : "";
      });
    } catch (refreshError) {
      setError(refreshError instanceof Error ? refreshError.message : String(refreshError));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  useEffect(() => {
    setSelectedEndpoint((current) => {
      if (instanceEndpoints.some((item) => endpointKey(item) === current)) return current;
      const next =
        instanceEndpoints.find((item) => item.accessMode === "ReadOnly") ??
        instanceEndpoints[0];
      return next ? endpointKey(next) : "";
    });
  }, [instanceEndpoints]);

  useEffect(() => {
    setFirstQuerySucceeded(false);
    setResult(undefined);
    setQueryError("");
  }, [selectedEndpoint]);

  const loadCatalog = useCallback(async (nextEndpoint: DuckDBEndpoint | undefined) => {
    setTables([]);
    setColumns([]);
    setSelectedTable(undefined);
    if (!nextEndpoint || !endpointAcceptsQueries(nextEndpoint)) return;
    setLoading(true);
    setError("");
    try {
      setTables(await fetchTables(nextEndpoint));
    } catch (catalogError) {
      setError(catalogError instanceof Error ? catalogError.message : String(catalogError));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void loadCatalog(endpoint);
  }, [endpoint, loadCatalog]);

  // Bumped after a manage action so the job list reloads without waiting for the poll.
  const [jobsVersion, setJobsVersion] = useState(0);
  const [scheduleOpen, setScheduleOpen] = useState(false);

  useEffect(() => {
    let canceled = false;
    const loadJobs = async () => {
      if (!endpoint) {
        if (!canceled) setJobs([]);
        return;
      }
      try {
        const nextJobs = await fetchJobs(endpoint);
        if (!canceled) setJobs(nextJobs);
      } catch (jobError) {
        if (!canceled) {
          setError(jobError instanceof Error ? jobError.message : String(jobError));
        }
      }
    };
    void loadJobs();
    const interval = window.setInterval(() => void loadJobs(), 10_000);
    return () => {
      canceled = true;
      window.clearInterval(interval);
    };
  }, [endpoint, jobsVersion]);

  const createWriter = async () => {
    if (!instance) return;
    setCreating(true);
    setError("");
    try {
      const writer = await createReadWriteEndpoint(instance);
      await waitForEndpointReady(writer);
      await refresh();
      setSelectedEndpoint(endpointKey(writer));
    } catch (createError) {
      setError(createError instanceof Error ? createError.message : String(createError));
    } finally {
      setCreating(false);
    }
  };

  const createEndpoint = async (
    autoscaling?: DuckDBEndpoint["autoscaling"],
  ) => {
    if (!instance) return;
    setCreating(true);
    setError("");
    try {
      const created = await createReadOnlyEndpoint(instance, autoscaling);
      setEndpoints((current) => [
        ...current.filter((item) => endpointKey(item) !== endpointKey(created)),
        created,
      ]);
      setSelectedEndpoint(endpointKey(created));
      setCreateEndpointOpen(false);
      await refresh();
    } catch (createError) {
      setError(createError instanceof Error ? createError.message : String(createError));
    } finally {
      setCreating(false);
    }
  };

  const execute = async (statement = sql) => {
    if (!endpoint || !statement.trim()) return;
    if (statement !== sql) setSQL(statement);
    const id = crypto.randomUUID();
    setActiveQueryID(id);
    setRunning(true);
    setError("");
    setQueryError("");
    try {
      const executed = await runQuery(endpoint, statement, [], id);
      setResult(executed.query);
      setFirstQuerySucceeded(true);
      rememberQuery(id, "succeeded", executed.query.rowCount);
      setSelectedTable(undefined);
      setColumns([]);
      setResultView("data");
    } catch (failure) {
      // Kept apart from `error`, which the refresh below clears.
      setQueryError(failure instanceof Error ? failure.message : String(failure));
      setResult(undefined);
      rememberQuery(id, "failed");
    } finally {
      setRunning(false);
      setActiveQueryID("");
      void refresh();
    }
  };

  const exploreDuckLake = async (view: DuckLakeExplorerView) => {
    if (!endpoint || !canExploreHistory) return;
    const id = crypto.randomUUID();
    const reviewedSQL = duckLakeExplorerSQL(view);
    setActiveQueryID(id);
    setRunning(true);
    setError("");
    setSQL(reviewedSQL);
    try {
      const executed = await runDuckLakeExplorer(endpoint, view, id);
      setResult(executed.query);
      setSelectedTable(undefined);
      setColumns([]);
      setResultView("data");
      if (rememberQueries) {
        setQueryHistory((current) => [
          {
            id,
            at: new Date().toLocaleTimeString(),
            status: "succeeded" as const,
            sql: reviewedSQL,
            rowCount: executed.query.rowCount,
          },
          ...current,
        ].slice(0, 12));
      }
    } catch (queryError) {
      setError(queryError instanceof Error ? queryError.message : String(queryError));
      if (rememberQueries) {
        setQueryHistory((current) => [
          {
            id,
            at: new Date().toLocaleTimeString(),
            status: "failed" as const,
            sql: reviewedSQL,
          },
          ...current,
        ].slice(0, 12));
      }
    } finally {
      setRunning(false);
      setActiveQueryID("");
    }
  };

  const cancel = async () => {
    if (!endpoint || !activeQueryID) return;
    try {
      await cancelQuery(endpoint, activeQueryID);
    } catch (cancelError) {
      setError(cancelError instanceof Error ? cancelError.message : String(cancelError));
    }
  };

  const selectTable = async (table: TableRef) => {
    if (!endpoint) return;
    setSelectedTable(table);
    setLoading(true);
    setError("");
    try {
      const nextColumns = await fetchColumns(endpoint, table);
      const preview = await fetchPreview(endpoint, table);
      setColumns(nextColumns);
      setResult(preview.query);
      setSQL(preview.sql);
      setResultView("data");
    } catch (tableError) {
      setError(tableError instanceof Error ? tableError.message : String(tableError));
    } finally {
      setLoading(false);
    }
  };

  const groupedTables = useMemo(() => {
    const grouped = new Map<string, TableRef[]>();
    for (const table of tables) {
      const group = `${table.catalog}.${table.schema}`;
      grouped.set(group, [...(grouped.get(group) ?? []), table]);
    }
    return [...grouped.entries()];
  }, [tables]);

  // Returns a ready write endpoint, creating one if the lakehouse has none.
  const readyWriter = async (): Promise<DuckDBEndpoint> => {
    if (!instance || !canImport) throw new Error("A write-enabled DuckDB grant is required.");
    let target = writerEndpoint;
    if (!target) {
      const createdTarget = await createReadWriteEndpoint(instance);
      target = createdTarget;
      setEndpoints((current) => [
        ...current.filter((item) => endpointKey(item) !== endpointKey(createdTarget)),
        createdTarget,
      ]);
    }
    const readyTarget = await waitForEndpointReady(target);
    setEndpoints((current) => [
      ...current.filter((item) => endpointKey(item) !== endpointKey(readyTarget)),
      readyTarget,
    ]);
    return readyTarget;
  };

  const uploadFile = async (file: File, table: string, format: string) => {
    const target = await readyWriter();
    await uploadTable(target, table, format, file);
    setSelectedEndpoint(endpointKey(target));
    setSQL(`SELECT * FROM lake."${table}" LIMIT 100`);
    setTables(await fetchTables(target));
  };

  const createImport = async (
    connector: ImportConnector,
    schedule: string,
  ): Promise<DuckDBJob> => {
    const target = await readyWriter();
    const job = await createImportJob({
      namespace: target.namespace,
      endpoint: target.name,
      connector,
      schedule: schedule || undefined,
    });
    setSelectedEndpoint(endpointKey(target));
    setJobs((current) => [...current.filter((item) => item.name !== job.name), job]);
    setTrackedImport({
      job,
      destination: job.destination ?? connector.destination,
      endpointKey: endpointKey(target),
    });
    return job;
  };

  const revealImportedTable = useCallback(
    async (tracked: NonNullable<typeof trackedImport>) => {
      const target = endpoints.find((item) => endpointKey(item) === tracked.endpointKey);
      const destination = tracked.destination;
      if (!target || !destination) {
        setError("The import finished, but its destination metadata is unavailable.");
        return;
      }
      setLoading(true);
      setError("");
      try {
        const nextTables = await fetchTables(target);
        setTables(nextTables);
        const imported = nextTables.find(
          (table) =>
            table.name === destination.table &&
            (table.schema === destination.schema || table.catalog === destination.schema),
        );
        if (!imported) {
          throw new Error(
            `Import succeeded, but ${destination.schema}.${destination.table} is not visible yet.`,
          );
        }
        setSelectedTable(imported);
        setColumns(await fetchColumns(target, imported));
        const preview = await fetchPreview(target, imported);
        setResult(preview.query);
        setSQL(preview.sql);
        setResultView("profile");
        setImportOpen(false);
        setTrackedImport(undefined);
      } catch (importedTableError) {
        setError(
          importedTableError instanceof Error
            ? importedTableError.message
            : String(importedTableError),
        );
      } finally {
        setLoading(false);
      }
    },
    [endpoints],
  );

  useEffect(() => {
    if (trackedImport && activeImportJob?.phase === "Succeeded") {
      void revealImportedTable(trackedImport);
    }
  }, [activeImportJob?.phase, revealImportedTable, trackedImport]);

  const closeImport = () => {
    setImportOpen(false);
    if (activeImportJob?.phase === "Failed" || activeImportJob?.phase === "Succeeded") {
      setTrackedImport(undefined);
    }
  };

  if (!loading && instances.length === 0) {
    return <SetupWizard onReady={refresh} />;
  }

  return (
    <Box sx={{ height: "100%", minHeight: 640, display: "flex", gap: 2, p: 2 }}>
      <Paper variant="outlined" sx={{ width: 300, flexShrink: 0, overflow: "auto" }}>
        <Box sx={{ p: 2 }}>
          <Stack spacing={1.5}>
            <Typography variant="h6">DuckLake Explorer</Typography>
            <FormControl fullWidth size="small">
              <InputLabel id="lakehouse-label">Lakehouse</InputLabel>
              <Select
                labelId="lakehouse-label"
                label="Lakehouse"
                value={selectedInstance}
                onChange={(event) => setSelectedInstance(event.target.value)}
              >
                {instances.map((item) => (
                  <MenuItem key={instanceKey(item)} value={instanceKey(item)}>
                    {item.namespace}/{item.name}
                  </MenuItem>
                ))}
              </Select>
            </FormControl>
            {instanceEndpoints.length > 1 && (
              <FormControl fullWidth size="small">
                <InputLabel id="endpoint-label">Compute endpoint</InputLabel>
                <Select
                  labelId="endpoint-label"
                  label="Compute endpoint"
                  value={selectedEndpoint}
                  onChange={(event) => setSelectedEndpoint(event.target.value)}
                >
                  {instanceEndpoints.map((item) => (
                    <MenuItem key={endpointKey(item)} value={endpointKey(item)}>
                      {item.name}
                    </MenuItem>
                  ))}
                </Select>
              </FormControl>
            )}
            {instance && instanceEndpoints.length === 0 && (
              <Button
                variant="contained"
                startIcon={<StorageIcon />}
                disabled={creating}
                onClick={() => setCreateEndpointOpen(true)}
              >
                Create read-only endpoint
              </Button>
            )}
            {endpoint && (
              <Stack direction="row" spacing={1} useFlexGap flexWrap="wrap">
                <Chip
                  size="small"
                  color={
                    selectedEndpointState === "Ready"
                      ? "success"
                      : selectedEndpointState === "Sleeping"
                        ? "info"
                        : selectedEndpointState === "Unavailable"
                          ? "error"
                          : "warning"
                  }
                  label={selectedEndpointState}
                />
                <Chip size="small" label={endpoint.accessMode} />
              </Stack>
            )}
            {endpoint && <ConnectButton endpoint={endpoint} />}
            {instance && canImport && !writerEndpoint && (
              <Button size="small" variant="outlined" disabled={creating} onClick={() => void createWriter()}>
                Create write endpoint
              </Button>
            )}
            {endpoint?.grantedRoles?.includes("admin") && (
              <EndpointActions endpoint={endpoint} onChanged={() => void refresh()} onError={setError} />
            )}
            {canExploreHistory && (
              <Alert severity="info">
                DuckLake metadata is available through reviewed, bounded read-only queries.
                <Stack spacing={1} mt={1}>
                  <Button
                    size="small"
                    variant="outlined"
                    startIcon={<HistoryIcon />}
                    disabled={loading || running}
                    onClick={() => void exploreDuckLake("snapshots")}
                  >
                    Snapshot history
                  </Button>
                  <Button
                    size="small"
                    variant="outlined"
                    startIcon={<StorageIcon />}
                    disabled={loading || running}
                    onClick={() => void exploreDuckLake("tables")}
                  >
                    Table inventory
                  </Button>
                </Stack>
              </Alert>
            )}
            <Button
              variant="contained"
              startIcon={<CloudUploadIcon />}
              disabled={!instance}
              onClick={() => setImportOpen(true)}
            >
              Import data
            </Button>
            <Button
              variant="outlined"
              disabled={!instance || !canImport}
              onClick={() => setUploadOpen(true)}
            >
              Upload file
            </Button>
          </Stack>
        </Box>
        <Divider />
        <List dense subheader={<ListSubheader>Catalog</ListSubheader>}>
          {groupedTables.map(([group, groupTables]) => (
            <Box key={group}>
              <ListSubheader sx={{ lineHeight: 3 }}>{group}</ListSubheader>
              {groupTables.map((table) => (
                <ListItemButton
                  key={tableKey(table)}
                  selected={selectedTable ? tableKey(selectedTable) === tableKey(table) : false}
                  onClick={() => void selectTable(table)}
                >
                  <ListItemText
                    primary={table.name}
                    secondary={table.type}
                    primaryTypographyProps={{ noWrap: true }}
                  />
                </ListItemButton>
              ))}
            </Box>
          ))}
          {!loading && endpoint && groupedTables.length === 0 && (
            <Typography color="text.secondary" sx={{ p: 2 }}>
              No user tables found.
            </Typography>
          )}
        </List>
      </Paper>

      <Box sx={{ minWidth: 0, flex: 1, display: "flex", flexDirection: "column", gap: 2 }}>
        {error && <Alert severity="error">{error}</Alert>}
        {queryError && (
          <Alert severity="error" sx={{ whiteSpace: "pre-wrap" }}>{queryError}</Alert>
        )}
        <Paper variant="outlined" sx={{ p: 2 }}>
          <Stack direction="row" alignItems="center" justifyContent="space-between" mb={1}>
            <Typography variant="subtitle1">SQL</Typography>
            <Tooltip title="Refresh catalog">
              <span>
                <IconButton
                  size="small"
                  disabled={!endpoint || loading || running}
                  onClick={() => void loadCatalog(endpoint)}
                >
                  <RefreshIcon />
                </IconButton>
              </span>
            </Tooltip>
          </Stack>
          <TextField
            fullWidth
            multiline
            minRows={5}
            maxRows={14}
            value={sql}
            onChange={(event) => setSQL(event.target.value)}
            inputProps={{
              style: { fontFamily: "ui-monospace, monospace", fontSize: 13 },
              "aria-label": "DuckDB SQL",
            }}
          />
          {firstQuerySucceeded && (
            <Alert severity="success" sx={{ mt: 1.5 }}>
              First query completed.
            </Alert>
          )}
          <Stack direction="row" spacing={1} justifyContent="space-between" mt={1.5}>
            <Typography variant="body2" color="text.secondary">
              {activeQueryID
                ? `Query ${activeQueryID}`
                : endpoint?.accessMode === "ReadWrite"
                  ? "Write-capable endpoint"
                  : "Read-only endpoint"}
            </Typography>
            <Stack direction="row" spacing={1}>
              {!result && (
                <Button
                  variant="outlined"
                  startIcon={<PlayArrowIcon />}
                  disabled={!endpointUsable || running}
                  onClick={() => void execute(DEFAULT_SQL)}
                >
                  Run sample query
                </Button>
              )}
              {running && (
                <Button
                  color="warning"
                  variant="outlined"
                  startIcon={<StopIcon />}
                  onClick={() => void cancel()}
                >
                  Cancel
                </Button>
              )}
              {canImport && (
                <Tooltip title={endpoint?.accessMode === "ReadWrite" ? "" : "Select a write endpoint to schedule SQL"}>
                  <span>
                    <Button
                      variant="outlined"
                      disabled={endpoint?.accessMode !== "ReadWrite" || !sql.trim()}
                      onClick={() => setScheduleOpen(true)}
                    >
                      Schedule
                    </Button>
                  </span>
                </Tooltip>
              )}
              <Button
                variant="contained"
                startIcon={running ? <CircularProgress size={16} color="inherit" /> : <PlayArrowIcon />}
                disabled={!endpoint || !endpointUsable || running || !sql.trim()}
                onClick={() => void execute()}
              >
                {endpoint?.activation?.state === "Sleeping" ? "Wake and run" : "Run"}
              </Button>
            </Stack>
          </Stack>
        </Paper>

        <Paper variant="outlined" sx={{ p: 2 }}>
          <Stack direction={{ xs: "column", sm: "row" }} justifyContent="space-between" gap={1}>
            <Box>
              <Typography variant="subtitle1">Session query worksheets</Typography>
              <Typography variant="body2" color="text.secondary">
                Off by default. Redacted statements stay in this browser session only and are not
                authoritative query or audit records.
              </Typography>
            </Box>
            <FormControlLabel
              control={
                <Switch
                  checked={rememberQueries}
                  onChange={(event) => {
                    setRememberQueries(event.target.checked);
                    if (!event.target.checked) setQueryHistory([]);
                  }}
                />
              }
              label="Remember redacted queries"
            />
          </Stack>
          {rememberQueries && (
            <Stack spacing={1} mt={1.5}>
              <Stack direction="row" justifyContent="space-between" alignItems="center">
                <Typography variant="body2" color="text.secondary">
                  {queryHistory.length} session worksheet{queryHistory.length === 1 ? "" : "s"}
                </Typography>
                <Button
                  size="small"
                  disabled={queryHistory.length === 0}
                  onClick={() => setQueryHistory([])}
                >
                  Clear
                </Button>
              </Stack>
              {queryHistory.map((entry) => (
                <Paper key={entry.id} variant="outlined" sx={{ p: 1.5 }}>
                  <Stack direction="row" justifyContent="space-between" gap={1}>
                    <Typography variant="caption">
                      {entry.at} · {entry.status}
                      {entry.rowCount === undefined ? "" : ` · ${entry.rowCount} rows`}
                    </Typography>
                    <Button size="small" onClick={() => setSQL(entry.sql)}>
                      Load redacted worksheet
                    </Button>
                  </Stack>
                  <Box
                    component="pre"
                    sx={{ m: 0, mt: 1, whiteSpace: "pre-wrap", wordBreak: "break-word" }}
                  >
                    {entry.sql}
                  </Box>
                </Paper>
              ))}
              {queryHistory.length === 0 && (
                <Typography color="text.secondary" variant="body2">
                  Run a query to add a redacted worksheet.
                </Typography>
              )}
            </Stack>
          )}
        </Paper>

        {selectedTable && (
          <Paper variant="outlined" sx={{ overflow: "hidden" }}>
            <Box sx={{ px: 2, py: 1.5 }}>
              <Typography variant="subtitle1">
                {selectedTable.catalog}.{selectedTable.schema}.{selectedTable.name}
              </Typography>
            </Box>
            <Divider />
            <TableContainer sx={{ maxHeight: 190 }}>
              <Table size="small" stickyHeader>
                <TableHead>
                  <TableRow>
                    <TableCell>#</TableCell>
                    <TableCell>Column</TableCell>
                    <TableCell>Type</TableCell>
                    <TableCell>Nullable</TableCell>
                  </TableRow>
                </TableHead>
                <TableBody>
                  {columns.map((column) => (
                    <TableRow key={column.ordinal}>
                      <TableCell>{column.ordinal}</TableCell>
                      <TableCell>{column.name}</TableCell>
                      <TableCell>{column.type}</TableCell>
                      <TableCell>{column.nullable ? "yes" : "no"}</TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </TableContainer>
          </Paper>
        )}

        <Paper variant="outlined" sx={{ overflow: "hidden" }}>
          <Box sx={{ px: 2, py: 1.5, display: "flex", justifyContent: "space-between" }}>
            <Typography variant="subtitle1">Jobs</Typography>
            <Typography variant="body2" color="text.secondary">
              {jobs.length} job{jobs.length === 1 ? "" : "s"}
            </Typography>
          </Box>
          <Divider />
          {jobs.length > 0 ? (
            <TableContainer sx={{ maxHeight: 240 }}>
              <Table size="small" stickyHeader>
                <TableHead>
                  <TableRow>
                    <TableCell>Job</TableCell>
                    <TableCell>Source</TableCell>
                    <TableCell>Destination</TableCell>
                    <TableCell>Schedule</TableCell>
                    <TableCell>Phase</TableCell>
                    <TableCell align="right">Runs</TableCell>
                    <TableCell>Latest</TableCell>
                    <TableCell />
                  </TableRow>
                </TableHead>
                <TableBody>
                  {jobs.map((job) => (
                    <TableRow key={job.name}>
                      <TableCell>{job.name}</TableCell>
                      <TableCell>{job.connector ?? "SQL"}</TableCell>
                      <TableCell>
                        {job.destination
                          ? `${job.destination.schema}.${job.destination.table}`
                          : "—"}
                      </TableCell>
                      <TableCell>{job.schedule ?? "One shot"}</TableCell>
                      <TableCell>
                        <Chip
                          size="small"
                          label={job.phase ?? "Pending"}
                          color={
                            job.phase === "Succeeded"
                              ? "success"
                              : job.phase === "Failed"
                                ? "error"
                                : job.phase === "Running"
                                  ? "primary"
                                  : "default"
                          }
                        />
                        {job.phase === "Failed" && job.message && (
                          <Typography variant="caption" color="error" display="block" sx={{ maxWidth: 320 }}>
                            {job.message}
                          </Typography>
                        )}
                      </TableCell>
                      <TableCell align="right">
                        {job.succeededRuns}/{job.runCount}
                        {job.failedRuns ? ` (${job.failedRuns} failed)` : ""}
                      </TableCell>
                      <TableCell>
                        <Tooltip title={job.message ?? job.lastRun ?? ""}>
                          <span>{job.lastCompletionTime ?? job.lastStartTime ?? job.message ?? "Waiting"}</span>
                        </Tooltip>
                      </TableCell>
                      <TableCell align="right">
                        {canImport && (
                          <JobActions
                            job={job}
                            onChanged={() => setJobsVersion((version) => version + 1)}
                            onError={setError}
                          />
                        )}
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </TableContainer>
          ) : (
            <Typography color="text.secondary" sx={{ p: 2 }}>
              No jobs run on this endpoint.
            </Typography>
          )}
        </Paper>

        <Paper variant="outlined" sx={{ minHeight: 180, flex: 1, overflow: "hidden" }}>
          <Box sx={{ px: 2, py: 1.5, display: "flex", justifyContent: "space-between" }}>
            <Typography variant="subtitle1">Results</Typography>
            {result && (
              <Typography variant="body2" color="text.secondary">
                {result.rowCount} row{result.rowCount === 1 ? "" : "s"}
                {result.truncated ? " · truncated" : ""}
              </Typography>
            )}
          </Box>
          <Divider />
          {result ? (
            <ResultExplorer
              result={result}
              columns={columns}
              activeView={resultView}
              onViewChange={setResultView}
              onGenerateFilter={
                selectedTable
                  ? (column, value) => setSQL(buildTableFilterSQL(selectedTable, column, value))
                  : undefined
              }
              views={resultViews}
            />
          ) : (
            <Typography color="text.secondary" sx={{ p: 2 }}>
              Run a query or select a table to preview data.
            </Typography>
          )}
        </Paper>
      </Box>
      <ImportDataDrawer
        open={importOpen}
        instance={instance}
        writerEndpoint={writerEndpoint}
        activeJob={activeImportJob}
        canImport={canImport}
        sourceAdapters={importSourceAdapters}
        onClose={closeImport}
        onCreate={createImport}
      />
      <UploadDialog open={uploadOpen} onClose={() => setUploadOpen(false)} onUpload={uploadFile} />
      <ScheduleDialog
        open={scheduleOpen}
        sql={sql}
        onClose={() => setScheduleOpen(false)}
        onSchedule={async (name, schedule) => {
          if (!endpoint) return;
          await createSQLJob(endpoint, { name, schedule, sql });
          setJobsVersion((version) => version + 1);
        }}
      />
      <CreateEndpointDialog
        open={createEndpointOpen}
        creating={creating}
        onClose={() => setCreateEndpointOpen(false)}
        onCreate={createEndpoint}
      />
    </Box>
  );
}
