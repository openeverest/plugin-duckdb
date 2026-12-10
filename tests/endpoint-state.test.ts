import assert from "node:assert/strict";
import test from "node:test";
import {
  endpointAcceptsQueries,
  endpointState,
  scaleToZeroAutoscaling,
} from "../src/endpoint-state.ts";
import type { DuckDBEndpoint } from "../src/api.ts";

function endpoint(): DuckDBEndpoint {
  return {
    name: "warehouse",
    namespace: "data",
    k8sCluster: "main",
    instance: "lake",
    provider: "ducklake",
    adapter: "ducklake",
    accessMode: "ReadOnly",
    replicas: 1,
    desiredReplicas: 1,
    readyReplicas: 1,
  };
}

test("sleeping activation endpoint remains queryable at zero workers", () => {
  const value = endpoint();
  value.readyReplicas = 0;
  value.activation = {
    state: "Sleeping",
    gatewayReadyReplicas: 1,
    workerReplicas: 0,
  };
  assert.equal(endpointState(value), "Sleeping");
  assert.equal(endpointAcceptsQueries(value), true);
});

test("starting activation endpoint accepts a request for cold start", () => {
  const value = endpoint();
  value.readyReplicas = 0;
  value.activation = {
    state: "Starting",
    gatewayReadyReplicas: 1,
    workerReplicas: 0,
  };
  assert.equal(endpointState(value), "Starting");
  assert.equal(endpointAcceptsQueries(value), true);
});

test("unavailable activation endpoint does not accept queries", () => {
  const value = endpoint();
  value.readyReplicas = 0;
  value.activation = {
    state: "Unavailable",
    gatewayReadyReplicas: 0,
    workerReplicas: 0,
  };
  assert.equal(endpointState(value), "Unavailable");
  assert.equal(endpointAcceptsQueries(value), false);
});

test("scale-to-zero settings remain behind one explicit autoscaling object", () => {
  assert.deepEqual(
    scaleToZeroAutoscaling({
      maxReplicas: 8,
      idleMinutes: 7,
      startupMinutes: 3,
      targetConcurrency: 6,
    }),
    {
      minReplicas: 1,
      maxReplicas: 8,
      scaleToZero: {
        idleTimeout: "7m",
        startupTimeout: "3m",
        pollingInterval: "1s",
        targetConcurrency: 6,
      },
    },
  );
});
