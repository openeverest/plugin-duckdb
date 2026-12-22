import type { SetupResource } from "./api";

export function trackedSetupLake(
  lakes: SetupResource[],
  current: SetupResource | undefined,
): SetupResource | undefined {
  if (!current) return undefined;
  return lakes.find(
    (item) =>
      item.namespace === current.namespace && item.name === current.name,
  );
}

export function hasExistingReadyLake(lakes: SetupResource[]): boolean {
  return lakes.some((item) => item.ready);
}
