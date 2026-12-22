package query

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestUploadLoadsFileThenRemovesIt(t *testing.T) {
	var sql, stored, path string
	handler, err := NewHandler(ServerConfig{
		Executor: executorFunc(func(_ context.Context, request Request) (Result, error) {
			sql = request.SQL
			if match := regexp.MustCompile(`'([^']+)'`).FindStringSubmatch(sql); match != nil {
				path = match[1]
				data, readErr := os.ReadFile(path)
				stored = string(data)
				return Result{}, readErr
			}
			return Result{}, nil
		}),
		Token: "token", Timeout: time.Second, MaxRows: 1, MaxResultBytes: 1, MaxConcurrent: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	upload := func(query string) int {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/upload?"+query, strings.NewReader("a\n1\n"))
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response.Code
	}

	if code := upload("table=orders&format=csv"); code != http.StatusCreated {
		t.Fatalf("status = %d", code)
	}
	if !strings.HasPrefix(sql, `CREATE TABLE lake."orders" AS SELECT * FROM read_csv(`) || stored != "a\n1\n" {
		t.Fatalf("sql = %q, stored = %q", sql, stored)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("uploaded file was not removed: %v", err)
	}
	sql = ""
	for _, query := range []string{"table=a%22b&format=csv", "table=orders&format=xlsx"} {
		if code := upload(query); code != http.StatusBadRequest || sql != "" {
			t.Fatalf("%s: status = %d, sql = %q", query, code, sql)
		}
	}
}
