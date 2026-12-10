# Activation gateway

The activation gateway is the always-on request boundary for a scale-to-zero
DuckDB endpoint. DuckDB workers remain `0..N`; clients continue to use the same
HTTP and PostgreSQL endpoint.

The gateway terminates endpoint authentication and buffers an admitted request
while the worker Service reports no ready Pods. It keeps the client connection
alive, polls the worker `/readyz` endpoint, and forwards only after a worker is
ready. PostgreSQL sessions remain open in the gateway while no worker exists;
the next query activates capacity.

`GET /activation/metrics` publishes the non-sensitive metric used by KEDA:

```json
{"demand":1,"waiting":1,"activations":1}
```

KEDA's built-in `metrics-api` scaler owns HPA and replica transitions. The
gateway intentionally does not implement an autoscaler, HPA policy, or
Kubernetes scaling loop. The activation and scaling boundary is therefore:

1. the gateway buffers requests and reports demand;
2. KEDA calculates and applies the desired worker replica count;
3. the DuckDB worker executes queries with the existing limits and policy.

KEDA HTTP Add-on is not used because it supports HTTP-family transports but
cannot terminate and preserve a PostgreSQL/TCP client session. The gateway
reuses the plugin's PostgreSQL protocol implementation for that path.

## Runtime

```text
/activation-gateway \
  --target-url=http://analytics-duckdb-workers.data.svc:8080 \
  --listen-address=:8080 \
  --postgres-listen-address=:5432
```

The gateway reads the endpoint query token from
`DUCKDB_AUTH_TOKEN_FILE`. Optional
`--postgres-tls-cert-file` and `--postgres-tls-key-file` require TLS for
PostgreSQL clients.

## Endpoint activation

Read-only endpoints opt into KEDA activation under autoscaling:

```yaml
spec:
  accessMode: ReadOnly
  autoscaling:
    maxReplicas: 10
    scaleToZero:
      startupTimeout: 2m
      idleTimeout: 5m
      pollingInterval: 1s
      targetConcurrency: 4
```

The DuckLake Explorer exposes this as one **Sleep when idle** choice during
endpoint creation. Timing and concurrency values remain in a collapsed
**Advanced** section. The endpoint list displays `Sleeping`, `Starting`,
`Ready`, or `Unavailable`; sleeping endpoints remain usable and the first query
shows the cold-start state rather than disabling the Run action.

The endpoint keeps a one-replica activation Deployment and publishes the same
Service address. The DuckDB worker Deployment is the KEDA scale target and may
reach zero. The controller creates a `keda.sh/v1alpha1 ScaledObject` using
KEDA's `metrics-api` trigger and the gateway's `/activation/metrics` demand
value.

KEDA is intentionally optional. Endpoints without `scaleToZero` continue to
use the existing CPU HPA. An endpoint requesting activation reports an
unavailable activation state if the KEDA ScaledObject API is not installed; it
retains worker capacity instead of failing queries silently.

Only `ReadOnly` endpoints can activate today. `ReadWrite` remains one replica
because query sessions and failover semantics require a durable writer contract.
