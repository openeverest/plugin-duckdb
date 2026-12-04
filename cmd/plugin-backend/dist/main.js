import { jsx as e } from "react/jsx-runtime";
// src/main.tsx
function t() {
	return /* @__PURE__ */ e("div", { children: "DuckDB plugin Phase 0: endpoint API and controller scaffold are ready." });
}
var n = (e) => {
	e.registerExtension({
		type: "route",
		label: "DuckDB",
		component: t
	}), e.registerExtension({
		type: "sidebarItem",
		label: "DuckDB"
	});
};
export { n as default };
