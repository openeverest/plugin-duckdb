import type { DuckDBEndpoint } from "./api";

export type EndpointState =
  | "Ready"
  | "Starting"
  | "Sleeping"
  | "Unavailable";

export function endpointState(endpoint: DuckDBEndpoint): EndpointState {
  if (endpoint.activation?.state) {
    if (endpoint.activation.state === "Unavailable") return "Unavailable";
    if (endpoint.activation.state === "Sleeping") return "Sleeping";
    if (endpoint.activation.state === "Starting") return "Starting";
    return "Ready";
  }
  return endpoint.readyReplicas > 0 ? "Ready" : "Starting";
}

export function endpointAcceptsQueries(endpoint: DuckDBEndpoint): boolean {
  return endpointState(endpoint) !== "Unavailable" &&
    (endpoint.activation !== undefined || endpoint.readyReplicas > 0);
}

export function scaleToZeroAutoscaling({
  maxReplicas,
  idleMinutes,
  startupMinutes,
  targetConcurrency,
}: {
  maxReplicas: number;
  idleMinutes: number;
  startupMinutes: number;
  targetConcurrency: number;
}): NonNullable<DuckDBEndpoint["autoscaling"]> {
  return {
    minReplicas: 1,
    maxReplicas,
    scaleToZero: {
      idleTimeout: `${idleMinutes}m`,
      startupTimeout: `${startupMinutes}m`,
      pollingInterval: "1s",
      targetConcurrency,
    },
  };
}
