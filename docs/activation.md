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
