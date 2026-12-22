import type {
  ClusterActionProps,
  PluginApi,
  PluginRegisterFn,
} from "@openeverest/plugin-sdk";
import { DuckDBExplorer } from "./explorer";
import { DuckDBExplorerTab } from "./explorer-tab";
import { PluginRoot } from "./plugin-root";
import { initPluginRuntime } from "./plugin-runtime";

function ExplorerRoute() {
  return (
    <PluginRoot>
      <DuckDBExplorer />
    </PluginRoot>
  );
}

function ExplorerAction({ cluster, namespace }: ClusterActionProps) {
  const record = typeof cluster === "object" && cluster !== null
    ? cluster as Record<string, unknown>
    : undefined;
  const metadata = typeof record?.metadata === "object" && record.metadata !== null
    ? record.metadata as Record<string, unknown>
    : undefined;
  const spec = typeof record?.spec === "object" && record.spec !== null
    ? record.spec as Record<string, unknown>
    : undefined;
  const clusterName =
    (typeof record?.clusterName === "string" && record.clusterName) ||
    (typeof spec?.clusterName === "string" && spec.clusterName) ||
    "main";
  const instanceName = typeof metadata?.name === "string" ? metadata.name : "";
  return (
    <PluginRoot>
      <DuckDBExplorer
        initialInstanceKey={`${clusterName}/${namespace}/${instanceName}`}
      />
    </PluginRoot>
  );
}

const register: PluginRegisterFn = (api: PluginApi) => {
  initPluginRuntime(api);
  api.registerExtension({
    type: "route",
    label: "DuckDB Explorer",
    component: ExplorerRoute,
  });
  api.registerExtension({
    type: "sidebarItem",
    label: "DuckDB Explorer",
  });
  api.registerExtension({
    type: "clusterDetailTab",
    label: "DuckDB Explorer",
    path: "duckdb-explorer",
    providers: ["ducklake", "provider-ducklake"],
    component: DuckDBExplorerTab,
  });
  api.registerExtension({
    type: "clusterAction",
    label: "Open DuckDB Explorer",
    providers: ["ducklake", "provider-ducklake"],
    component: ExplorerAction,
  });
};

export default register;
