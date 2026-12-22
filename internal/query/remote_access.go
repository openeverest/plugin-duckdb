package query

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"
	"unicode"
)

var remoteFunctions = map[string]bool{
	"duckdb_databases": true,
	"duckdb_secrets":   true,
	"duckdb_settings":  true,
	"duckdb_variables": true,
	"getvariable":      true,
	"glob":             true,
	"http_get":         true,
	"postgres_query":   true,
	"postgres_scan":    true,
	"query":            true,
	"read_blob":        true,
	"read_csv":         true,
	"read_csv_auto":    true,
	"read_json":        true,
	"read_json_auto":   true,
	"read_parquet":     true,
	"read_text":        true,
	"url":              true,
}

var lookupHost = net.DefaultResolver.LookupIP

func validateRemoteAccess(ctx context.Context, request Request, parameters []string) error {
	if request.LocalUpload {
		return nil
	}
	if command := firstExtensionCommand(request.SQL); command != "" {
		return fmt.Errorf("extension command %s is not available to client or job queries", command)
	}
	if request.Connector != "" {
		if !request.TrustedJob {
			return fmt.Errorf("connector capability requires the job workload")
		}
		if !request.Statement || len(parameters) == 0 {
			return fmt.Errorf("remote connector capability requires one statement and a source parameter")
		}
		return validateExpandedConnector(ctx, request)
	}
	if !request.RemoteFilesystem {
		if function := firstRemoteFunction(request.SQL); function != "" {
			return fmt.Errorf("remote function %s is not available to client queries", function)
		}
		if scheme := firstRemoteScheme(request.SQL); scheme != "" {
			return fmt.Errorf("remote %s URLs are not available to client queries", scheme)
		}
		return nil
	}
	if !request.Statement || len(parameters) == 0 {
		return fmt.Errorf("remote connector capability requires one statement and a source parameter")
	}
	return validateApprovedConnector(ctx, request.SQL, request.Parameters)
}

func firstExtensionCommand(sql string) string {
	tokens := sqlTokens(sql)
	for _, token := range tokens {
		switch strings.ToUpper(token) {
		case "LOAD", "INSTALL":
			return strings.ToUpper(token)
		}
	}
	return ""
}

func validateExpandedConnector(ctx context.Context, request Request) error {
	normalized := strings.ToLower(strings.Join(sqlTokens(request.SQL), ""))
	normalized = strings.TrimSuffix(normalized, ";")
	switch request.Connector {
	case "Postgres":
		return validateApprovedPostgres(ctx, request.Parameters, normalized, request.Incremental != nil)
	case "Parquet":
		return validateFileConnectorShape(ctx, request.Parameters, normalized, "read_parquet($1)", 1)
	case "CSV":
		return validateFileConnectorShape(ctx, request.Parameters, normalized, "read_csv($1,delim=$2,header=$3)", 3)
	case "JSON":
		return validateFileConnectorShape(ctx, request.Parameters, normalized, "read_json_auto($1,format=$2)", 2)
	case "Export":
		if request.Export == nil || len(request.Parameters) != 1 ||
			!strings.HasPrefix(normalized, "copy(select*from") ||
			!strings.Contains(normalized, "limit") || !strings.Contains(normalized, ")to$1(format") {
			return fmt.Errorf("export connector SQL shape is invalid")
		}
		raw, ok := request.Parameters[0].(string)
		if !ok || !publicRemoteURL(ctx, raw, false) {
			return fmt.Errorf("export destination is not approved")
		}
		return nil
	default:
		return fmt.Errorf("unsupported connector capability %q", request.Connector)
	}
}

func validateApprovedPostgres(
	ctx context.Context,
	parameters []any,
	normalized string,
	incremental bool,
) error {
	if len(parameters) != 3 && !(incremental && len(parameters) == 5) {
		return fmt.Errorf("Postgres connector parameter count is invalid")
	}
	raw, ok := parameters[0].(string)
	if !ok || !publicRemoteURL(ctx, raw, true) {
		return fmt.Errorf("Postgres connector source is not approved")
	}
	if !strings.Contains(normalized, "postgres_scan($1,$2,$3)") {
		return fmt.Errorf("Postgres connector SQL shape is invalid")
	}
	if incremental {
		if !strings.HasPrefix(normalized, "select*from") ||
			!strings.Contains(normalized, "where") ||
			!strings.Contains(normalized, "orderby") ||
			!strings.Contains(normalized, "limit") {
			return fmt.Errorf("incremental Postgres connector SQL shape is invalid")
		}
		return nil
	}
	return nil
}

func validateFileConnectorShape(
	ctx context.Context,
	parameters []any,
	normalized, source string,
	expected int,
) error {
	if len(parameters) != expected ||
		(!strings.HasPrefix(normalized, "createtable") &&
			!strings.HasPrefix(normalized, "insertinto")) ||
		!strings.Contains(normalized, "select*from"+source) ||
		!strings.Contains(normalized, "limit") {
		return fmt.Errorf("file connector SQL shape is invalid")
	}
	raw, ok := parameters[0].(string)
	if !ok || !publicRemoteURL(ctx, raw, false) {
		return fmt.Errorf("file connector source is not an approved destination")
	}
	return nil
}

func firstRemoteFunction(sql string) string {
	tokens := sqlTokens(sql)
	for index := 0; index+1 < len(tokens); index++ {
		name := strings.ToLower(tokens[index])
		if remoteFunctions[name] && tokens[index+1] == "(" {
			return name
		}
	}
	return ""
}

func firstRemoteScheme(sql string) string {
	lower := strings.ToLower(sql)
	for _, scheme := range []string{"http://", "https://", "s3://", "r2://", "gs://", "gcs://", "azure://", "az://", "abfs://", "abfss://"} {
		if strings.Contains(lower, scheme) {
			return strings.TrimSuffix(scheme, "://")
		}
	}
	return ""
}

func validateApprovedConnector(ctx context.Context, sql string, parameters []any) error {
	normalized := normalizeConnectorSQL(sql)
	normalized = strings.TrimSuffix(normalized, ";")
	parquet := approvedConnectorShape(normalized, "read_parquet($1)")
	postgres := approvedConnectorShape(normalized, "postgres_scan($1,$2,$3)")
	switch {
	case parquet:
		if len(parameters) != 1 {
			return fmt.Errorf("Parquet connector requires exactly one source parameter")
		}

		raw, ok := parameters[0].(string)
		if !ok || !publicRemoteURL(ctx, raw, false) {
			return fmt.Errorf("Parquet connector source is not an approved public remote destination")
		}
		return nil
	case postgres:
		if len(parameters) != 3 {
			return fmt.Errorf("Postgres connector requires exactly three parameters")
		}
		raw, ok := parameters[0].(string)
		if !ok || !publicRemoteURL(ctx, raw, true) {
			return fmt.Errorf("Postgres connector source is not an approved destination")
		}
		return nil
	default:
		return fmt.Errorf("remote connector capability rejected unrecognized SQL")
	}
}

func approvedConnectorShape(sql, source string) bool {
	parts := []string{"createtable", "insertinto"}
	suffix := "select*from" + source
	for _, prefix := range parts {
		if !strings.HasPrefix(sql, prefix) {
			continue
		}
		separator := "as"
		if prefix == "insertinto" {
			separator = ""
		}
		index := strings.Index(sql, separator+suffix)
		return index > len(prefix) && index+len(separator)+len(suffix) == len(sql)
	}
	return false
}

func normalizeConnectorSQL(sql string) string {
	tokens := sqlTokens(sql)
	return strings.ToLower(strings.Join(tokens, ""))
}

func publicRemoteURL(ctx context.Context, raw string, allowPrivateConnector bool) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" {
		return false
	}
	switch strings.ToLower(parsed.Scheme) {
	case "postgres", "postgresql":
		return parsed.Hostname() != "" &&
			(allowPrivateConnector || publicHostname(ctx, parsed.Hostname()))
	case "s3", "r2", "gs", "gcs", "azure", "az", "abfs", "abfss":
		return parsed.Host != ""
	case "http", "https":
		if parsed.Hostname() == "" || parsed.User != nil {
			return false
		}
		return parsed.Scheme == "https" && publicHostname(ctx, parsed.Hostname())
	default:
		return false
	}
}

func publicHostname(ctx context.Context, host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return publicIP(ip)
	}
	if strings.Contains(host, ":") {
		return false
	}
	addresses, err := lookupHost(ctx, "ip", host)
	if err != nil || len(addresses) == 0 {
		return false
	}
	for _, address := range addresses {
		if !publicIP(address) {
			return false
		}
	}
	return true
}

func publicIP(ip net.IP) bool {
	return ip.IsGlobalUnicast() && !ip.IsPrivate() &&
		!ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !ip.IsLinkLocalMulticast()
}

func sqlTokens(sql string) []string {
	tokens := make([]string, 0)
	for index := 0; index < len(sql); {
		switch {
		case isSQLSpace(sql[index]):
			index++
		case sql[index] == '-' && index+1 < len(sql) && sql[index+1] == '-':
			index += 2
			for index < len(sql) && sql[index] != '\n' {
				index++
			}
		case sql[index] == '/' && index+1 < len(sql) && sql[index+1] == '*':
			index += 2
			depth := 1
			for index < len(sql) && depth > 0 {
				switch {
				case index+1 < len(sql) && sql[index:index+2] == "/*":
					depth++
					index += 2
				case index+1 < len(sql) && sql[index:index+2] == "*/":
					depth--
					index += 2
				default:
					index++
				}
			}
		case sql[index] == '\'' || sql[index] == '"':
			quote := sql[index]
			start := index
			index++
			for index < len(sql) {
				if sql[index] == quote {
					if index+1 < len(sql) && sql[index+1] == quote {
						index += 2
						continue
					}
					index++
					break
				}
				index++
			}
			tokens = append(tokens, sql[start:index])
		case unicode.IsLetter(rune(sql[index])) || sql[index] == '_':
			start := index
			for index < len(sql) && (unicode.IsLetter(rune(sql[index])) ||
				unicode.IsDigit(rune(sql[index])) || sql[index] == '_') {
				index++
			}
			tokens = append(tokens, sql[start:index])
		default:
			tokens = append(tokens, string(sql[index]))
			index++
		}
	}
	return tokens
}

func isSQLSpace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\f'
}
