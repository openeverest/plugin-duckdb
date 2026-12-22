import { useState } from "react";
import {
  Alert,
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  Stack,
  TextField,
  Typography,
} from "@mui/material";

const FORMATS: Record<string, string> = {
  csv: "csv",
  json: "json",
  jsonl: "json",
  ndjson: "json",
  parquet: "parquet",
};
const MAX_BYTES = 100 * 1024 * 1024;

export function fileFormat(name: string): string | undefined {
  return FORMATS[name.split(".").pop()?.toLowerCase() ?? ""];
}

export function suggestedTableName(fileName: string): string {
  const name = fileName.replace(/\.[^.]*$/, "").replace(/[^A-Za-z0-9_]+/g, "_");
  return /^[0-9]/.test(name) ? `t_${name}` : name;
}

export function UploadDialog({
  open,
  onClose,
  onUpload,
}: {
  open: boolean;
  onClose: () => void;
  onUpload: (file: File, table: string, format: string) => Promise<void>;
}) {
  const [file, setFile] = useState<File>();
  const [table, setTable] = useState("");
  const [error, setError] = useState("");
  const [uploading, setUploading] = useState(false);

  const close = () => {
    if (uploading) return;
    setFile(undefined);
    setTable("");
    setError("");
    onClose();
  };

  const submit = async () => {
    const format = file && fileFormat(file.name);
    if (!file || !format) return setError("Choose a CSV, JSON or Parquet file.");
    if (file.size > MAX_BYTES) return setError("Files can be at most 100 MiB.");
    if (!/^[A-Za-z_][A-Za-z0-9_]*$/.test(table)) return setError("Table name is invalid.");
    setUploading(true);
    setError("");
    try {
      await onUpload(file, table, format);
      setFile(undefined);
      setTable("");
      onClose();
    } catch (failure) {
      setError(failure instanceof Error ? failure.message : String(failure));
    } finally {
      setUploading(false);
    }
  };

  return (
    <Dialog open={open} onClose={close} fullWidth maxWidth="xs">
      <DialogTitle>Upload a file</DialogTitle>
      <DialogContent>
        <Stack spacing={2} pt={1}>
          {error && <Alert severity="error">{error}</Alert>}
          <Button variant="outlined" component="label" disabled={uploading}>
            {file ? file.name : "Choose CSV, JSON or Parquet"}
            <input
              hidden
              type="file"
              accept=".csv,.json,.jsonl,.ndjson,.parquet"
              onChange={(event) => {
                const chosen = event.target.files?.[0];
                setFile(chosen);
                if (chosen) setTable(suggestedTableName(chosen.name));
                setError("");
              }}
            />
          </Button>
          <TextField label="New table name" value={table} onChange={(e) => setTable(e.target.value)} />
          <Typography variant="body2" color="text.secondary">
            Up to 100 MiB. Larger files: import them from object storage.
          </Typography>
        </Stack>
      </DialogContent>
      <DialogActions>
        <Button onClick={close} disabled={uploading}>
          Cancel
        </Button>
        <Button variant="contained" onClick={() => void submit()} disabled={!file || uploading}>
          {uploading ? "Uploading…" : "Upload"}
        </Button>
      </DialogActions>
    </Dialog>
  );
}
