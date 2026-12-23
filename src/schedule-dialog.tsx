import { useState } from "react";
import {
  Alert,
  Box,
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  Stack,
  TextField,
  Typography,
} from "@mui/material";

export function ScheduleDialog({
  open,
  sql,
  onClose,
  onSchedule,
}: {
  open: boolean;
  sql: string;
  onClose: () => void;
  onSchedule: (name: string, schedule: string) => Promise<void>;
}) {
  const [name, setName] = useState("");
  const [schedule, setSchedule] = useState("0 2 * * *");
  const [error, setError] = useState("");
  const [saving, setSaving] = useState(false);

  const close = () => {
    if (saving) return;
    setName("");
    setError("");
    onClose();
  };

  const submit = async () => {
    if (!/^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/.test(name)) {
      return setError("Use lowercase letters, numbers and dashes for the name.");
    }
    setSaving(true);
    setError("");
    try {
      await onSchedule(name, schedule.trim());
      setName("");
      onClose();
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : String(failure));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog open={open} onClose={close} fullWidth maxWidth="sm">
      <DialogTitle>Schedule this SQL</DialogTitle>
      <DialogContent>
        <Stack spacing={2} pt={1}>
          {error && <Alert severity="error">{error}</Alert>}
          <Box
            component="pre"
            sx={{ m: 0, maxHeight: 160, overflow: "auto", whiteSpace: "pre-wrap", fontSize: 13 }}
          >
            {sql}
          </Box>
          <TextField label="Job name" value={name} onChange={(event) => setName(event.target.value)} />
          <TextField
            label="Schedule (cron)"
            value={schedule}
            onChange={(event) => setSchedule(event.target.value)}
            helperText="Minute, hour, day, month, weekday. 0 2 * * * is daily at 02:00, usually UTC."
          />
          <Typography variant="body2" color="text.secondary">
            One statement per job. To rebuild a summary table each run, use CREATE OR REPLACE TABLE.
          </Typography>
        </Stack>
      </DialogContent>
      <DialogActions>
        <Button onClick={close} disabled={saving}>
          Cancel
        </Button>
        <Button variant="contained" onClick={() => void submit()} disabled={saving || !name || !schedule.trim()}>
          Schedule
        </Button>
      </DialogActions>
    </Dialog>
  );
}
