import { useState } from "react";
import ExpandMoreIcon from "@mui/icons-material/ExpandMore";
import StorageIcon from "@mui/icons-material/Storage";
import {
  Accordion,
  AccordionDetails,
  AccordionSummary,
  Alert,
  Button,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  FormControlLabel,
  Stack,
  Switch,
  TextField,
  Typography,
} from "@mui/material";
import type { DuckDBEndpoint } from "./api";
import { scaleToZeroAutoscaling } from "./endpoint-state";

export function CreateEndpointDialog({
  open,
  creating,
  onClose,
  onCreate,
}: {
  open: boolean;
  creating: boolean;
  onClose: () => void;
  onCreate: (autoscaling?: DuckDBEndpoint["autoscaling"]) => Promise<void>;
}) {
  const [sleepWhenIdle, setSleepWhenIdle] = useState(false);
  const [maxReplicas, setMaxReplicas] = useState(10);
  const [idleMinutes, setIdleMinutes] = useState(5);
  const [startupMinutes, setStartupMinutes] = useState(2);
  const [targetConcurrency, setTargetConcurrency] = useState(4);

  const create = async () => {
    await onCreate(
      sleepWhenIdle
        ? {
          ...scaleToZeroAutoscaling({
            maxReplicas,
            idleMinutes,
            startupMinutes,
            targetConcurrency,
          }),
        }
        : undefined,
    );
  };

  return (
    <Dialog open={open} onClose={creating ? undefined : onClose} maxWidth="sm" fullWidth>
      <DialogTitle>Create query endpoint</DialogTitle>
      <DialogContent>
        <Stack spacing={2} pt={1}>
          <Typography color="text.secondary">
            A read-only DuckDB endpoint for this lakehouse. Compute stays private
            inside the OpenEverest cluster.
          </Typography>
          <FormControlLabel
            control={
              <Switch
                checked={sleepWhenIdle}
                disabled={creating}
                onChange={(event) => setSleepWhenIdle(event.target.checked)}
              />
            }
            label={
              <Stack>
                <Typography>Sleep when idle</Typography>
                <Typography variant="body2" color="text.secondary">
                  Keep a stable connection and wake DuckDB on the next query.
                </Typography>
              </Stack>
            }
          />
          {sleepWhenIdle && (
            <>
              <Alert severity="info">
                KEDA must be enabled at the OpenEverest cluster level. If it is
                unavailable, the endpoint stays at one worker instead of
                failing silently.
              </Alert>
              <Accordion disableGutters elevation={0} variant="outlined">
                <AccordionSummary expandIcon={<ExpandMoreIcon />}>
                  <Typography>Advanced</Typography>
                </AccordionSummary>
                <AccordionDetails>
                  <Stack spacing={2}>
                    <TextField
                      label="Maximum workers"
                      type="number"
                      size="small"
                      value={maxReplicas}
                      inputProps={{ min: 1, max: 100 }}
                      onChange={(event) =>
                        setMaxReplicas(
                          Math.min(100, Math.max(1, Number(event.target.value) || 1)),
                        )
                      }
                    />
                    <TextField
                      label="Idle timeout (minutes)"
                      type="number"
                      size="small"
                      value={idleMinutes}
                      inputProps={{ min: 1, max: 1440 }}
                      onChange={(event) =>
                        setIdleMinutes(
                          Math.min(1440, Math.max(1, Number(event.target.value) || 1)),
                        )
                      }
                    />
                    <TextField
                      label="Cold-start timeout (minutes)"
                      type="number"
                      size="small"
                      value={startupMinutes}
                      inputProps={{ min: 1, max: 15 }}
                      onChange={(event) =>
                        setStartupMinutes(
                          Math.min(15, Math.max(1, Number(event.target.value) || 1)),
                        )
                      }
                    />
                    <TextField
                      label="Concurrent queries per worker"
                      type="number"
                      size="small"
                      value={targetConcurrency}
                      inputProps={{ min: 1, max: 1000 }}
                      onChange={(event) =>
                        setTargetConcurrency(
                          Math.min(
                            1000,
                            Math.max(1, Number(event.target.value) || 1),
                          ),
                        )
                      }
                    />
                  </Stack>
                </AccordionDetails>
              </Accordion>
            </>
          )}
        </Stack>
      </DialogContent>
      <DialogActions>
        <Button onClick={onClose} disabled={creating}>Cancel</Button>
        <Button
          variant="contained"
          startIcon={<StorageIcon />}
          disabled={creating}
          onClick={() => void create()}
        >
          {creating ? "Creating…" : "Create endpoint"}
        </Button>
      </DialogActions>
    </Dialog>
  );
}
