package query

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	maxErrorLength        = 4096
	maxDuckDBOutput       = 8 * 1024 * 1024
	markerColumn          = "__plugin_duckdb_marker__"
	runtimeLockdownSQL    = "SET disabled_filesystems = 'LocalFileSystem';"
	runtimeStartupPrelude = "SET temp_directory = '/tmp/duckdb';\n" +
		"SET extension_directory = '/tmp/duckdb/extensions';\n" +
		"SET secret_directory = '/tmp/duckdb/secrets';\n" +
		"SET allow_persistent_secrets = false;\n" +
		"SET allow_unredacted_secrets = false;"
)

var (
	ErrCanceled    = errors.New("query canceled")
	ErrUnavailable = errors.New("query runtime unavailable")
)

type Request struct {
	SQL        string `json:"sql"`
	Parameters []any  `json:"parameters,omitempty"`
}

type Result struct {
	Columns   []string         `json:"columns"`
	Rows      []map[string]any `json:"rows"`
	RowCount  int              `json:"rowCount"`
	Truncated bool             `json:"truncated"`
}

type Executor interface {
	Execute(context.Context, Request) (Result, error)
}

type RunnerConfig struct {
	DuckDBPath    string
	StartupSQL    string
	ReadOnly      bool
	MaxResultRows int64
}

type Runner struct {
	mu      sync.Mutex
	config  RunnerConfig
	process *duckProcess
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
	runner := &Runner{config: config}
	if err := runner.restart(); err != nil {
		return nil, err
	}
	return runner, nil
}

func (r *Runner) Execute(ctx context.Context, request Request) (Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return Result{}, ErrCanceled
	}
	if r.process == nil {
		if err := r.restartLocked(); err != nil {
			return Result{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
	}
	if r.config.ReadOnly {
		if violation := readOnlyViolation(request.SQL); violation != "" {
			return Result{}, &ReadOnlyError{Statement: violation}
		}
	}

	parameters, err := parameterLiterals(request.Parameters)
	if err != nil {
		return Result{}, &ExecutionError{Message: err.Error()}
	}
	script, err := buildQueryScript(
		request.SQL,
		parameters,
		r.config.ReadOnly,
		r.config.MaxResultRows,
	)
	if err != nil {
		return Result{}, &ExecutionError{Message: err.Error()}
	}

	lines, err := r.run(ctx, script)
	if err != nil {
		return Result{}, err
	}
	return decodeResult(lines, int(r.config.MaxResultRows))
}

func buildQueryScript(
	sql string,
	parameters []string,
	readOnly bool,
	maxRows int64,
) (string, error) {
	if hasMultipleStatements(sql) {
		return "", fmt.Errorf("query must contain exactly one SQL statement")
	}
	execute := "EXECUTE plugin_query"
	if len(parameters) != 0 {
		execute += "(" + strings.Join(parameters, ", ") + ")"
	}
	execute += ";"

	transaction := "BEGIN TRANSACTION"
	finish := "COMMIT;"
	prepare := "PREPARE plugin_query AS " + strings.TrimSpace(sql) + ";"
	deallocate := "DEALLOCATE PREPARE plugin_query;"
	if requiresDirectExecution(sql) {
		if len(parameters) != 0 {
			return "", fmt.Errorf("parameters are not supported for this statement type")
		}
		prepare = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(sql), ";")) + ";"
		execute = ""
		deallocate = ""
	}
	if readOnly || isRowQuery(sql) {
		transaction += " READ ONLY"
		finish = "ROLLBACK;"
		prepare = "PREPARE plugin_query AS SELECT * FROM (" + sql + ") AS plugin_result LIMIT " +
			strconv.FormatInt(maxRows+1, 10) + ";"
	}
	statements := []string{
		transaction + ";",
		prepare,
		execute,
		deallocate,
		finish,
	}
	return strings.Join(compactStatements(statements), "\n"), nil
}

func compactStatements(statements []string) []string {
	result := make([]string, 0, len(statements))
	for _, statement := range statements {
		if strings.TrimSpace(statement) != "" {
			result = append(result, statement)
		}
	}
	return result
}

func (r *Runner) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopLocked()
}

func (r *Runner) restart() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.restartLocked()
}

func (r *Runner) restartLocked() error {
	if err := r.stopLocked(); err != nil {
		return err
	}
	process, err := startProcess(r.config.DuckDBPath)
	if err != nil {
		return err
	}
	r.process = process

	startup := strings.TrimSpace(r.config.StartupSQL)
	if startup != "" {
		startup = runtimeStartupPrelude + "\n" + ensureStatement(startup) + "\n" + runtimeLockdownSQL
	} else {
		startup = runtimeStartupPrelude + "\n" + runtimeLockdownSQL
	}
	lines, err := r.runProcess(context.Background(), process, startup)
	if err == nil {
		for _, line := range lines {
			if isDuckDBError(line) {
				err = errors.New("DuckDB reported a startup error")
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
	command := ensureStatement(script) + "\nSELECT '" + marker + "' AS " + markerColumn + ";\n"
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

func startProcess(path string) (*duckProcess, error) {
	command := exec.Command(path, "-json", "-batch", "-no-init")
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
	if output != "" {
		if err := decoder.Decode(&rows); err != nil {
			message := output
			if len(message) > maxErrorLength {
				message = message[:maxErrorLength] + "..."
			}
			return Result{}, &ExecutionError{Message: message}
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
		for column := range rows[0] {
			columns = append(columns, column)
		}
		sort.Strings(columns)
	}
	return Result{
		Columns:   columns,
		Rows:      rows,
		RowCount:  len(rows),
		Truncated: truncated,
	}, nil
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

func isDuckDBError(line string) bool {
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
			return true
		}
	}
	return false
}
