import type { ReactElement, ReactNode } from "react";
import { useEffect, useMemo, useState } from "react";
import BarChartIcon from "@mui/icons-material/BarChart";
import ClearIcon from "@mui/icons-material/Clear";
import DownloadIcon from "@mui/icons-material/Download";
import SearchIcon from "@mui/icons-material/Search";
import ShowChartIcon from "@mui/icons-material/ShowChart";
import TableRowsIcon from "@mui/icons-material/TableRows";
import {
  Alert,
  Box,
  Button,
  Card,
  CardContent,
  Chip,
  IconButton,
  InputAdornment,
  LinearProgress,
  MenuItem,
  Stack,
  Tab,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  TableSortLabel,
  Tabs,
  TextField,
  Typography,
} from "@mui/material";
import type { ColumnRef, QueryResult } from "./api";
import {
  finiteNumericValue,
  isExactDuckDBNumber,
  resultEncodedBytes,
  resultToCSV,
  resultToJSON,
} from "./result-utils";

export type ResultExplorerViewID = string;

export interface ResultSampleFilter {
  column: string;
  value: unknown;
  label: string;
}

export interface ResultExplorerContext {
  result: QueryResult;
  columns?: ColumnRef[];
  sampleFilter?: ResultSampleFilter;
  onSampleFilter: (column: string, value: unknown) => void;
  clearSampleFilter: () => void;
  canGenerateFilter: boolean;
}

export interface ResultExplorerView {
  id: ResultExplorerViewID;
  label: string;
  icon: ReactElement;
  render: (context: ResultExplorerContext) => ReactNode;
}

function displayCell(value: unknown): string {
  if (value === null || value === undefined) return "NULL";
  if (isExactDuckDBNumber(value)) return value.value;
  if (typeof value === "object") return JSON.stringify(value);
  return String(value);
}

function valueMatches(left: unknown, right: unknown): boolean {
  if (left === null || left === undefined) return right === null || right === undefined;
  if (right === null || right === undefined) return false;
  if (typeof left === "object" || typeof right === "object") {
    if (isExactDuckDBNumber(left) && isExactDuckDBNumber(right)) {
      return left.value === right.value;
    }
    return JSON.stringify(left) === JSON.stringify(right);
  }
  return left === right;
}

function compareValues(left: unknown, right: unknown): number {
  if (left === null || left === undefined) return 1;
  if (right === null || right === undefined) return -1;
  if (typeof left === "number" && typeof right === "number") return left - right;
  return displayCell(left).localeCompare(displayCell(right), undefined, {
    numeric: true,
    sensitivity: "base",
  });
}

function ResultGrid({
  result,
  sampleFilter,
  clearSampleFilter,
}: ResultExplorerContext) {
  const [search, setSearch] = useState("");
  const [sort, setSort] = useState<{ column: string; direction: "asc" | "desc" }>();
  const visibleRows = useMemo(() => {
    let rows = result.rows;
    if (sampleFilter) {
      rows = rows.filter((row) =>
        valueMatches(row[sampleFilter.column], sampleFilter.value),
      );
    }
    const needle = search.trim().toLocaleLowerCase();
    if (needle) {
      rows = rows.filter((row) =>
        result.columns.some((column) =>
          displayCell(row[column]).toLocaleLowerCase().includes(needle),
        ),
      );
    }
    if (sort) {
      rows = [...rows].sort((left, right) => {
        const compared = compareValues(left[sort.column], right[sort.column]);
        return sort.direction === "asc" ? compared : -compared;
      });
    }
    return rows;
  }, [result, sampleFilter, search, sort]);

  const toggleSort = (column: string) =>
    setSort((current) => ({
      column,
      direction:
        current?.column === column && current.direction === "asc" ? "desc" : "asc",
    }));

  return (
    <>
      <Stack direction={{ xs: "column", sm: "row" }} spacing={1} sx={{ p: 2 }}>
        <TextField
          fullWidth
          size="small"
          label="Search rows"
          value={search}
          onChange={(event) => setSearch(event.target.value)}
          InputProps={{
            startAdornment: (
              <InputAdornment position="start">
                <SearchIcon fontSize="small" />
              </InputAdornment>
            ),
            endAdornment: search ? (
              <InputAdornment position="end">
                <IconButton size="small" aria-label="Clear row search" onClick={() => setSearch("")}>
                  <ClearIcon fontSize="small" />
                </IconButton>
              </InputAdornment>
            ) : undefined,
          }}
        />
        {sampleFilter && (
          <Chip
            label={`${sampleFilter.column}: ${sampleFilter.label}`}
            onDelete={clearSampleFilter}
            color="primary"
            variant="outlined"
          />
        )}
      </Stack>
      <TableContainer sx={{ maxHeight: 410 }}>
        <Table size="small" stickyHeader>
          <TableHead>
            <TableRow>
              {result.columns.map((column) => (
                <TableCell key={column} sortDirection={sort?.column === column ? sort.direction : false}>
                  <TableSortLabel
                    active={sort?.column === column}
                    direction={sort?.column === column ? sort.direction : "asc"}
                    onClick={() => toggleSort(column)}
                  >
                    {column}
                  </TableSortLabel>
                </TableCell>
              ))}
            </TableRow>
          </TableHead>
          <TableBody>
            {visibleRows.map((row, rowIndex) => (
              <TableRow key={rowIndex}>
                {result.columns.map((column) => (
                  <TableCell key={column} sx={{ maxWidth: 360 }}>
                    <Box component="span" sx={{ whiteSpace: "pre-wrap", wordBreak: "break-word" }}>
                      {displayCell(row[column])}
                    </Box>
                  </TableCell>
                ))}
              </TableRow>
            ))}
            {visibleRows.length === 0 && (
              <TableRow>
                <TableCell colSpan={Math.max(result.columns.length, 1)}>
                  <Typography color="text.secondary">No rows match this view.</Typography>
                </TableCell>
              </TableRow>
            )}
          </TableBody>
        </Table>
      </TableContainer>
      <Typography variant="caption" color="text.secondary" sx={{ display: "block", px: 2, py: 1 }}>
        Showing {visibleRows.length} of {result.rowCount} returned rows
        {result.truncated ? "; query result was truncated" : ""}
      </Typography>
    </>
  );
}

interface ColumnProfile {
  name: string;
  type: string;
  values: unknown[];
  nonNull: number;
  nulls: number;
  distinct: number;
  min?: string;
  max?: string;
  numericValues: number[];
}

function profileResult(result: QueryResult, schema?: ColumnRef[]): ColumnProfile[] {
  return result.columns.map((name) => {
    const allValues = result.rows.map((row) => row[name]);
    const values = allValues.filter((value) => value !== null && value !== undefined);
    const strings = values.map(displayCell);
    const numericValues = values.flatMap((value) => {
      const numeric = finiteNumericValue(value);
      return numeric === undefined ? [] : [numeric];
    });
    const numericRange = numericValues.reduce<{ min: number; max: number } | undefined>(
      (range, value) => ({
        min: range ? Math.min(range.min, value) : value,
        max: range ? Math.max(range.max, value) : value,
      }),
      undefined,
    );
    const stringRange = strings.reduce<{ min: string; max: string } | undefined>(
      (range, value) => ({
        min: range && range.min < value ? range.min : value,
        max: range && range.max > value ? range.max : value,
      }),
      undefined,
    );
    return {
      name,
      type:
        schema?.find((column) => column.name === name)?.type ??
        (typeof values[0] === "number" ? "number" : "value"),
      values: allValues,
      nonNull: values.length,
      nulls: allValues.length - values.length,
      distinct: new Set(strings).size,
      min: numericRange !== undefined ? String(numericRange.min) : stringRange?.min,
      max: numericRange !== undefined ? String(numericRange.max) : stringRange?.max,
      numericValues,
    };
  });
}

interface DistributionItem {
  label: string;
  count: number;
  value?: unknown;
  filterable: boolean;
}

function frequencyDistribution(profile: ColumnProfile): DistributionItem[] {
  const frequencies = new Map<string, { count: number; value: unknown }>();
  for (const value of profile.values) {
    const label = displayCell(value);
    const existing = frequencies.get(label);
    frequencies.set(label, { count: (existing?.count ?? 0) + 1, value });
  }
  return [...frequencies.entries()]
    .sort((left, right) => right[1].count - left[1].count || left[0].localeCompare(right[0]))
    .slice(0, 8)
    .map(([label, item]) => ({ label, ...item, filterable: true }));
}

function numericHistogram(profile: ColumnProfile): DistributionItem[] | undefined {
  if (
    profile.numericValues.length === 0 ||
    profile.numericValues.length < 2 ||
    new Set(profile.numericValues).size <= 8
  ) {
    return undefined;
  }
  const minimum = profile.numericValues.reduce((current, value) => Math.min(current, value));
  const maximum = profile.numericValues.reduce((current, value) => Math.max(current, value));
  if (minimum === maximum) return undefined;
  const bucketCount = Math.min(6, profile.numericValues.length);
  const width = (maximum - minimum) / bucketCount;
  const buckets = Array.from({ length: bucketCount }, (_, index) => ({
    label: `${(minimum + index * width).toLocaleString()}–${(
      minimum +
      (index + 1) * width
    ).toLocaleString()}`,
    count: 0,
    filterable: false,
  }));
  for (const value of profile.numericValues) {
    const index = Math.min(Math.floor((value - minimum) / width), bucketCount - 1);
    buckets[index].count += 1;
  }
  return buckets;
}

function DistributionChart({
  profile,
  onSampleFilter,
}: {
  profile: ColumnProfile;
  onSampleFilter: (column: string, value: unknown) => void;
}) {
  const histogram = numericHistogram(profile);
  const items = histogram ?? frequencyDistribution(profile);
  const maximum = Math.max(...items.map((item) => item.count), 1);
  return (
    <Stack spacing={1.25}>
      <Stack direction="row" justifyContent="space-between" alignItems="center">
        <Typography variant="subtitle1">{profile.name}</Typography>
        <Chip
          size="small"
          label={histogram ? `${histogram.length}-bucket histogram` : "Top values"}
        />
      </Stack>
      {items.map((item) => (
        <Box key={item.label}>
          <Stack direction="row" spacing={1} alignItems="center">
            <Box sx={{ minWidth: 0, flex: 1 }}>
              <Stack direction="row" justifyContent="space-between" spacing={1}>
                <Typography variant="body2" noWrap>
                  {item.label}
                </Typography>
                <Typography variant="body2" color="text.secondary">
                  {item.count}
                </Typography>
              </Stack>
              <LinearProgress variant="determinate" value={(item.count / maximum) * 100} />
            </Box>
            {item.filterable && (
              <Button
                size="small"
                onClick={() => onSampleFilter(profile.name, item.value)}
                aria-label={`Filter by ${profile.name} equals ${item.label}`}
              >
                Filter
              </Button>
            )}
          </Stack>
        </Box>
      ))}
    </Stack>
  );
}

function downloadResult(result: QueryResult, format: "csv" | "json") {
  const content = format === "csv" ? resultToCSV(result) : resultToJSON(result);
  const blob = new Blob([content], {
    type: format === "csv" ? "text/csv;charset=utf-8" : "application/json;charset=utf-8",
  });
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement("a");
  const safeID = result.queryId.replace(/[^A-Za-z0-9_-]/g, "-") || "duckdb-result";
  anchor.href = url;
  anchor.download = `${safeID}.${format}`;
  document.body.append(anchor);
  anchor.click();
  anchor.remove();
  URL.revokeObjectURL(url);
}

function ResultDownloads({ result }: { result: QueryResult }) {
  return (
    <Stack direction="row" spacing={1}>
      <Button size="small" startIcon={<DownloadIcon />} onClick={() => downloadResult(result, "csv")}>
        CSV
      </Button>
      <Button size="small" startIcon={<DownloadIcon />} onClick={() => downloadResult(result, "json")}>
        JSON
      </Button>
    </Stack>
  );
}

type ChartKind = "bar" | "histogram" | "line" | "scatter";

interface ChartPoint {
  label: string;
  x: number;
  y: number;
}

function Plot({
  title,
  points,
  bars,
}: {
  title: string;
  points?: ChartPoint[];
  bars?: { label: string; value: number }[];
}) {
  const width = 640;
  const height = 280;
  const left = 48;
  const right = 16;
  const top = 18;
  const bottom = 42;
  const plotWidth = width - left - right;
  const plotHeight = height - top - bottom;
  if (bars) {
    const max = Math.max(...bars.map((bar) => bar.value), 1);
    const barWidth = plotWidth / Math.max(bars.length, 1);
    return (
      <>
        <svg
          viewBox={`0 0 ${width} ${height}`}
          width="100%"
          role="img"
          aria-label={title}
        >
          <title>{title}</title>
          <line x1={left} x2={left} y1={top} y2={height - bottom} stroke="currentColor" />
          <line x1={left} x2={width - right} y1={height - bottom} y2={height - bottom} stroke="currentColor" />
          {bars.map((bar, index) => {
            const barHeight = (bar.value / max) * plotHeight;
            return (
              <g key={`${bar.label}-${index}`}>
                <rect
                  x={left + index * barWidth + 3}
                  y={height - bottom - barHeight}
                  width={Math.max(barWidth - 6, 1)}
                  height={barHeight}
                  fill="rgb(25, 118, 210)"
                  rx={2}
                >
                  <title>{`${bar.label}: ${bar.value}`}</title>
                </rect>
                <text
                  x={left + (index + 0.5) * barWidth}
                  y={height - bottom + 14}
                  textAnchor="middle"
                  fontSize="10"
                >
                  {bar.label.length > 10 ? `${bar.label.slice(0, 9)}…` : bar.label}
                </text>
              </g>
            );
          })}
        </svg>
        <Typography variant="caption" color="text.secondary">
          {bars.map((bar) => `${bar.label}: ${bar.value}`).join(" · ")}
        </Typography>
      </>
    );
  }

  if (!points?.length) {
    return <Alert severity="info">Select columns with numeric values to draw this chart.</Alert>;
  }
  const minX = Math.min(...points.map((point) => point.x));
  const maxX = Math.max(...points.map((point) => point.x));
  const minY = Math.min(...points.map((point) => point.y));
  const maxY = Math.max(...points.map((point) => point.y));
  const x = (value: number) => left + ((value - minX) / (maxX - minX || 1)) * plotWidth;
  const y = (value: number) =>
    height - bottom - ((value - minY) / (maxY - minY || 1)) * plotHeight;
  const path = points
    .map((point, index) => `${index === 0 ? "M" : "L"} ${x(point.x)} ${y(point.y)}`)
    .join(" ");
  return (
    <>
      <svg viewBox={`0 0 ${width} ${height}`} width="100%" role="img" aria-label={title}>
        <title>{title}</title>
        <line x1={left} x2={left} y1={top} y2={height - bottom} stroke="currentColor" />
        <line x1={left} x2={width - right} y1={height - bottom} y2={height - bottom} stroke="currentColor" />
        {title.startsWith("Line") && (
          <path d={path} fill="none" stroke="rgb(25, 118, 210)" strokeWidth={2} />
        )}
        {points.map((point, index) => (
          <circle key={`${point.label}-${index}`} cx={x(point.x)} cy={y(point.y)} r={4} fill="rgb(25, 118, 210)">
            <title>{`${point.label}: ${point.x}, ${point.y}`}</title>
          </circle>
        ))}
      </svg>
      <Typography variant="caption" color="text.secondary">
        X range {minX}–{maxX}; Y range {minY}–{maxY}; {points.length} bounded rows plotted.
      </Typography>
    </>
  );
}

function ResultVisualizations({ result, columns }: ResultExplorerContext) {
  const profiles = useMemo(() => profileResult(result, columns), [result, columns]);
  const numeric = profiles.filter((profile) => profile.numericValues.length > 0);
  // Aggregated results are usually "label, number": chart the number per label.
  const category = profiles
    .filter((profile) => profile.numericValues.length === 0)
    .sort((left, right) => right.distinct - left.distinct)[0];
  const barValueColumns = numeric.filter((profile) => profile.numericValues.every((value) => value >= 0));
  const [kind, setKind] = useState<ChartKind>(!category && numeric.length >= 2 ? "line" : "bar");
  const [xColumn, setXColumn] = useState(category?.name ?? numeric[0]?.name ?? "");
  const [yColumn, setYColumn] = useState(numeric[1]?.name ?? numeric[0]?.name ?? "");
  const [barValue, setBarValue] = useState(category ? (barValueColumns[0]?.name ?? "") : "");
  const barColumn = barValueColumns.some((profile) => profile.name === barValue) ? barValue : "";
  const xProfile = profiles.find((profile) => profile.name === xColumn);
  const availableKinds: ChartKind[] = [
    "bar",
    ...(xProfile?.numericValues.length ? (["histogram"] as ChartKind[]) : []),
    ...(numeric.length >= 2 ? (["line", "scatter"] as ChartKind[]) : []),
  ];
  useEffect(() => {
    if (!profiles.some((profile) => profile.name === xColumn)) {
      setXColumn(profiles[0]?.name ?? "");
    }
    if (!profiles.some((profile) => profile.name === yColumn)) {
      setYColumn(numeric[0]?.name ?? "");
    }
  }, [numeric, profiles, xColumn, yColumn]);
  useEffect(() => {
    if (!availableKinds.includes(kind)) setKind(availableKinds[0] ?? "bar");
  }, [availableKinds, kind]);

  let chart;
  if (kind === "bar" && barColumn) {
    chart = (
      <Plot
        title={`${barColumn} by ${xColumn}`}
        bars={result.rows.slice(0, 10).map((row) => ({
          label: displayCell(row[xColumn]),
          value: finiteNumericValue(row[barColumn]) ?? 0,
        }))}
      />
    );
  } else if (kind === "bar" || kind === "histogram") {
    const items =
      (kind === "histogram" && xProfile ? numericHistogram(xProfile) : undefined) ??
      (xProfile ? frequencyDistribution(xProfile) : []);
    chart = (
      <Plot
        title={`${kind === "histogram" ? "Histogram" : "Bar"} of ${xColumn}`}
        bars={items.slice(0, 10).map((item) => ({ label: item.label, value: item.count }))}
      />
    );
  } else {
    const points = result.rows.flatMap((row, index) => {
      const x = finiteNumericValue(row[xColumn]);
      const y = finiteNumericValue(row[yColumn]);
      return x !== undefined && y !== undefined
        ? [{ label: `Row ${index + 1}`, x, y }]
        : [];
    });
    chart = <Plot title={`${kind === "line" ? "Line" : "Scatter"} chart: ${xColumn} by ${yColumn}`} points={points} />;
  }

  return (
    <Stack spacing={2} sx={{ p: 2 }}>
      <Alert severity="info">
        Charts use only the {result.rows.length} bounded rows already returned. They never issue
        an aggregate, profile, or sampling query.
      </Alert>
      <Stack direction={{ xs: "column", sm: "row" }} spacing={1.5}>
        <TextField
          select
          size="small"
          label="Chart"
          value={kind}
          onChange={(event) => {
            const next = event.target.value as ChartKind;
            setKind(next);
            if (
              (next === "line" || next === "scatter") &&
              !numeric.some((profile) => profile.name === xColumn)
            ) {
              setXColumn(numeric[0]?.name ?? "");
            }
          }}
          sx={{ minWidth: 150 }}
        >
          {availableKinds.map((item) => (
            <MenuItem key={item} value={item}>{item[0].toUpperCase() + item.slice(1)}</MenuItem>
          ))}
        </TextField>
        <TextField
          select
          size="small"
          label={kind === "line" || kind === "scatter" ? "X column" : "Column"}
          value={xColumn}
          onChange={(event) => setXColumn(event.target.value)}
          sx={{ minWidth: 180 }}
        >
          {(kind === "line" || kind === "scatter" ? numeric : profiles).map((profile) => (
            <MenuItem key={profile.name} value={profile.name}>{profile.name}</MenuItem>
          ))}
        </TextField>
        {kind === "bar" && (
          <TextField
            select
            size="small"
            label="Value"
            value={barColumn}
            onChange={(event) => setBarValue(event.target.value)}
            SelectProps={{ displayEmpty: true }}
            InputLabelProps={{ shrink: true }}
            sx={{ minWidth: 180 }}
          >
            <MenuItem value="">Row count</MenuItem>
            {barValueColumns.map((profile) => (
              <MenuItem key={profile.name} value={profile.name}>{profile.name}</MenuItem>
            ))}
          </TextField>
        )}
        {(kind === "line" || kind === "scatter") && (
          <TextField
            select
            size="small"
            label="Y column"
            value={yColumn}
            onChange={(event) => setYColumn(event.target.value)}
            sx={{ minWidth: 180 }}
          >
            {numeric.map((profile) => (
              <MenuItem key={profile.name} value={profile.name}>{profile.name}</MenuItem>
            ))}
          </TextField>
        )}
      </Stack>
      <Box sx={{ maxWidth: 760, width: "100%" }}>{chart}</Box>
    </Stack>
  );
}

function ResultProfile({
  result,
  columns,
  sampleFilter,
  onSampleFilter,
  clearSampleFilter,
  canGenerateFilter,
}: ResultExplorerContext) {
  const profiles = useMemo(() => profileResult(result, columns), [result, columns]);
  const [selectedColumn, setSelectedColumn] = useState(profiles[0]?.name);
  useEffect(() => {
    if (!profiles.some((profile) => profile.name === selectedColumn)) {
      setSelectedColumn(profiles[0]?.name);
    }
  }, [profiles, selectedColumn]);
  const selected = profiles.find((profile) => profile.name === selectedColumn);
  const nullCells = profiles.reduce((total, profile) => total + profile.nulls, 0);
  const totalCells = result.rows.length * result.columns.length;
  const filled = totalCells === 0 ? 0 : ((totalCells - nullCells) / totalCells) * 100;

  return (
    <Stack spacing={2} sx={{ p: 2, maxHeight: 460, overflow: "auto" }}>
      <Stack direction={{ xs: "column", sm: "row" }} spacing={2}>
        <Card variant="outlined" sx={{ minWidth: 150, flex: 1 }}>
          <CardContent>
            <Typography color="text.secondary" variant="body2">
              Sample rows
            </Typography>
            <Typography variant="h5">{result.rowCount}</Typography>
          </CardContent>
        </Card>
        <Card variant="outlined" sx={{ minWidth: 150, flex: 1 }}>
          <CardContent>
            <Typography color="text.secondary" variant="body2">
              Columns
            </Typography>
            <Typography variant="h5">{result.columns.length}</Typography>
          </CardContent>
        </Card>
        <Card variant="outlined" sx={{ minWidth: 150, flex: 1 }}>
          <CardContent>
            <Typography color="text.secondary" variant="body2">
              Populated cells
            </Typography>
            <Typography variant="h5">{Math.round(filled)}%</Typography>
          </CardContent>
        </Card>
      </Stack>

      <Alert severity="info">
        Profiles and filters use only the bounded rows returned by this query; no hidden query is
        run. {canGenerateFilter ? "A selected value also updates the SQL editor." : ""}
      </Alert>
      {sampleFilter && (
        <Chip
          label={`${sampleFilter.column}: ${sampleFilter.label}`}
          onDelete={clearSampleFilter}
          color="primary"
        />
      )}

      <Stack direction={{ xs: "column", md: "row" }} spacing={2}>
        <TableContainer sx={{ flex: 1, minWidth: 0 }}>
          <Table size="small">
            <TableHead>
              <TableRow>
                <TableCell>Column</TableCell>
                <TableCell>Type</TableCell>
                <TableCell>Completeness</TableCell>
                <TableCell align="right">Distinct</TableCell>
                <TableCell>Range</TableCell>
              </TableRow>
            </TableHead>
            <TableBody>
              {profiles.map((profile) => {
                const completeness =
                  result.rows.length === 0 ? 0 : (profile.nonNull / result.rows.length) * 100;
                return (
                  <TableRow
                    hover
                    selected={profile.name === selectedColumn}
                    key={profile.name}
                    onClick={() => setSelectedColumn(profile.name)}
                    sx={{ cursor: "pointer" }}
                  >
                    <TableCell>{profile.name}</TableCell>
                    <TableCell>
                      <Chip size="small" label={profile.type} variant="outlined" />
                    </TableCell>
                    <TableCell sx={{ minWidth: 130 }}>
                      <Typography variant="caption">{Math.round(completeness)}% non-null</Typography>
                      <LinearProgress variant="determinate" value={completeness} />
                    </TableCell>
                    <TableCell align="right">{profile.distinct}</TableCell>
                    <TableCell>
                      {profile.min === undefined ? (
                        <Typography color="text.secondary">No values</Typography>
                      ) : (
                        `${profile.min} → ${profile.max}`
                      )}
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        </TableContainer>
        {selected && (
          <Card variant="outlined" sx={{ width: { xs: "100%", md: 280 }, flexShrink: 0 }}>
            <CardContent>
              <DistributionChart profile={selected} onSampleFilter={onSampleFilter} />
            </CardContent>
          </Card>
        )}
      </Stack>
    </Stack>
  );
}

export const DEFAULT_RESULT_EXPLORER_VIEWS: ResultExplorerView[] = [
  {
    id: "data",
    label: "Data",
    icon: <TableRowsIcon />,
    render: (context) => <ResultGrid {...context} />,
  },
  {
    id: "profile",
    label: "Column Explorer",
    icon: <BarChartIcon />,
    render: (context) => <ResultProfile {...context} />,
  },
  {
    id: "visualize",
    label: "Visualize",
    icon: <ShowChartIcon />,
    render: (context) => <ResultVisualizations {...context} />,
  },
];

export function ResultExplorer({
  result,
  columns,
  activeView,
  onViewChange,
  onGenerateFilter,
  views = DEFAULT_RESULT_EXPLORER_VIEWS,
}: {
  result: QueryResult;
  columns?: ColumnRef[];
  activeView: ResultExplorerViewID;
  onViewChange: (view: ResultExplorerViewID) => void;
  onGenerateFilter?: (column: string, value: unknown) => void;
  views?: ResultExplorerView[];
}) {
  const [sampleFilter, setSampleFilter] = useState<ResultSampleFilter>();
  useEffect(() => setSampleFilter(undefined), [result.queryId]);
  const selected = views.find((view) => view.id === activeView) ?? views[0];
  const applySampleFilter = (column: string, value: unknown) => {
    setSampleFilter({ column, value, label: displayCell(value) });
    onGenerateFilter?.(column, value);
  };
  return (
    <>
      {result.truncated && (
        <Alert severity="warning" sx={{ m: 2, mb: 0 }}>
          This is a truncated sample. Only the {result.rowCount} rows returned by the endpoint are
          available for search, profiling, visualization, or export; it is not the full result set.
        </Alert>
      )}
      {!result.truncated &&
        (result.rowCount >= 500 || resultEncodedBytes(result) >= 1_000_000) && (
        <Alert severity="info" sx={{ m: 2, mb: 0 }}>
          This bounded result is relatively large. Browser operations and exports may be slower.
        </Alert>
      )}
      <Stack
        direction={{ xs: "column", md: "row" }}
        alignItems={{ xs: "stretch", md: "center" }}
        justifyContent="space-between"
        sx={{ borderBottom: 1, borderColor: "divider", pl: 2, pr: 1 }}
      >
        <Tabs
          value={selected.id}
          onChange={(_, value: ResultExplorerViewID) => onViewChange(value)}
          variant="scrollable"
          scrollButtons="auto"
        >
          {views.map((view) => (
            <Tab
              key={view.id}
              value={view.id}
              icon={view.icon}
              iconPosition="start"
              label={view.label}
            />
          ))}
        </Tabs>
        <ResultDownloads result={result} />
      </Stack>
      {selected.render({
        result,
        columns,
        sampleFilter,
        onSampleFilter: applySampleFilter,
        clearSampleFilter: () => setSampleFilter(undefined),
        canGenerateFilter: Boolean(onGenerateFilter),
      })}
    </>
  );
}
