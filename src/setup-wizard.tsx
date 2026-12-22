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
  Link,
  MenuItem,
  Paper,
  Select,
  Stack,
  TextField,
  Typography,
} from "@mui/material";
import {
  createSetup,
  fetchSetupDiscovery,
  type SetupDiscovery,
  type SetupResource,
} from "./api";
import { trackedSetupLake } from "./setup-state";

export function SetupWizard({ onReady }: { onReady: () => Promise<void> }) {
  const [discovery, setDiscovery] = useState<SetupDiscovery>();
  const [namespace, setNamespace] = useState("");
  const [catalog, setCatalog] = useState("");
  const [storage, setStorage] = useState("");
  const [lake, setLake] = useState<SetupResource>();
  const [name, setName] = useState("lake");
  const [createAnother, setCreateAnother] = useState(false);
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
  }, [lake, namespace]);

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

  // A ready lake the Explorer still does not list is one the caller has no
  // DuckDB user on yet.
  const needsAccess = lake
    ? lake.ready
      ? [lake]
      : []
    : createAnother
      ? []
      : (discovery?.lakes.filter((item) => item.ready) ?? []);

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
      setLake(await createSetup(namespace, catalog, storage, name.trim()));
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
            <Typography variant="h5">
              {needsAccess.length ? "Add your DuckDB user" : "Set up your first DuckLake"}
            </Typography>
          </Stack>
          {!needsAccess.length && (
            <Typography color="text.secondary">
              Choose an existing ready PostgreSQL instance and an S3 backup
              storage. DuckLake is created with the provider defaults; no YAML is required.
            </Typography>
          )}
          {error && <Alert severity="error">{error}</Alert>}
          {busy && !lake && (
            <Stack direction="row" spacing={1} alignItems="center">
              <CircularProgress size={18} />
              <Typography>Checking available resources…</Typography>
            </Stack>
          )}
          {needsAccess.length ? (
            <>
              <Typography>
                DuckDB access is per user. Open the lake's Access tab and add a
                user named after your OpenEverest username or email, with read
                and write access. The tab comes from the User Management plugin.
              </Typography>
              {needsAccess.map((item) => (
                <Link
                  key={`${item.namespace}/${item.name}`}
                  href={`/databases/${item.namespace}/${item.name}/access`}
                  target="_blank"
                  rel="noreferrer"
                >
                  Open access for {item.namespace}/{item.name}
                </Link>
              ))}
              <Stack direction="row" spacing={1}>
                <Button variant="contained" onClick={() => void onReady()}>
                  Check again
                </Button>
                <Button
                  onClick={() => {
                    setLake(undefined);
                    setCreateAnother(true);
                  }}
                >
                  Create another lake
                </Button>
              </Stack>
            </>
          ) : lake ? (
            <Alert severity="info">
              Waiting for {lake.namespace}/{lake.name} to become Ready…
            </Alert>
          ) : (
            <>
              <TextField
                label="Lake name"
                value={name}
                onChange={(event) => setName(event.target.value)}
                inputProps={{ maxLength: 22 }}
                helperText="Lowercase letters, digits and '-', starting with a letter."
              />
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
                disabled={busy || !namespace || !catalog || !storage || !name.trim()}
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
