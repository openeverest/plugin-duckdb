import type { ReactNode } from "react";
import { PluginThemeProvider } from "@openeverest/plugin-theme";
import { cssNonce } from "./plugin-runtime";

export function PluginRoot({ children }: { children: ReactNode }) {
  return (
    <PluginThemeProvider cacheKey="duckdb-explorer" nonce={cssNonce}>
      {children}
    </PluginThemeProvider>
  );
}
