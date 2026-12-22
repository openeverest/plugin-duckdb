package query

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
)

// MaxUploadBytes bounds one uploaded file.
const MaxUploadBytes = 100 * 1024 * 1024

var uploadReaders = map[string]string{
	"csv":     "read_csv",
	"json":    "read_json_auto",
	"parquet": "read_parquet",
}

// ValidUpload reports whether a file of this format can be loaded into table.
func ValidUpload(table, format string) bool {
	return safeIdentifier.MatchString(table) && uploadReaders[format] != ""
}

// upload stores the request body in the runtime's temporary directory and
// creates a lakehouse table from it.
func (s *queryServer) upload(w http.ResponseWriter, r *http.Request) {
	table, format := r.URL.Query().Get("table"), r.URL.Query().Get("format")
	if !ValidUpload(table, format) {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"table must be a plain identifier and format one of csv, json or parquet")
		return
	}
	if !s.Ready() || !acquire(s.permit) {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "quota_exceeded", "endpoint is busy; retry shortly")
		return
	}
	defer release(s.permit)

	file, err := os.CreateTemp("", "upload-*."+format)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "upload_failed", "the file could not be stored")
		return
	}
	defer os.Remove(file.Name())
	_, copyErr := io.Copy(file, http.MaxBytesReader(w, r.Body, MaxUploadBytes))
	if err := errors.Join(copyErr, file.Close()); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "files can be at most 100 MiB")
			return
		}
		writeError(w, http.StatusBadRequest, "upload_failed", "the file could not be read")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.config.Timeout)
	defer cancel()
	_, err = s.config.Executor.Execute(ctx, Request{
		SQL: `CREATE TABLE lake.` + quoteSQLIdentifier(table) + ` AS SELECT * FROM ` +
			uploadReaders[format] + `(` + sqlStringLiteral(file.Name()) + `)`,
		LocalUpload: true,
	})
	if err != nil {
		var executionError *ExecutionError
		if errors.As(err, &executionError) {
			writeError(w, http.StatusUnprocessableEntity, "query_failed", executionError.Message)
			return
		}
		writeError(w, http.StatusInternalServerError, "query_failed", "the file could not be loaded")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"table": table})
}
