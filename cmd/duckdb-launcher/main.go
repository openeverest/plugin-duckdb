package main

import (
	"fmt"
	"os"
	"syscall"
)

func main() {
	if len(os.Args) < 2 {
		_, _ = fmt.Fprintln(os.Stderr, "DuckDB binary path is required")
		os.Exit(2)
	}
	if err := restrictFilesystem(os.Args[1]); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "sandbox DuckDB process: %v\n", err)
		os.Exit(1)
	}
	environment := append(os.Environ(),
		"HOME=/tmp/duckdb-temp",
		"XDG_CACHE_HOME=/tmp/duckdb-temp",
	)
	if err := syscall.Exec(os.Args[1], os.Args[1:], environment); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "execute DuckDB: %v\n", err)
		os.Exit(1)
	}
}
