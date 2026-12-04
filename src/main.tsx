import type { PluginRegisterFn } from "@openeverest/plugin-sdk";

function PhaseZeroRoute() {
  return <div>DuckDB plugin Phase 0: endpoint API and controller scaffold are ready.</div>;
}

const register: PluginRegisterFn = (api) => {
  api.registerExtension({
    type: "route",
    label: "DuckDB",
    component: PhaseZeroRoute,
  });
  api.registerExtension({
    type: "sidebarItem",
    label: "DuckDB",
  });
};

export default register;
