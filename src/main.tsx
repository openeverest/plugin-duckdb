import type { PluginApi, PluginRegisterFn } from "@openeverest/plugin-sdk";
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
};

export default register;
