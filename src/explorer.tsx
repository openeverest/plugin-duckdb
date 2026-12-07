import { useCallback, useEffect, useMemo, useState } from "react";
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
  cancelQuery,
  createReadOnlyEndpoint,
  endpointKey,
  fetchColumns,
  fetchEndpoints,
  fetchInstances,
  fetchJobs,
  fetchPreview,
  fetchTables,
  instanceKey,
  runQuery,
  type ColumnRef,
  type DuckDBEndpoint,
  type DuckDBJob,
  type DuckLakeInstance,
  type QueryResult,
  type TableRef,
} from "./api";

const DEFAULT_SQL = "SELECT 1 AS value";

function tableKey(table: TableRef): string {
  return `${table.catalog}.${table.schema}.${table.name}`;
}

function cellValue(value: unknown): string {
  if (value === null || value === undefined) return "NULL";
  if (typeof value === "object") return JSON.stringify(value);
  return String(value);
}

export function DuckDBExplorer({
  initialInstanceKey,
}: {
  initialInstanceKey?: string;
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
  const [loading, setLoading] = useState(false);
  const [creating, setCreating] = useState(false);
  const [running, setRunning] = useState(false);
  const [activeQueryID, setActiveQueryID] = useState("");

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
    const next = instanceEndpoints[0];
    setSelectedEndpoint(next ? endpointKey(next) : "");
  }, [instanceEndpoints]);

  const loadCatalog = useCallback(async (nextEndpoint: DuckDBEndpoint | undefined) => {
    setTables([]);
    setColumns([]);
    setSelectedTable(undefined);
    if (!nextEndpoint || nextEndpoint.readyReplicas === 0) return;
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
  }, [endpoint]);

  const createEndpoint = async () => {
    if (!instance) return;
    setCreating(true);
    setError("");
    try {
      const created = await createReadOnlyEndpoint(instance);
      setEndpoints((current) => [
        ...current.filter((item) => endpointKey(item) !== endpointKey(created)),
        created,
      ]);
      setSelectedEndpoint(endpointKey(created));
      await refresh();
    } catch (createError) {
      setError(createError instanceof Error ? createError.message : String(createError));
    } finally {
      setCreating(false);
    }
  };

  const execute = async () => {
    if (!endpoint || !sql.trim()) return;
    const id = crypto.randomUUID();
    setActiveQueryID(id);
    setRunning(true);
    setError("");
    try {
      const executed = await runQuery(endpoint, sql, [], id);
      setResult(executed.query);
    } catch (queryError) {
      setError(queryError instanceof Error ? queryError.message : String(queryError));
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
                onClick={() => void createEndpoint()}
              >
                Create read-only endpoint
              </Button>
            )}
            {endpoint && (
              <Stack direction="row" spacing={1} useFlexGap flexWrap="wrap">
                <Chip
                  size="small"
                  color={endpoint.readyReplicas > 0 ? "success" : "warning"}
                  label={endpoint.readyReplicas > 0 ? "Ready" : "Starting"}
                />
                <Chip size="small" label={endpoint.accessMode} />
              </Stack>
            )}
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
          <Stack direction="row" spacing={1} justifyContent="space-between" mt={1.5}>
            <Typography variant="body2" color="text.secondary">
              {activeQueryID ? `Query ${activeQueryID}` : "Read-only endpoint"}
            </Typography>
            <Stack direction="row" spacing={1}>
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
              <Button
                variant="contained"
                startIcon={running ? <CircularProgress size={16} color="inherit" /> : <PlayArrowIcon />}
                disabled={!endpoint || endpoint.readyReplicas === 0 || running || !sql.trim()}
                onClick={() => void execute()}
              >
                Run
              </Button>
            </Stack>
          </Stack>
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
            <Typography variant="subtitle1">Import jobs</Typography>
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
                    <TableCell>Schedule</TableCell>
                    <TableCell>Phase</TableCell>
                    <TableCell align="right">Runs</TableCell>
                    <TableCell>Latest</TableCell>
                  </TableRow>
                </TableHead>
                <TableBody>
                  {jobs.map((job) => (
                    <TableRow key={job.name}>
                      <TableCell>{job.name}</TableCell>
                      <TableCell>{job.connector ?? "SQL"}</TableCell>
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
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </TableContainer>
          ) : (
            <Typography color="text.secondary" sx={{ p: 2 }}>
              No import jobs target this endpoint.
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
            <TableContainer sx={{ maxHeight: 460 }}>
              <Table size="small" stickyHeader>
                <TableHead>
                  <TableRow>
                    {result.columns.map((column) => (
                      <TableCell key={column}>{column}</TableCell>
                    ))}
                  </TableRow>
                </TableHead>
                <TableBody>
                  {result.rows.map((row, rowIndex) => (
                    <TableRow key={rowIndex}>
                      {result.columns.map((column) => (
                        <TableCell key={column} sx={{ maxWidth: 360 }}>
                          <Box component="span" sx={{ whiteSpace: "pre-wrap", wordBreak: "break-word" }}>
                            {cellValue(row[column])}
                          </Box>
                        </TableCell>
                      ))}
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </TableContainer>
          ) : (
            <Typography color="text.secondary" sx={{ p: 2 }}>
              Run a query or select a table to preview data.
            </Typography>
          )}
        </Paper>
      </Box>
    </Box>
  );
}
