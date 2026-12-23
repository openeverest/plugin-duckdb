package query

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/openeverest/plugin-duckdb/internal/httpfetch"
	"github.com/openeverest/plugin-duckdb/internal/s3publish"
)

const (
	maxErrorLength           = 4096
	maxDuckDBOutput          = 8 * 1024 * 1024
	markerColumn             = "__plugin_duckdb_marker__"
	runtimeSecretLockdownSQL = "SET allow_persistent_secrets = false;\n" +
		"SET allow_unredacted_secrets = false;"
	runtimeFilesystemLockdownSQL  = "SET autoinstall_known_extensions = false;"
	runtimeConnectorExtensionsSQL = "LOAD postgres;\nLOAD httpfs;"
)

var (
	ErrCanceled          = errors.New("query canceled")
	ErrUnavailable       = errors.New("query runtime unavailable")
	safeIdentifier       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	credentialAssignment = regexp.MustCompile(
		`(?i)\b(password|token|secret|access_key|secret_access|key|uri)\s*=\s*[^\s,;]+`,
	)
	credentialURL = regexp.MustCompile(`(?i)\b(?:postgres(?:ql)?|mysql|https?|s3)://[^\s]+`)
)

type Request struct {
	ID               string               `json:"id,omitempty"`
	SQL              string               `json:"sql"`
	Parameters       []any                `json:"parameters,omitempty"`
	IdempotencyKey   string               `json:"idempotencyKey,omitempty"`
	Statement        bool                 `json:"statement,omitempty"`
	RemoteFilesystem bool                 `json:"remoteFilesystem,omitempty"`
	Progress         *StatementProgress   `json:"progress,omitempty"`
	Incremental      *IncrementalProgress `json:"incremental,omitempty"`
	HTTP             *HTTPSource          `json:"http,omitempty"`
	Export           *ExportProgress      `json:"export,omitempty"`
	Connector        string               `json:"connector,omitempty"`
	TrustedJob       bool                 `json:"-"`
	// LocalUpload marks server-built SQL that loads an uploaded file.
	LocalUpload bool `json:"-"`
}

type Result struct {
	QueryID       string           `json:"queryId"`
	Columns       []string         `json:"columns"`
	Rows          []map[string]any `json:"rows"`
	RowCount      int              `json:"rowCount"`
	Truncated     bool             `json:"truncated"`
	RowsAffected  int64            `json:"rowsAffected,omitempty"`
	BytesAffected int64            `json:"bytesAffected,omitempty"`
	BytesKnown    bool             `json:"bytesKnown,omitempty"`
	ProgressKnown bool             `json:"progressKnown,omitempty"`
}

type StatementProgress struct {
	Schema string `json:"schema"`
	Table  string `json:"table"`
	Delta  bool   `json:"delta,omitempty"`
}

type IncrementalProgress struct {
	CheckpointKey    string   `json:"checkpointKey"`
	WatermarkColumn  string   `json:"watermarkColumn"`
	Schema           string   `json:"schema"`
	Table            string   `json:"table"`
	TieBreakerColumn string   `json:"tieBreakerColumn"`
	MergeColumns     []string `json:"mergeColumns,omitempty"`
}

type HTTPSource struct {
	Parameter    int      `json:"parameter"`
	AllowedHosts []string `json:"allowedHosts"`
	MaxBytes     int64    `json:"maxBytes"`
}

type ExportProgress struct {
	Format       string `json:"format"`
	OperationKey string `json:"operationKey"`
	RowLimit     int64  `json:"rowLimit"`
}

func (r Result) MarshalJSON() ([]byte, error) {
	type resultAlias Result
	return json.Marshal(struct {
		resultAlias
		Rows []map[string]any `json:"rows"`
	}{
		resultAlias: resultAlias(r),
		Rows:        taggedRows(r.Rows),
	})
}

func taggedRows(rows []map[string]any) []map[string]any {
	tagged := make([]map[string]any, len(rows))
	for i, row := range rows {
		tagged[i] = make(map[string]any, len(row))
		for column, value := range row {
			tagged[i][column] = taggedNumber(value)
		}
	}
	return tagged
}

func taggedNumber(value any) any {
	switch typed := value.(type) {
	case json.Number:
		literal := typed.String()
		if !safeJSONInteger(literal) {
			return map[string]any{"$duckdbType": "number", "value": literal}
		}
	case int64:
		if typed > 1<<53-1 || typed < -(1<<53-1) {
			return map[string]any{"$duckdbType": "number", "value": strconv.FormatInt(typed, 10)}
		}
	case uint64:
		if typed > 1<<53-1 {
			return map[string]any{"$duckdbType": "number", "value": strconv.FormatUint(typed, 10)}
		}
	case []any:
		tagged := make([]any, len(typed))
		for i := range typed {
			tagged[i] = taggedNumber(typed[i])
		}
		return tagged
	case map[string]any:
		tagged := make(map[string]any, len(typed))
		for key := range typed {
			tagged[key] = taggedNumber(typed[key])
		}
		return tagged
	}
	return value
}

func safeJSONInteger(value string) bool {
	if strings.ContainsAny(value, ".eE") {
		return false
	}
	number, err := strconv.ParseInt(value, 10, 64)
	return err == nil && number <= 1<<53-1 && number >= -(1<<53-1)
}

type Executor interface {
	Execute(context.Context, Request) (Result, error)
}

type RunnerConfig struct {
	DuckDBPath     string
	LauncherPath   string
	ConnectionPath string
	StartupSQL     string
	TargetType     string
	ReadOnly       bool
	MaxResultRows  int64
	MaxMemoryBytes int64
	MaxSpillBytes  int64
	S3             s3publish.Config
}

type Runner struct {
	execution chan struct{}
	config    RunnerConfig
	process   *duckProcess
}

type duckProcess struct {
	command *exec.Cmd
	input   io.WriteCloser
	lines   chan processLine
	done    chan error
	stop    chan struct{}
}

type processLine struct {
	value     string
	oversized bool
}

type ExecutionError struct {
	Message string
}

func (e *ExecutionError) Error() string {
	return e.Message
}

func NewRunner(config RunnerConfig) (*Runner, error) {
	if config.DuckDBPath == "" {
		return nil, fmt.Errorf("DuckDB path is required")
	}
	if config.MaxResultRows <= 0 {
		return nil, fmt.Errorf("max result rows must be positive")
	}
	if config.MaxMemoryBytes <= 0 {
		return nil, fmt.Errorf("max memory bytes must be positive")
	}
	if config.MaxSpillBytes <= 0 {
		return nil, fmt.Errorf("max spill bytes must be positive")
	}
	runner := &Runner{
		execution: make(chan struct{}, 1),
		config:    config,
	}
	if err := runner.restart(); err != nil {
		return nil, err
	}
	return runner, nil
}

func (r *Runner) Execute(
	ctx context.Context,
	request Request,
) (finalResult Result, resultErr error) {
	if err := r.lockExecution(ctx); err != nil {
		return Result{}, err
	}
	defer r.unlockExecution()

	if r.process == nil {
		if err := r.restartLocked(); err != nil {
			return Result{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
	}

	if hasDotCommand(request.SQL) {
		return Result{}, &ExecutionError{Message: "lines starting with \".\" are not allowed in SQL"}
	}
	requestParameters := append([]any(nil), request.Parameters...)
	var cleanupHTTP func()
	if request.HTTP != nil {
		path, cleanup, err := (httpfetch.Policy{
			AllowedHosts: request.HTTP.AllowedHosts,
			MaxBytes:     request.HTTP.MaxBytes,
		}).Fetch(ctx, stringParameter(requestParameters, request.HTTP.Parameter))
		if err != nil {
			return Result{}, &ExecutionError{Message: err.Error()}
		}
		cleanupHTTP = cleanup
		defer cleanupHTTP()
		requestParameters[request.HTTP.Parameter] = path
	}
	if request.Export != nil {
		if request.IdempotencyKey == "" || request.Export.OperationKey != request.IdempotencyKey {
			return Result{}, &ExecutionError{Message: "export operation identity is invalid"}
		}
		if len(requestParameters) == 0 {
			return Result{}, &ExecutionError{Message: "export destination is missing"}
		}
		final, _ := requestParameters[0].(string)
		parsedFinal, parseErr := url.Parse(final)
		if parseErr != nil || parsedFinal.Scheme != "s3" || parsedFinal.Host == "" ||
			parsedFinal.Path == "" || request.Export.RowLimit <= 0 ||
			(request.Export.Format != "Parquet" && request.Export.Format != "CSV") {
			return Result{}, &ExecutionError{Message: "export plan is invalid"}
		}
		requestParameters[0] = stagingURI(final, request.Export.OperationKey)
	}
	parameters, err := parameterLiterals(requestParameters)
	if err != nil {
		return Result{}, &ExecutionError{Message: err.Error()}
	}
	if err := validateRemoteAccess(ctx, request, parameters); err != nil {
		return Result{}, &ExecutionError{Message: err.Error()}
	}
	execute := "EXECUTE plugin_query"
	if len(parameters) != 0 {
		execute += "(" + strings.Join(parameters, ", ") + ")"
	}
	execute += ";"

	var script string
	if request.Statement {
		if r.config.ReadOnly {
			return Result{}, &ExecutionError{Message: "statement execution requires a read-write endpoint"}
		}
		if err := validateStatementProgress(request.Progress, request.Incremental); err != nil {
			return Result{}, &ExecutionError{Message: err.Error()}
		}
		bound, err := bindStatement(request.SQL, parameters)
		if err != nil {
			return Result{}, &ExecutionError{Message: err.Error()}
		}

		script = statementScript(
			bound,
			request.IdempotencyKey,
			r.config.TargetType,
			request.RemoteFilesystem,
			request.Progress,
			request.Incremental,
			request.Export,
		)
	} else {
		script = queryScript(
			request.SQL,
			execute,
			r.config.ReadOnly,
			r.config.MaxResultRows,
			request.IdempotencyKey,
			r.config.TargetType,
		)
	}

	alreadyCompleted := false
	if request.IdempotencyKey != "" {
		if r.config.ReadOnly {
			return Result{}, &ExecutionError{Message: "idempotency keys require a read-write endpoint"}
		}
		alreadyCompleted, err = r.beginIdempotentWrite(ctx, request.IdempotencyKey)
		if err != nil {
			return Result{}, err
		}
		if alreadyCompleted {
			return Result{Columns: []string{}, Rows: []map[string]any{}}, nil
		}
	}
	if request.Export != nil {
		final, _ := request.Parameters[0].(string)
		staging := stagingURI(final, request.Export.OperationKey)
		if !r.config.S3.Available() {
			_, _ = r.run(context.Background(), "ROLLBACK;")
			return Result{}, &ExecutionError{Message: "S3 export publishing is not configured"}
		}
		if err := r.config.S3.Delete(ctx, staging); err != nil {
			_, _ = r.run(context.Background(), "ROLLBACK;")
			return Result{}, &ExecutionError{Message: fmt.Sprintf("prepare export staging failed: %v", err)}
		}
		defer func() {
			if cleanupErr := r.config.S3.Delete(context.WithoutCancel(ctx), staging); cleanupErr != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("cleanup staging object: %w", cleanupErr))
			}
		}()
	}

	lines, err := r.run(ctx, script)
	if err != nil && request.IdempotencyKey != "" {
		_, _ = r.run(context.Background(), "ROLLBACK;")
	}
	if err != nil {
		return Result{}, err
	}
	result, err := decodeResult(lines, int(r.config.MaxResultRows))
	if err != nil && !r.config.ReadOnly {
		_, _ = r.run(context.Background(), "ROLLBACK;")
	}
	if err != nil {
		return result, err
	}
	if request.Export != nil {
		final, _ := request.Parameters[0].(string)
		staging := stagingURI(final, request.Export.OperationKey)
		if !r.config.S3.Available() {
			_, _ = r.run(context.Background(), "ROLLBACK;")
			return Result{}, &ExecutionError{Message: "S3 export publishing is not configured"}
		}
		if err := r.config.S3.Publish(ctx, final, staging, request.Export.OperationKey); err != nil {
			_, _ = r.run(context.Background(), "ROLLBACK;")
			return Result{}, &ExecutionError{Message: fmt.Sprintf("publish export failed: %v", err)}
		}
		if err := r.commit(ctx, "UPDATE "+idempotencyTable(r.config.TargetType)+
			" SET completed_at = now() WHERE job_key = "+sqlStringLiteral(request.IdempotencyKey)+
			";\nCOMMIT;"); err != nil {
			return Result{}, err
		}
	} else if !r.config.ReadOnly {
		if err := r.commit(ctx, "COMMIT;"); err != nil {
			return Result{}, err
		}
	}
	return result, nil
}

// commit is sent on its own, only after the transaction body produced no errors:
// DuckDB keeps executing a script after a failed statement, so a COMMIT inside the
// script would persist whatever happened to succeed.
func (r *Runner) commit(ctx context.Context, script string) error {
	lines, err := r.run(ctx, script)
	if err == nil {
		_, err = decodeResult(lines, int(r.config.MaxResultRows))
	}
	if err != nil {
		_, _ = r.run(context.Background(), "ROLLBACK;")
	}
	return err
}

func stringParameter(parameters []any, index int) string {
	if index < 0 || index >= len(parameters) {
		return ""
	}
	value, _ := parameters[index].(string)
	return value
}

func stagingURI(final, operation string) string {
	parsed, _ := url.Parse(final)
	sum := sha256.Sum256([]byte(operation))
	parsed.Path += ".staging-" + hex.EncodeToString(sum[:])[:16]
	return parsed.String()
}

func validateStatementProgress(progress *StatementProgress, incremental *IncrementalProgress) error {
	for _, candidate := range []*StatementProgress{progress} {
		if candidate != nil &&
			(!safeIdentifier.MatchString(candidate.Schema) ||
				!safeIdentifier.MatchString(candidate.Table)) {
			return fmt.Errorf("statement progress identifiers are invalid")
		}
	}
	if incremental != nil &&
		(!safeIdentifier.MatchString(incremental.Schema) ||
			!safeIdentifier.MatchString(incremental.Table) ||
			!safeIdentifier.MatchString(incremental.WatermarkColumn) ||
			!safeIdentifier.MatchString(incremental.TieBreakerColumn) ||
			strings.TrimSpace(incremental.CheckpointKey) == "") {
		return fmt.Errorf("incremental checkpoint settings are invalid")
	}
	if incremental != nil {
		seen := make(map[string]bool, len(incremental.MergeColumns))
		if len(incremental.MergeColumns) > 16 {
			return fmt.Errorf("incremental merge columns exceed the limit")
		}
		for _, column := range incremental.MergeColumns {
			if !safeIdentifier.MatchString(column) || seen[column] {
				return fmt.Errorf("incremental merge columns are invalid")
			}
			seen[column] = true
		}
	}
	return nil
}

func statementScript(
	sql, idempotencyKey, targetType string,
	remoteFilesystem bool,
	options ...any,
) string {
	var progress *StatementProgress
	var incremental *IncrementalProgress
	var export *ExportProgress
	for _, option := range options {
		switch value := option.(type) {
		case *StatementProgress:
			progress = value
		case *IncrementalProgress:
			incremental = value
		case *ExportProgress:
			// External object publication occurs after staging succeeds.
			export = value
		}
	}
	statements := make([]string, 0, 10)
	_ = remoteFilesystem
	if idempotencyKey == "" {
		statements = append(statements, "BEGIN TRANSACTION;")
	}
	if incremental != nil {
		statements = append(statements,
			"CREATE TABLE IF NOT EXISTS "+incrementalTable(targetType)+
				" (checkpoint_key VARCHAR, watermark VARCHAR NOT NULL, "+
				"tie_breaker VARCHAR NOT NULL, updated_at TIMESTAMPTZ);",
			"CREATE OR REPLACE TEMP TABLE __plugin_duckdb_import_watermark AS "+
				"SELECT watermark, tie_breaker FROM "+incrementalTable(targetType)+
				" WHERE checkpoint_key = "+sqlStringLiteral(incremental.CheckpointKey)+";",
			"CREATE OR REPLACE TEMP TABLE __plugin_duckdb_import_batch AS "+ensureStatement(sql),
		)
	}
	if progress != nil {
		qualifier := quoteSQLIdentifier(progress.Schema) + "." + quoteSQLIdentifier(progress.Table)
		before := "SELECT 0::BIGINT AS rows_before"
		if progress.Delta {
			before = "SELECT count(*)::BIGINT AS rows_before FROM " + qualifier
		}
		statements = append(statements,
			"CREATE OR REPLACE TEMP TABLE __plugin_duckdb_progress AS "+before+";",
		)
	}
	if incremental != nil {
		destination := quoteSQLIdentifier(incremental.Schema) + "." +
			quoteSQLIdentifier(incremental.Table)
		column := quoteSQLIdentifier(incremental.WatermarkColumn)
		tie := quoteSQLIdentifier(incremental.TieBreakerColumn)
		if len(incremental.MergeColumns) == 0 {
			statements = append(statements,
				"INSERT INTO "+destination+" SELECT * FROM __plugin_duckdb_import_batch;",
			)
		} else {
			matches := make([]string, 0, len(incremental.MergeColumns))
			for _, mergeColumn := range incremental.MergeColumns {
				column := quoteSQLIdentifier(mergeColumn)
				matches = append(matches, "target."+column+" = source."+column)
			}
			statements = append(statements,
				"CREATE TABLE IF NOT EXISTS "+destination+
					" AS SELECT * FROM __plugin_duckdb_import_batch LIMIT 0;",
				"DELETE FROM "+destination+" AS target USING "+
					"__plugin_duckdb_import_batch AS source WHERE "+
					strings.Join(matches, " AND ")+";",
				"INSERT INTO "+destination+
					" SELECT * FROM __plugin_duckdb_import_batch;",
			)
		}
		statements = append(statements,
			"DELETE FROM "+incrementalTable(targetType)+
				" WHERE checkpoint_key = "+sqlStringLiteral(incremental.CheckpointKey)+";",
			"INSERT INTO "+incrementalTable(targetType)+
				" (checkpoint_key, watermark, tie_breaker, updated_at) "+
				"SELECT "+sqlStringLiteral(incremental.CheckpointKey)+
				", CAST("+column+" AS VARCHAR), CAST("+tie+" AS VARCHAR), now() "+
				"FROM __plugin_duckdb_import_batch ORDER BY "+column+" DESC, "+tie+" DESC LIMIT 1;",
		)
	} else {
		statements = append(statements, ensureStatement(sql))
	}
	if idempotencyKey != "" && export == nil {
		statements = append(statements,
			"UPDATE "+idempotencyTable(targetType)+
				" SET completed_at = now() WHERE job_key = "+
				sqlStringLiteral(idempotencyKey)+";",
		)
	}
	if progress != nil {
		qualifier := quoteSQLIdentifier(progress.Schema) + "." + quoteSQLIdentifier(progress.Table)
		expression := "(SELECT count(*)::BIGINT FROM " + qualifier + ")"
		if export != nil {
			expression = "LEAST((SELECT count(*)::BIGINT FROM " + qualifier + "), " +
				strconv.FormatInt(export.RowLimit, 10) + "::BIGINT)"
		}
		if incremental != nil {
			expression = "(SELECT count(*)::BIGINT FROM __plugin_duckdb_import_batch)"
		}
		if progress.Delta && incremental == nil {
			expression += " - (SELECT rows_before FROM __plugin_duckdb_progress)"
		}
		statements = append(statements,
			"SELECT "+expression+" AS rowsAffected, 0::BIGINT AS bytesAffected, "+
				"false AS bytesKnown, true AS progressKnown;",
		)
	}
	return strings.Join(statements, "\n")
}

func incrementalTable(targetType string) string {
	if targetType == "ducklake" {
		return "lake.__plugin_duckdb_import_checkpoints"
	}
	return "main.__plugin_duckdb_import_checkpoints"
}

func bindStatement(sql string, parameters []string) (string, error) {
	if !SingleStatement(sql) {
		return "", fmt.Errorf("statement execution accepts exactly one SQL statement")
	}
	var result strings.Builder
	for i := 0; i < len(sql); {
		if sql[i] == '\'' || sql[i] == '"' {
			end := scanQuoted(sql, i, sql[i])
			result.WriteString(sql[i:end])
			i = end
			continue
		}
		if sql[i] != '$' || i+1 >= len(sql) || sql[i+1] < '0' || sql[i+1] > '9' {
			result.WriteByte(sql[i])
			i++
			continue
		}
		end := i + 1
		for end < len(sql) && sql[end] >= '0' && sql[end] <= '9' {
			end++
		}
		index, err := strconv.Atoi(sql[i+1 : end])
		if err != nil || index <= 0 || index > len(parameters) {
			return "", fmt.Errorf("parameter $%s is not provided", sql[i+1:end])
		}
		result.WriteString(parameters[index-1])
		i = end
	}
	return strings.TrimSpace(result.String()), nil
}

func SingleStatement(sql string) bool {
	terminator := -1
	for i := 0; i < len(sql); {
		switch sql[i] {
		case '\'', '"':
			i = scanQuoted(sql, i, sql[i])
		case ';':
			if terminator >= 0 || strings.TrimSpace(sql[i+1:]) != "" {
				return false
			}
			terminator = i
			i++
		default:
			i++
		}
	}
	return strings.TrimSpace(sql) != ""
}

func scanQuoted(sql string, start int, quote byte) int {
	for i := start + 1; i < len(sql); i++ {
		if sql[i] != quote {
			continue
		}
		if i+1 < len(sql) && sql[i+1] == quote {
			i++
			continue
		}
		return i + 1
	}
	return len(sql)
}

func queryScript(
	sql, execute string,
	readOnly bool,
	maxRows int64,
	idempotencyKey, targetType string,
) string {
	if !readOnly {
		statements := make([]string, 0, 6)
		if idempotencyKey == "" {
			statements = append(statements, "BEGIN TRANSACTION;")
		}
		if execute == "EXECUTE plugin_query;" && isDDL(sql) {
			// DuckDB cannot PREPARE DDL. The separate ";" survives a trailing comment.
			statements = append(statements, sql, ";")
		} else {
			statements = append(statements,
				"PREPARE plugin_query AS "+sql+";",
				execute,
				"DEALLOCATE PREPARE plugin_query;",
			)
		}
		if idempotencyKey != "" {
			statements = append(statements,
				"UPDATE "+idempotencyTable(targetType)+
					" SET completed_at = now() WHERE job_key = "+
					sqlStringLiteral(idempotencyKey)+";",
			)
		}
		return strings.Join(statements, "\n")
	}
	return strings.Join([]string{
		"BEGIN TRANSACTION READ ONLY;",
		"PREPARE plugin_query AS SELECT * FROM (" + sql + ") AS plugin_result LIMIT " +
			strconv.FormatInt(maxRows+1, 10) + ";",
		execute,
		"DEALLOCATE PREPARE plugin_query;",
		"ROLLBACK;",
	}, "\n")
}

func (r *Runner) beginIdempotentWrite(
	ctx context.Context,
	key string,
) (bool, error) {
	table := idempotencyTable(r.config.TargetType)
	lines, err := r.run(ctx, idempotencyBeginSQL(table, key))
	if err != nil {
		return false, err
	}
	inserted, err := decodeResult(lines, 1)
	if err != nil {
		_, _ = r.run(context.Background(), "ROLLBACK;")
		return false, err
	}
	if inserted.RowCount != 1 {
		_, _ = r.run(context.Background(), "ROLLBACK;")
		return false, fmt.Errorf("checkpoint admission returned an invalid result")
	}
	acquired, ok := inserted.Rows[0]["acquired"].(bool)
	if !ok {
		_, _ = r.run(context.Background(), "ROLLBACK;")
		return false, fmt.Errorf("checkpoint admission returned an invalid state")
	}
	if !acquired {
		_, rollbackErr := r.run(context.Background(), "ROLLBACK;")
		if rollbackErr != nil {
			return false, rollbackErr
		}
		return true, nil
	}
	return false, nil
}

func idempotencyBeginSQL(table, key string) string {
	literal := sqlStringLiteral(key)
	return strings.Join([]string{
		"BEGIN TRANSACTION;",
		"CREATE TABLE IF NOT EXISTS " + table +
			" (job_key VARCHAR, completed_at TIMESTAMPTZ);",
		"CREATE OR REPLACE TEMP TABLE __plugin_duckdb_job_admission AS " +
			"SELECT EXISTS (SELECT 1 FROM " + table + " WHERE job_key = " +
			literal + " AND completed_at IS NOT NULL) AS completed;",
		"DELETE FROM " + table + " WHERE job_key = " + literal +
			" AND completed_at IS NULL;",
		"INSERT INTO " + table +
			" (job_key) SELECT " + literal +
			" WHERE NOT (SELECT completed FROM __plugin_duckdb_job_admission);",
		"SELECT NOT completed AS acquired FROM __plugin_duckdb_job_admission;",
	}, "\n")
}

func idempotencyTable(targetType string) string {
	if targetType == "ducklake" {
		return "lake.__plugin_duckdb_job_checkpoints"
	}
	return "main.__plugin_duckdb_job_checkpoints"
}

func sqlStringLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func quoteSQLIdentifier(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

func (r *Runner) Close() error {
	_ = r.lockExecution(context.Background())
	defer r.unlockExecution()
	return r.stopLocked()
}

func (r *Runner) restart() error {
	_ = r.lockExecution(context.Background())
	defer r.unlockExecution()
	return r.restartLocked()
}

func (r *Runner) lockExecution(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return ErrCanceled
	}
	select {
	case r.execution <- struct{}{}:
		if err := ctx.Err(); err != nil {
			r.unlockExecution()
			return ErrCanceled
		}
		return nil
	case <-ctx.Done():
		return ErrCanceled
	}
}

func (r *Runner) unlockExecution() {
	<-r.execution
}

func (r *Runner) restartLocked() error {
	if err := r.stopLocked(); err != nil {
		return err
	}
	process, err := startProcess(r.config.DuckDBPath, r.config.LauncherPath)
	if err != nil {
		return err
	}
	r.process = process

	startup, err := startupSQL(r.config)
	if err != nil {
		_ = r.stopLocked()
		return fmt.Errorf("resolve startup SQL: %w", err)
	}
	lines, err := r.runProcess(context.Background(), process, startup)
	if err == nil {
		for _, line := range lines {
			if category := duckDBErrorCategory(line); category != "" {
				err = fmt.Errorf("DuckDB reported a startup %s: %s", category, SanitizeError(line))
				break
			}
		}
		if err == nil {
			return nil
		}
	}
	_ = r.stopLocked()
	return fmt.Errorf("initialize DuckDB session: %w", err)
}

func isDDL(sql string) bool {
	tokens := sqlTokens(sql)
	if len(tokens) == 0 {
		return false
	}
	switch strings.ToUpper(tokens[0]) {
	case "CREATE", "DROP", "ALTER":
		return true
	}
	return false
}

// hasDotCommand reports SQL the DuckDB CLI could read as its own command
// (.shell, .read, .output), which it only does at the start of a line.
func hasDotCommand(sql string) bool {
	return strings.HasPrefix(sql, ".") || strings.Contains(sql, "\n.")
}

func startupSQL(config RunnerConfig) (string, error) {
	startup := resourceLimitSQL(config.MaxMemoryBytes, config.MaxSpillBytes) +
		"\n" + runtimeConnectorExtensionsSQL +
		"\n" + runtimeSecretLockdownSQL
	if adapterStartup := strings.TrimSpace(config.StartupSQL); adapterStartup != "" {
		adapterStartup, err := resolveStartupFiles(adapterStartup, config.ConnectionPath)
		if err != nil {
			return "", err
		}
		startup += "\n" + ensureStatement(adapterStartup)
	}
	if config.TargetType == "ducklake" {
		// Without this, unqualified tables land in the worker's memory.
		startup += "\nUSE lake;"
	}
	return startup + "\n" + credentialVariableCleanupSQL(config.StartupSQL) + "\n" +
		runtimeFilesystemLockdownSQL, nil
}

var startupTextFile = regexp.MustCompile(`(?i)read_text\s*\(\s*'([^']*)'\s*\)`)

func resolveStartupFiles(sql, connectionPath string) (string, error) {
	root := filepath.Clean(connectionPath)
	if connectionPath == "" || root == "." {
		if startupTextFile.MatchString(sql) {
			return "", fmt.Errorf("startup SQL file references require a connection path")
		}
		return sql, nil
	}
	matches := startupTextFile.FindAllStringSubmatchIndex(sql, -1)
	var resolved strings.Builder
	last := 0
	for _, match := range matches {
		path := sql[match[2]:match[3]]
		clean := filepath.Clean(path)
		relative, err := filepath.Rel(root, clean)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("startup file %q is outside the connection Secret", path)
		}
		data, err := os.ReadFile(clean)
		if err != nil {
			return "", fmt.Errorf("read startup file %q: %w", path, err)
		}
		if strings.IndexByte(string(data), 0) >= 0 {
			return "", fmt.Errorf("startup file %q contains NUL", path)
		}
		resolved.WriteString(sql[last:match[0]])
		resolved.WriteString("(SELECT ")
		resolved.WriteString(sqlStringLiteral(string(data)))
		resolved.WriteString(" AS content)")
		last = match[1]
	}
	resolved.WriteString(sql[last:])
	return resolved.String(), nil
}

func credentialVariableCleanupSQL(startup string) string {
	seen := make(map[string]bool)
	tokens := sqlTokens(startup)
	for index := 0; index+2 < len(tokens); index++ {
		if strings.EqualFold(tokens[index], "SET") &&
			strings.EqualFold(tokens[index+1], "VARIABLE") {
			name := strings.ToLower(tokens[index+2])
			if validIdentifier(name) {
				seen[name] = true
			}
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	lines := make([]string, 0, len(names))
	for _, name := range names {
		lines = append(lines, "RESET VARIABLE "+name+";")
	}
	return strings.Join(lines, "\n")
}

func validIdentifier(value string) bool {
	if value == "" || !(value[0] == '_' || value[0] >= 'a' && value[0] <= 'z') {
		return false
	}
	for index := 1; index < len(value); index++ {
		ch := value[index]
		if !(ch == '_' || ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9') {
			return false
		}
	}
	return true
}

func (r *Runner) run(ctx context.Context, script string) ([]string, error) {
	process := r.process
	lines, err := r.runProcess(ctx, process, script)
	if err == nil {
		return lines, nil
	}
	if errors.Is(err, ErrCanceled) {
		_ = r.restartLocked()
		return nil, ErrCanceled
	}
	_ = r.restartLocked()
	return nil, err
}

func (r *Runner) runProcess(ctx context.Context, process *duckProcess, script string) ([]string, error) {
	marker, err := randomMarker()
	if err != nil {
		return nil, fmt.Errorf("create query marker: %w", err)
	}
	desired := `[{"` + markerColumn + `":"` + marker + `"}]`
	// .print instead of a SELECT: after some errors DuckDB aborts the transaction
	// and rejects every statement until ROLLBACK. The lone ";" closes a statement
	// left open by a trailing line comment.
	command := ensureStatement(script) + "\n;\n.print " + desired + "\n"
	if _, err := io.WriteString(process.input, command); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}

	lines := make([]string, 0)
	outputBytes := 0
	oversizedOutput := false
	for {
		select {
		case <-ctx.Done():
			_ = process.command.Process.Kill()
			return nil, ErrCanceled
		case err := <-process.done:
			process.done <- err
			return nil, fmt.Errorf("%w: DuckDB process exited: %v", ErrUnavailable, err)
		case line, ok := <-process.lines:
			if !ok {
				return nil, ErrUnavailable
			}
			if line.value == desired {
				if oversizedOutput {
					return nil, &ExecutionError{Message: outputTooLarge}
				}
				return lines, nil
			}
			if line.oversized {
				oversizedOutput = true
				continue
			}
			outputBytes += len(line.value) + 1
			if outputBytes > maxDuckDBOutput {
				oversizedOutput = true
				continue
			}
			if !oversizedOutput {
				lines = append(lines, line.value)
			}
		}
	}
}

func (r *Runner) stopLocked() error {
	if r.process == nil {
		return nil
	}
	process := r.process
	r.process = nil
	close(process.stop)
	_ = process.input.Close()
	_ = process.command.Process.Kill()
	<-process.done
	return nil
}

func startProcess(path, launcher string) (*duckProcess, error) {
	var command *exec.Cmd
	args := []string{"-json", "-batch", "-no-init"}
	if launcher == "" {
		command = exec.Command(path, args...)
	} else {
		command = exec.Command(launcher, append([]string{path}, args...)...)
	}
	command.Env = append(os.Environ(), "DUCKDB_SANDBOX=1")
	input, err := command.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("open DuckDB stdin: %w", err)
	}
	output, writer, err := os.Pipe()
	if err != nil {
		_ = input.Close()
		return nil, fmt.Errorf("open DuckDB output pipe: %w", err)
	}
	command.Stdout = writer
	command.Stderr = writer
	if err := command.Start(); err != nil {
		_ = input.Close()
		_ = output.Close()
		_ = writer.Close()
		return nil, fmt.Errorf("start DuckDB: %w", err)
	}
	_ = writer.Close()

	process := &duckProcess{
		command: command,
		input:   input,
		lines:   make(chan processLine, 128),
		done:    make(chan error, 1),
		stop:    make(chan struct{}),
	}
	go func() {
		defer output.Close()
		defer close(process.lines)
		scanProcessOutput(output, process.lines, process.stop)
	}()
	go func() {
		process.done <- command.Wait()
	}()
	return process, nil
}

const outputTooLarge = "query result exceeds the response size limit"

func scanProcessOutput(reader io.Reader, lines chan<- processLine, stop <-chan struct{}) {
	buffered := bufio.NewReaderSize(reader, 64*1024)
	var line strings.Builder
	oversized := false
	for {
		fragment, err := buffered.ReadSlice('\n')
		if !oversized && line.Len()+len(fragment) <= maxDuckDBOutput {
			line.Write(fragment)
		} else {
			oversized = true
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if len(fragment) > 0 || line.Len() > 0 || oversized {
			value := strings.TrimSuffix(line.String(), "\n")
			select {
			case lines <- processLine{value: value, oversized: oversized}:
			case <-stop:
				return
			}
		}
		line.Reset()
		oversized = false
		if err != nil {
			return
		}
	}
}

func decodeResult(lines []string, maxRows int) (Result, error) {
	output := strings.TrimSpace(strings.Join(lines, "\n"))
	decoder := json.NewDecoder(strings.NewReader(output))
	decoder.UseNumber()
	rows := make([]map[string]any, 0)
	var firstRow json.RawMessage
	if output != "" {
		for {
			var batch []json.RawMessage
			err := decoder.Decode(&batch)
			next := make([]map[string]any, len(batch))
			for index := 0; err == nil && index < len(batch); index++ {
				row := json.NewDecoder(bytes.NewReader(batch[index]))
				row.UseNumber()
				err = row.Decode(&next[index])
			}
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				message := output
				if len(message) > maxErrorLength {
					message = message[:maxErrorLength] + "..."
				}
				return Result{}, &ExecutionError{Message: SanitizeError(message)}
			}
			rows = next
			if len(batch) > 0 {
				firstRow = batch[0]
			}
		}
	}
	if output == "" {
		return Result{Columns: []string{}, Rows: rows}, nil
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		message := output
		if len(message) > maxErrorLength {
			message = message[:maxErrorLength] + "..."
		}
		return Result{}, &ExecutionError{Message: message}
	}

	truncated := len(rows) > maxRows
	if truncated {
		rows = rows[:maxRows]
	}
	columns := make([]string, 0)
	if len(rows) > 0 {
		columns = objectKeys(firstRow)
	}
	result := Result{
		Columns:   columns,
		Rows:      rows,
		RowCount:  len(rows),
		Truncated: truncated,
	}
	if len(rows) == 1 {
		if value, ok := numericInt64(rows[0]["rowsAffected"]); ok {
			result.RowsAffected = value
		}
		if value, ok := numericInt64(rows[0]["bytesAffected"]); ok {
			result.BytesAffected = value
		}
		result.BytesKnown, _ = rows[0]["bytesKnown"].(bool)
		result.ProgressKnown, _ = rows[0]["progressKnown"].(bool)
	}
	return result, nil
}

// objectKeys returns the keys of a JSON object in document order, which is the
// column order of the query. Decoding into a map loses it.
func objectKeys(object json.RawMessage) []string {
	keys := make([]string, 0)
	seen := make(map[string]bool)
	decoder := json.NewDecoder(bytes.NewReader(object))
	if _, err := decoder.Token(); err != nil {
		return keys
	}
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok || decoder.Decode(&json.RawMessage{}) != nil {
			break
		}
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	return keys
}

func numericInt64(value any) (int64, bool) {
	switch typed := value.(type) {
	case json.Number:
		number, err := typed.Int64()
		return number, err == nil
	case float64:
		return int64(typed), true
	default:
		return 0, false
	}
}

func parameterLiterals(parameters []any) ([]string, error) {
	literals := make([]string, 0, len(parameters))
	for index, parameter := range parameters {
		literal, err := parameterLiteral(parameter)
		if err != nil {
			return nil, fmt.Errorf("parameter %d: %w", index, err)
		}
		literals = append(literals, literal)
	}
	return literals, nil
}

func parameterLiteral(value any) (string, error) {
	switch typed := value.(type) {
	case nil:
		return "NULL", nil
	case string:
		if strings.IndexByte(typed, 0) >= 0 {
			return "", fmt.Errorf("NUL strings are not supported")
		}
		return "'" + strings.ReplaceAll(typed, "'", "''") + "'", nil
	case bool:
		return strconv.FormatBool(typed), nil
	case json.Number:
		number := typed.String()
		parsed, err := strconv.ParseFloat(number, 64)
		if err != nil || math.IsInf(parsed, 0) || math.IsNaN(parsed) {
			return "", fmt.Errorf("invalid number %q", number)
		}
		return number, nil
	case float64:
		if math.IsInf(typed, 0) || math.IsNaN(typed) {
			return "", fmt.Errorf("invalid number")
		}
		return strconv.FormatFloat(typed, 'g', -1, 64), nil
	case []any:
		items := make([]string, 0, len(typed))
		for _, item := range typed {
			encoded, err := parameterLiteral(item)
			if err != nil {
				return "", err
			}
			items = append(items, encoded)
		}
		return "[" + strings.Join(items, ", ") + "]", nil
	default:
		return "", fmt.Errorf("unsupported type %T", value)
	}
}

func randomMarker() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}

func ensureStatement(script string) string {
	script = strings.TrimSpace(script)
	if script != "" && !strings.HasSuffix(script, ";") {
		script += ";"
	}
	return script
}

func resourceLimitSQL(maxMemoryBytes, maxSpillBytes int64) string {
	return fmt.Sprintf(
		"SET extension_directory = '/home/nonroot/.duckdb/extensions';\n"+
			"SET temp_directory = '/tmp/duckdb-temp';\n"+
			"SET memory_limit = '%dB';\n"+
			"SET max_temp_directory_size = '%dB';",
		maxMemoryBytes,
		maxSpillBytes,
	)
}

func isDuckDBError(line string) bool {
	return duckDBErrorCategory(line) != ""
}

func duckDBErrorCategory(line string) string {
	for _, prefix := range []string{
		"Binder Error:",
		"Catalog Error:",
		"Connection Error:",
		"Conversion Error:",
		"Invalid Input Error:",
		"IO Error:",
		"Parser Error:",
		"TransactionContext Error:",
	} {
		if strings.HasPrefix(strings.TrimSpace(line), prefix) {
			return strings.TrimSuffix(prefix, ":")
		}
	}
	return ""
}

// SanitizeError redacts literals and credentials from a DuckDB error.
func SanitizeError(line string) string {
	line = strings.TrimSpace(line)
	var result strings.Builder
	var quote byte
	for i := 0; i < len(line); i++ {
		current := line[i]
		if quote == 0 && (current == '\'' || current == '"') {
			quote = current
			result.WriteString("<redacted>")
			continue
		}
		if quote != 0 {
			if current == quote {
				if i+1 < len(line) && line[i+1] == quote {
					i++
					continue
				}
				quote = 0
			}
			continue
		}
		result.WriteByte(current)
	}
	redacted := credentialAssignment.ReplaceAllString(result.String(), "$1=<redacted>")
	redacted = credentialURL.ReplaceAllString(redacted, "<redacted>")
	if len(redacted) > 512 {
		return redacted[:512] + "..."
	}
	return redacted
}
