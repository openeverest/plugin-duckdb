import { useState } from "react";
import { Button, MenuItem, Stack, TextField } from "@mui/material";
import {
  deleteEndpoint,
  deleteJob,
  resizeEndpoint,
  runJobNow,
  setJobSuspended,
  type DuckDBEndpoint,
  type DuckDBJob,
} from "./api";

type Action = (action: () => Promise<void>) => Promise<void>;

function useAction(onChanged: () => void, onError: (message: string) => void): [boolean, Action] {
  const [busy, setBusy] = useState(false);
  const run: Action = async (action) => {
    setBusy(true);
    try {
      await action();
      onChanged();
    } catch (error) {
      onError(error instanceof Error ? error.message : String(error));
    } finally {
      setBusy(false);
    }
  };
  return [busy, run];
}

export function EndpointActions({
  endpoint,
  onChanged,
  onError,
}: {
  endpoint: DuckDBEndpoint;
  onChanged: () => void;
  onError: (message: string) => void;
}) {
  const [busy, run] = useAction(onChanged, onError);
  return (
    <Stack spacing={1}>
      <TextField
        select
        size="small"
        label="Resize workers"
        value=""
        disabled={busy}
        helperText="Restarts the endpoint."
        onChange={(event) => void run(() => resizeEndpoint(endpoint, event.target.value))}
      >
        <MenuItem value="small">Small: 0.5 CPU, 2 GiB</MenuItem>
        <MenuItem value="medium">Medium: 1 CPU, 4 GiB</MenuItem>
        <MenuItem value="large">Large: 2 CPU, 8 GiB</MenuItem>
      </TextField>
      <Button
        size="small"
        color="error"
        disabled={busy}
        onClick={() => {
          if (window.confirm(`Delete endpoint ${endpoint.name}? Its jobs stop running. Data is kept.`)) {
            void run(() => deleteEndpoint(endpoint));
          }
        }}
      >
        Delete endpoint
      </Button>
    </Stack>
  );
}

export function JobActions({
  job,
  onChanged,
  onError,
}: {
  job: DuckDBJob;
  onChanged: () => void;
  onError: (message: string) => void;
}) {
  const [busy, run] = useAction(onChanged, onError);
  const paused = job.phase === "Suspended";
  return (
    <Stack direction="row" justifyContent="flex-end">
      {job.schedule && (
        <>
          <Button size="small" disabled={busy || Boolean(job.activeRun)} onClick={() => void run(() => runJobNow(job))}>
            Run now
          </Button>
          <Button size="small" disabled={busy} onClick={() => void run(() => setJobSuspended(job, !paused))}>
            {paused ? "Resume" : "Pause"}
          </Button>
        </>
      )}
      <Button
        size="small"
        color="error"
        disabled={busy}
        onClick={() => {
          if (window.confirm(`Delete job ${job.name}? Its data is kept.`)) {
            void run(() => deleteJob(job));
          }
        }}
      >
        Delete
      </Button>
    </Stack>
  );
}
