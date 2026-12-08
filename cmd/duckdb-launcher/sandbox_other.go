//go:build !linux

package main

import "fmt"

func restrictFilesystem(string) error {
	return fmt.Errorf("DuckDB filesystem sandbox is only supported on Linux")
}
