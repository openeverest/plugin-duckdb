package query

import (
	"fmt"
	"strings"
	"unicode"
)

var disallowedReadOnlyStatements = map[string]struct{}{
	"ALTER":      {},
	"ANALYZE":    {},
	"ATTACH":     {},
	"BEGIN":      {},
	"CALL":       {},
	"CHECKPOINT": {},
	"COMMIT":     {},
	"COPY":       {},
	"CREATE":     {},
	"DELETE":     {},
	"DETACH":     {},
	"DROP":       {},
	"EXPORT":     {},
	"IMPORT":     {},
	"INSERT":     {},
	"INSTALL":    {},
	"LOAD":       {},
	"MERGE":      {},
	"PRAGMA":     {},
	"REPLACE":    {},
	"RESET":      {},
	"ROLLBACK":   {},
	"SET":        {},
	"TRUNCATE":   {},
	"UPDATE":     {},
	"UPSERT":     {},
	"USE":        {},
	"VACUUM":     {},
}

type ReadOnlyError struct {
	Statement string
}

func (e *ReadOnlyError) Error() string {
	return fmt.Sprintf("read-only query contains %s statement", e.Statement)
}

func readOnlyViolation(sql string) string {
	for _, token := range sqlTokens(sql) {
		upper := strings.ToUpper(token)
		if _, forbidden := disallowedReadOnlyStatements[upper]; forbidden {
			return upper
		}
	}
	return ""
}

func isRowQuery(sql string) bool {
	tokens := sqlTokens(sql)
	if len(tokens) == 0 {
		return false
	}
	switch strings.ToUpper(tokens[0]) {
	case "DESCRIBE", "EXPLAIN", "FROM", "SELECT", "SHOW", "SUMMARIZE", "TABLE", "VALUES":
		return true
	case "WITH":
		return !containsAny(tokens, []string{
			"DELETE", "INSERT", "MERGE", "REPLACE", "UPDATE", "UPSERT",
		})
	default:
		return false
	}
}

func requiresDirectExecution(sql string) bool {
	tokens := sqlTokens(sql)
	if len(tokens) == 0 {
		return false
	}
	switch strings.ToUpper(tokens[0]) {
	case "ALTER",
		"ANALYZE",
		"ATTACH",
		"BEGIN",
		"CALL",
		"CHECKPOINT",
		"COMMIT",
		"COPY",
		"CREATE",
		"DETACH",
		"DROP",
		"EXPORT",
		"IMPORT",
		"INSTALL",
		"LOAD",
		"PRAGMA",
		"RESET",
		"ROLLBACK",
		"SET",
		"TRUNCATE",
		"USE",
		"VACUUM":
		return true
	default:
		return false
	}
}

func containsAny(tokens, values []string) bool {
	accepted := make(map[string]struct{}, len(values))
	for _, value := range values {
		accepted[value] = struct{}{}
	}
	for _, token := range tokens {
		if _, found := accepted[strings.ToUpper(token)]; found {
			return true
		}
	}
	return false
}

func hasMultipleStatements(sql string) bool {
	separator := sqlStatementSeparator(sql)
	if separator < 0 {
		return false
	}
	return strings.TrimSpace(stripSQLCommentsAndQuotes(sql[separator+1:])) != ""
}

func sqlStatementSeparator(sql string) int {
	for index := 0; index < len(sql); {
		switch {
		case sql[index] == '\'' || sql[index] == '"':
			index = skipQuoted(sql, index, sql[index])
		case sql[index] == '-' && index+1 < len(sql) && sql[index+1] == '-':
			index = skipLine(sql, index+2)
		case sql[index] == '/' && index+1 < len(sql) && sql[index+1] == '*':
			index = skipBlockComment(sql, index+2)
		case sql[index] == ';':
			return index
		default:
			index++
		}
	}
	return -1
}

func stripSQLCommentsAndQuotes(sql string) string {
	var result strings.Builder
	for index := 0; index < len(sql); {
		switch {
		case sql[index] == '\'' || sql[index] == '"':
			index = skipQuoted(sql, index, sql[index])
		case sql[index] == '-' && index+1 < len(sql) && sql[index+1] == '-':
			index = skipLine(sql, index+2)
		case sql[index] == '/' && index+1 < len(sql) && sql[index+1] == '*':
			index = skipBlockComment(sql, index+2)
		default:
			result.WriteByte(sql[index])
			index++
		}
	}
	return result.String()
}

func sqlTokens(sql string) []string {
	tokens := make([]string, 0)
	for index := 0; index < len(sql); {
		switch {
		case sql[index] == '\'' || sql[index] == '"':
			index = skipQuoted(sql, index, sql[index])
		case sql[index] == '-' && index+1 < len(sql) && sql[index+1] == '-':
			index = skipLine(sql, index+2)
		case sql[index] == '/' && index+1 < len(sql) && sql[index+1] == '*':
			index = skipBlockComment(sql, index+2)
		case unicode.IsLetter(rune(sql[index])) || sql[index] == '_':
			start := index
			for index < len(sql) &&
				(unicode.IsLetter(rune(sql[index])) || unicode.IsDigit(rune(sql[index])) || sql[index] == '_') {
				index++
			}
			tokens = append(tokens, sql[start:index])
		default:
			index++
		}
	}
	return tokens
}

func skipQuoted(sql string, start int, quote byte) int {
	for index := start + 1; index < len(sql); index++ {
		if sql[index] != quote {
			continue
		}
		if index+1 < len(sql) && sql[index+1] == quote {
			index++
			continue
		}
		return index + 1
	}
	return len(sql)
}

func skipLine(sql string, start int) int {
	index := start
	for index < len(sql) && sql[index] != '\n' {
		index++
	}
	return index + 1
}

func skipBlockComment(sql string, start int) int {
	index := start
	for index+1 < len(sql) {
		if sql[index] == '*' && sql[index+1] == '/' {
			return index + 2
		}
		index++
	}
	return len(sql)
}
