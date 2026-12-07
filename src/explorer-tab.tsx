import type { ClusterDetailTabProps } from "@openeverest/plugin-sdk";
import { DuckDBExplorer } from "./explorer";
import { PluginRoot } from "./plugin-root";

function record(value: unknown): Record<string, unknown> | undefined {
  return typeof value === "object" && value !== null
    ? (value as Record<string, unknown>)
    : undefined;
}

export function DuckDBExplorerTab(props: ClusterDetailTabProps) {
  const cluster = record(props.cluster);
  const spec = record(cluster?.spec);
  const k8sCluster =
    (typeof cluster?.clusterName === "string" && cluster.clusterName) ||
    (typeof spec?.clusterName === "string" && spec.clusterName) ||
    "main";
  const initialInstanceKey = `${k8sCluster}/${props.namespace}/${props.instanceName}`;
  return (
    <PluginRoot>
      <DuckDBExplorer initialInstanceKey={initialInstanceKey} />
    </PluginRoot>
  );
}
