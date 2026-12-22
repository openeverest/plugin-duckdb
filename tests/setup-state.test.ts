import assert from "node:assert/strict";
import test from "node:test";
import {
  hasExistingReadyLake,
  trackedSetupLake,
} from "../src/setup-state.ts";

test("setup wizard tracks only the lake selected by its current attempt", () => {
  const unrelated = { namespace: "team", name: "old-pending", ready: false };
  const attempted = { namespace: "team", name: "new-lake", ready: false };

  assert.equal(trackedSetupLake([unrelated], attempted), undefined);
  assert.deepEqual(
    trackedSetupLake([unrelated, attempted], attempted),
    attempted,
  );
});

test("pending unrelated lakes do not activate an existing lake path", () => {
  assert.equal(
    hasExistingReadyLake([
      { namespace: "team", name: "old-pending", ready: false },
    ]),
    false,
  );
});
