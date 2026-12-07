import type { ReactElement, ReactNode } from "react";
import { useEffect, useMemo, useState } from "react";
import BarChartIcon from "@mui/icons-material/BarChart";
import ClearIcon from "@mui/icons-material/Clear";
import SearchIcon from "@mui/icons-material/Search";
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
  if (typeof value === "object") return JSON.stringify(value);
  return String(value);
}

function valueMatches(left: unknown, right: unknown): boolean {
  if (left === null || left === undefined) return right === null || right === undefined;
  if (right === null || right === undefined) return false;
  if (typeof left === "object" || typeof right === "object") {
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
    const numericValues = values.filter(
      (value): value is number => typeof value === "number" && Number.isFinite(value),
    );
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
      <Tabs
        value={selected.id}
        onChange={(_, value: ResultExplorerViewID) => onViewChange(value)}
        sx={{ px: 2, borderBottom: 1, borderColor: "divider" }}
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
