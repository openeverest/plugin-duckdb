//go:build linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLandlockBlocksFilesOutsideExplicitAllowlist(t *testing.T) {
	const helper = "DUCKDB_LANDLOCK_HELPER"
	if os.Getenv(helper) == "1" {
		if err := restrictFilesystem(os.Args[0]); err != nil {
			fmt.Printf("restrict: %v\n", err)
			return
		}
		if got, err := os.ReadFile(os.Getenv("DUCKDB_ALLOWED_FILE")); err != nil ||
			string(got) != "allowed" {
			fmt.Printf("allowed file read failed: %v\n", err)
			os.Exit(2)
		}
		if _, err := os.ReadFile(os.Getenv("DUCKDB_FORBIDDEN_FILE")); err == nil {
			fmt.Print("forbidden file was readable\n")
			os.Exit(3)
		}
		fmt.Print("blocked\n")
		return
	}

	allowed, err := os.CreateTemp("/tmp", "duckdb-landlock-allowed-*")
	if err != nil {
		t.Fatal(err)
	}
	allowedName := allowed.Name()
	defer os.Remove(allowedName)
	if _, err := allowed.WriteString("allowed"); err != nil {
		t.Fatal(err)
	}
	if err := allowed.Close(); err != nil {
		t.Fatal(err)
	}

	forbidden, err := os.CreateTemp(".", "duckdb-landlock-forbidden-*")
	if err != nil {
		t.Fatal(err)
	}
	forbiddenName, err := filepath.Abs(forbidden.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(forbiddenName)
	if _, err := forbidden.WriteString("do-not-read"); err != nil {
		t.Fatal(err)
	}
	if err := forbidden.Close(); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestLandlockBlocksFilesOutsideExplicitAllowlist$")
	cmd.Env = append(os.Environ(),
		helper+"=1",
		"DUCKDB_ALLOWED_FILE="+allowedName,
		"DUCKDB_FORBIDDEN_FILE="+forbiddenName,
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("landlock helper failed: %v: %s", err, output)
	}
	if strings.Contains(string(output), "restrict:") {
		t.Skipf("Landlock unavailable: %s", output)
	}
	if !strings.Contains(string(output), "blocked") {
		t.Fatalf("Landlock negative check did not pass: %s", output)
	}
}
