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
  Typography,
} from "@mui/material";
import { fetchClientURL, type DuckDBEndpoint } from "./api";

export function connectSnippet(url: string, namespace: string, endpoint: string): string {
  return `export KEY='oe_duckdb_...'   # your access key
TOKEN=$(curl -fsS ${url}/sessions -H "Authorization: Bearer $KEY" \\
  -H 'Content-Type: application/json' \\
  -d '{"namespace":"${namespace}","endpoint":"${endpoint}"}' | jq -r .accessToken)
curl -fsS ${url}/endpoints/${namespace}/${endpoint}/queries \\
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \\
  -d '{"sql":"SELECT 42 AS answer"}'`;
}

export function ConnectButton({ endpoint }: { endpoint: DuckDBEndpoint }) {
  const [open, setOpen] = useState(false);
  const [url, setURL] = useState<string>();
  const snippet = url ? connectSnippet(url, endpoint.namespace, endpoint.name) : "";

  const show = () => {
    setOpen(true);
    fetchClientURL()
      .then(setURL)
      .catch(() => setURL(""));
  };

  return (
    <>
      <Button size="small" onClick={show}>
        Connect
      </Button>
      <Dialog open={open} onClose={() => setOpen(false)} fullWidth maxWidth="sm">
        <DialogTitle>Connect to {endpoint.name}</DialogTitle>
        <DialogContent>
          {url === "" && (
            <Alert severity="info">
              External access is off. Ask your administrator to enable the client API ingress
              (<code>openeverest.externalClient.ingress</code>).
            </Alert>
          )}
          {url && (
            <Stack spacing={2}>
              <Typography variant="body2">
                Query this endpoint over HTTPS. Your access key is issued with your access to the
                lakehouse; see the lakehouse's Access tab.
              </Typography>
              <Box component="pre" sx={{ m: 0, p: 1.5, overflow: "auto", bgcolor: "action.hover" }}>
                {snippet}
              </Box>
            </Stack>
          )}
        </DialogContent>
        <DialogActions>
          {url && (
            <Button onClick={() => void navigator.clipboard.writeText(snippet)}>Copy</Button>
          )}
          <Button onClick={() => setOpen(false)}>Close</Button>
        </DialogActions>
      </Dialog>
    </>
  );
}
