import assert from "node:assert/strict";
import test from "node:test";
import {
  canExploreDuckLakeHistory,
  duckLakeExplorerSQL,
  finiteNumericValue,
  redactSQL,
  resultToCSV,
  resultToJSON,
} from "../src/result-utils.ts";

const result = {
  queryId: "test",
  columns: ["number", "missing", "enabled", "object"],
  rows: [{ number: 1, missing: null, enabled: false, object: { value: 2 }, }],
  rowCount: 1,
  truncated: false,
};

test("exports CSV without coercing nulls to display strings", () => {
  assert.equal(
    resultToCSV(result),
    '"number","missing","enabled","object"\r\n"1","null","false","{""value"":2}"',
  );
});

test("exports CSV with distinguishable strings and nulls", () => {
  const exported = resultToCSV({
    ...result,
    columns: ["empty", "nullString", "nullable"],
    rows: [{ empty: "", nullString: "null", nullable: null }],
  });
  assert.equal(
    exported,
    '"empty","nullString","nullable"\r\n"""""","""null""","null"',
  );
});

test("exports JSON with raw scalar types and nulls", () => {
  const exported = JSON.parse(resultToJSON(result));
  assert.deepEqual(exported.rows, result.rows);
  assert.equal(exported.truncated, false);
});

test("exports exact BIGINT, HUGEINT, and decimal wire values losslessly", () => {
  const exact = {
    ...result,
    columns: ["bigint", "hugeint", "decimal_min", "decimal_max"],
    rows: [{
      bigint: { $duckdbType: "number" as const, value: "9007199254740993" },
      hugeint: {
        $duckdbType: "number" as const,
        value: "170141183460469231731687303715884105727",
      },
      decimal_min: {
        $duckdbType: "number" as const,
        value: "-99999999999999999999999999999999999999",
      },
      decimal_max: {
        $duckdbType: "number" as const,
        value: "99999999999999999999999999.999999999999999999999999",
      },
    }],
  };
  const json = resultToJSON(exact);
  const csv = resultToCSV(exact);
  for (const value of exact.rows.flatMap((row) => Object.values(row).map((item) => item.value))) {
    assert.ok(json.includes(`: ${value}`), `${value} was not emitted as a JSON number`);
    assert.ok(csv.includes(`"${value}"`), `${value} was not preserved in CSV`);
  }
  assert.ok(!json.includes("$duckdbType"));
  assert.ok(!json.includes("9007199254740992"));
});

test("converts finite exact numbers for profiling and charting", () => {
  assert.equal(
    finiteNumericValue({ $duckdbType: "number", value: "99.25" }),
    99.25,
  );
  assert.equal(finiteNumericValue(42), 42);
  assert.equal(
    finiteNumericValue({
      $duckdbType: "number",
      value: "170141183460469231731687303715884105727",
    }),
    undefined,
  );
  assert.equal(finiteNumericValue("42"), undefined);
});

test("redacts SQL literals and comments", () => {
  const redacted = redactSQL(
    "SELECT * FROM users WHERE token = 's''ecret' AND id = 42 -- private\n" +
      "AND note = $$long value$$ /* another secret */",
  );
  assert.equal(
    redacted,
    "SELECT * FROM users WHERE token = '<redacted>' AND id = ? -- redacted\n" +
      "AND note = '<redacted>' /* redacted */",
  );
  assert.ok(!redacted.includes("secret"));
  assert.ok(!redacted.includes("42"));
});

test("redacts DuckDB backslash-escaped string literals", () => {
  const redacted = redactSQL("SELECT E'abc\\'secret', 'public'");
  assert.equal(redacted, "SELECT E'<redacted>', '<redacted>'");
  assert.ok(!redacted.includes("secret"));
  assert.ok(!redacted.includes("public"));
});

test("gates DuckLake history on adapter, type, and read capability", () => {
  assert.equal(
    canExploreDuckLakeHistory({
      adapter: "ducklake",
      target: { type: "ducklake", capabilities: ["read"] },
    }),
    true,
  );
  assert.equal(
    canExploreDuckLakeHistory({
      adapter: "generic",
      target: { type: "ducklake", capabilities: ["read"] },
    }),
    false,
  );
  assert.equal(
    canExploreDuckLakeHistory({
      adapter: "ducklake",
      target: { type: "ducklake", capabilities: ["write"] },
    }),
    false,
  );
});

test("generates only reviewed bounded DuckLake metadata SQL", () => {
  assert.match(duckLakeExplorerSQL("snapshots"), /ducklake_snapshots\('lake'\)/);
  assert.match(duckLakeExplorerSQL("snapshots"), /LIMIT 100/);
  assert.match(duckLakeExplorerSQL("tables"), /ducklake_table_info\('lake'\)/);
  assert.ok(!duckLakeExplorerSQL("tables").includes("DROP"));
});
