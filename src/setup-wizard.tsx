import { useCallback, useEffect, useMemo, useState } from "react";
import PlayArrowIcon from "@mui/icons-material/PlayArrow";
import StorageIcon from "@mui/icons-material/Storage";
import {
  Alert,
  Box,
  Button,
  CircularProgress,
  FormControl,
  InputLabel,
  MenuItem,
  Paper,
  Select,
  Stack,
  Typography,
} from "@mui/material";
import {
  createSetup,
  fetchSetupDiscovery,
  type SetupDiscovery,
  type SetupResource,
} from "./api";
import { hasExistingReadyLake, trackedSetupLake } from "./setup-state";

export function SetupWizard({ onReady }: { onReady: () => Promise<void> }) {
  const [discovery, setDiscovery] = useState<SetupDiscovery>();
  const [namespace, setNamespace] = useState("");
  const [catalog, setCatalog] = useState("");
  const [storage, setStorage] = useState("");
  const [lake, setLake] = useState<SetupResource>();
  const [busy, setBusy] = useState(true);
  const [error, setError] = useState("");

  const refresh = useCallback(async () => {
    try {
      const next = await fetchSetupDiscovery();
      setDiscovery(next);
      const trackedLake = trackedSetupLake(next.lakes, lake);
      if (trackedLake) {
        setLake(trackedLake);
      }
      if (trackedLake?.ready || (!lake && hasExistingReadyLake(next.lakes))) {
        await onReady();
        return;
      }
      if (!namespace) {
        const nextNamespace = next.namespaces.find(
          (item) => item.catalogs.length > 0 && item.storages.length > 0,
        );
        if (nextNamespace) {
          setNamespace(nextNamespace.namespace);
          setCatalog(nextNamespace.catalogs[0]?.name ?? "");
          setStorage(nextNamespace.storages[0]?.name ?? "");
        }
      }
    } catch (setupError) {
      setError(setupError instanceof Error ? setupError.message : String(setupError));
    } finally {
      setBusy(false);
    }
  }, [lake, namespace, onReady]);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  useEffect(() => {
    if (!lake || lake.ready) return;
    const interval = window.setInterval(() => void refresh(), 3_000);
    return () => window.clearInterval(interval);
  }, [lake, refresh]);

  const selectedNamespace = useMemo(
    () => discovery?.namespaces.find((item) => item.namespace === namespace),
    [discovery, namespace],
  );

  const selectNamespace = (value: string) => {
    const next = discovery?.namespaces.find((item) => item.namespace === value);
    setNamespace(value);
    setCatalog(next?.catalogs[0]?.name ?? "");
    setStorage(next?.storages[0]?.name ?? "");
  };

  const submit = async () => {
    setBusy(true);
    setError("");
    try {
      setLake(await createSetup(namespace, catalog, storage));
    } catch (setupError) {
      setError(setupError instanceof Error ? setupError.message : String(setupError));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Box sx={{ display: "grid", placeItems: "center", minHeight: 640, p: 3 }}>
      <Paper variant="outlined" sx={{ width: "100%", maxWidth: 620, p: 3 }}>
        <Stack spacing={2.5}>
          <Stack direction="row" alignItems="center" spacing={1}>
            <StorageIcon color="primary" />
            <Typography variant="h5">Set up your first DuckLake</Typography>
          </Stack>
          <Typography color="text.secondary">
            Choose an existing ready PostgreSQL instance and an S3 backup
            storage. DuckLake is created with the provider defaults; no YAML is required.
          </Typography>
          {error && <Alert severity="error">{error}</Alert>}
          {busy && !lake && (
            <Stack direction="row" spacing={1} alignItems="center">
              <CircularProgress size={18} />
              <Typography>Checking available resources…</Typography>
            </Stack>
          )}
          {lake ? (
            <Alert severity={lake.ready ? "success" : "info"}>
              {lake.ready
                ? `${lake.namespace}/${lake.name} is Ready. Preparing its Explorer…`
                : `Waiting for ${lake.namespace}/${lake.name} to become Ready…`}
            </Alert>
          ) : (
            <>
              <FormControl fullWidth disabled={busy || !discovery?.namespaces.length}>
                <InputLabel id="setup-namespace-label">Namespace</InputLabel>
                <Select
                  labelId="setup-namespace-label"
                  label="Namespace"
                  value={namespace}
                  onChange={(event) => selectNamespace(event.target.value)}
                >
                  {discovery?.namespaces.map((item) => (
                    <MenuItem key={item.namespace} value={item.namespace}>
                      {item.namespace}
                    </MenuItem>
                  ))}
                </Select>
              </FormControl>
              <FormControl fullWidth disabled={busy || !selectedNamespace?.catalogs.length}>
                <InputLabel id="setup-catalog-label">PostgreSQL catalog</InputLabel>
                <Select
                  labelId="setup-catalog-label"
                  label="PostgreSQL catalog"
                  value={catalog}
                  onChange={(event) => setCatalog(event.target.value)}
                >
                  {selectedNamespace?.catalogs.map((item) => (
                    <MenuItem key={item.name} value={item.name}>
                      {item.name}
                    </MenuItem>
                  ))}
                </Select>
              </FormControl>
              <FormControl fullWidth disabled={busy || !selectedNamespace?.storages.length}>
                <InputLabel id="setup-storage-label">Backup storage</InputLabel>
                <Select
                  labelId="setup-storage-label"
                  label="Backup storage"
                  value={storage}
                  onChange={(event) => setStorage(event.target.value)}
                >
                  {selectedNamespace?.storages.map((item) => (
                    <MenuItem key={item.name} value={item.name}>
                      {item.name}
                    </MenuItem>
                  ))}
                </Select>
              </FormControl>
              {discovery && (!namespace || !catalog || !storage) && (
                <Alert severity="warning">
                  A Ready PostgreSQL instance and an S3 BackupStorage must
                  be available in the same namespace.
                </Alert>
              )}
              <Button
                variant="contained"
                startIcon={busy ? <CircularProgress size={16} color="inherit" /> : <PlayArrowIcon />}
                disabled={busy || !namespace || !catalog || !storage}
                onClick={() => void submit()}
              >
                Create DuckLake
              </Button>
            </>
          )}
        </Stack>
      </Paper>
    </Box>
  );
}
