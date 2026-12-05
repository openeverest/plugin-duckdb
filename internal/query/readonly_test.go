package query

import (
	"strings"
	"testing"
)

func TestReadOnlyViolation(t *testing.T) {
	tests := []struct {
		sql  string
		want string
	}{
		{sql: "SELECT 42", want: ""},
		{sql: "WITH rows AS (SELECT 1) SELECT * FROM rows", want: ""},
		{sql: "SELECT 'DELETE FROM secrets'", want: ""},
		{sql: `SELECT "update" FROM events`, want: ""},
		{sql: "SELECT 1 -- DELETE FROM secrets", want: ""},
		{sql: "SELECT 1 /* DROP TABLE secrets */", want: ""},
		{sql: "DELETE FROM records", want: "DELETE"},
		{sql: "WITH x AS (SELECT 1) INSERT INTO records SELECT * FROM x", want: "INSERT"},
		{sql: "SET allowed_paths = ['/']", want: "SET"},
		{sql: "ATTACH 'other.duckdb' AS other", want: "ATTACH"},
	}

	for _, test := range tests {
		t.Run(test.sql, func(t *testing.T) {
			if got := readOnlyViolation(test.sql); got != test.want {
				t.Fatalf("readOnlyViolation() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestBuildQueryScriptForAccessMode(t *testing.T) {
	readOnly, err := buildQueryScript("SELECT * FROM records", nil, true, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readOnly, "BEGIN TRANSACTION READ ONLY") ||
		!strings.Contains(readOnly, "LIMIT 11") {
		t.Fatalf("read-only script = %s", readOnly)
	}

	readWrite, err := buildQueryScript(
		"INSERT INTO records(id) VALUES ($1)",
		[]string{"42"},
		false,
		10,
	)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readWrite, "AS SELECT * FROM") ||
		!strings.Contains(readWrite, "PREPARE plugin_query AS INSERT") ||
		!strings.Contains(readWrite, "COMMIT;") {
		t.Fatalf("read-write script = %s", readWrite)
	}

	ddl, err := buildQueryScript("CREATE TABLE records(id INTEGER)", nil, false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(ddl, "PREPARE plugin_query") ||
		!strings.Contains(ddl, "CREATE TABLE records(id INTEGER);") {
		t.Fatalf("DDL script = %s", ddl)
	}
}

func TestBuildQueryScriptRejectsMultipleStatements(t *testing.T) {
	_, err := buildQueryScript("SELECT 1; DELETE FROM records", nil, false, 10)
	if err == nil {
		t.Fatal("expected multiple-statement query to fail")
	}
	if _, err := buildQueryScript("SELECT ';' /* trailing */;", nil, true, 10); err != nil {
		t.Fatalf("single query with trailing terminator failed: %v", err)
	}
}
