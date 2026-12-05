package connection

import (
	"fmt"
	"sort"
	"strings"
	"unicode"

	corev1 "k8s.io/api/core/v1"
)

func validateStartupSQL(secret *corev1.Secret) (string, error) {
	if secret == nil {
		return "", fmt.Errorf("connection Secret is nil")
	}
	startupSQL := strings.TrimSpace(string(secret.Data[keyStartupSQL]))
	return validateStartupSQLText(startupSQL, secret)
}

func validateStartupSQLText(startupSQL string, secret *corev1.Secret) (string, error) {
	startupSQL = strings.TrimSpace(startupSQL)
	if secret == nil {
		return "", fmt.Errorf("connection Secret is nil")
	}
	if len(startupSQL) > maxStartupSQLLen {
		return "", fmt.Errorf(
			"connection Secret %q startup SQL exceeds %d bytes",
			secret.Name,
			maxStartupSQLLen,
		)
	}
	if strings.IndexByte(startupSQL, 0) >= 0 {
		return "", fmt.Errorf(
			"connection Secret %q startup SQL contains a NUL byte",
			secret.Name,
		)
	}
	if err := rejectEmbeddedCredentials(startupSQL, secret.Data); err != nil {
		return "", fmt.Errorf("connection Secret %q: %w", secret.Name, err)
	}
	return startupSQL, nil
}

func rejectEmbeddedCredentials(sql string, data map[string][]byte) error {
	literals := sqlLiterals(sql)
	keys := make([]string, 0, len(data))
	for key := range data {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	for _, key := range keys {
		value := data[key]
		if !isCredentialField(key) || len(value) == 0 {
			continue
		}
		credential := string(value)
		for _, literal := range literals {
			if literal == credential {
				return fmt.Errorf("startup SQL contains credential field %q", key)
			}
		}
	}
	return nil
}

func isCredentialField(key string) bool {
	normalized := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, key)

	return strings.Contains(normalized, "password") ||
		strings.Contains(normalized, "accesskey") ||
		strings.Contains(normalized, "secretaccess") ||
		strings.Contains(normalized, "credential") ||
		strings.Contains(normalized, "privatekey") ||
		strings.Contains(normalized, "token") ||
		strings.HasSuffix(normalized, "secret")
}

func sqlLiterals(sql string) []string {
	var literals []string
	for i := 0; i < len(sql); {
		switch {
		case sql[i] == '-' && i+1 < len(sql) && sql[i+1] == '-':
			i = skipLineComment(sql, i+2)
		case sql[i] == '/' && i+1 < len(sql) && sql[i+1] == '*':
			i = skipBlockComment(sql, i+2)
		case sql[i] == '\'':
			literal, next := readSingleQuotedLiteral(sql, i)
			if !isSecretReferenceCall(sql, i) {
				literals = append(literals, literal)
			}
			i = next
		case sql[i] == '$':
			literal, next, ok := readDollarQuotedLiteral(sql, i)
			if ok {
				if !isSecretReferenceCall(sql, i) {
					literals = append(literals, literal)
				}
				i = next
			} else {
				i++
			}
		case isNumericStart(sql, i):
			literal, next := readNumericLiteral(sql, i)
			literals = append(literals, literal)
			i = next
		default:
			i++
		}
	}
	return literals
}

func isSecretReferenceCall(sql string, literalStart int) bool {
	i := literalStart - 1
	for i >= 0 && isSQLSpace(sql[i]) {
		i--
	}
	if i < 0 || sql[i] != '(' {
		return false
	}
	i--
	for i >= 0 && isSQLSpace(sql[i]) {
		i--
	}
	end := i + 1
	for i >= 0 && isIdentifierByte(sql[i]) {
		i--
	}
	switch strings.ToLower(sql[i+1 : end]) {
	case "getvariable", "read_text":
		return true
	default:
		return false
	}
}

func isSQLSpace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\f'
}

func skipLineComment(sql string, i int) int {
	for i < len(sql) && sql[i] != '\n' && sql[i] != '\r' {
		i++
	}
	return i
}

func skipBlockComment(sql string, i int) int {
	depth := 1
	for i < len(sql) && depth > 0 {
		switch {
		case i+1 < len(sql) && sql[i] == '/' && sql[i+1] == '*':
			depth++
			i += 2
		case i+1 < len(sql) && sql[i] == '*' && sql[i+1] == '/':
			depth--
			i += 2
		default:
			i++
		}
	}
	return i
}

func readSingleQuotedLiteral(sql string, start int) (string, int) {
	escapeBackslash := start > 0 &&
		(sql[start-1] == 'e' || sql[start-1] == 'E') &&
		(start == 1 || !isIdentifierByte(sql[start-2]))
	var value strings.Builder
	for i := start + 1; i < len(sql); {
		if escapeBackslash && sql[i] == '\\' && i+1 < len(sql) {
			switch sql[i+1] {
			case 'n':
				value.WriteByte('\n')
			case 'r':
				value.WriteByte('\r')
			case 't':
				value.WriteByte('\t')
			case 'b':
				value.WriteByte('\b')
			case 'f':
				value.WriteByte('\f')
			default:
				value.WriteByte(sql[i+1])
			}
			i += 2
			continue
		}
		if sql[i] != '\'' {
			value.WriteByte(sql[i])
			i++
			continue
		}
		if i+1 < len(sql) && sql[i+1] == '\'' {
			value.WriteByte('\'')
			i += 2
			continue
		}
		return value.String(), i + 1
	}
	return value.String(), len(sql)
}

func readDollarQuotedLiteral(sql string, start int) (string, int, bool) {
	tagEnd := start + 1
	for tagEnd < len(sql) && (sql[tagEnd] == '_' ||
		sql[tagEnd] >= 'a' && sql[tagEnd] <= 'z' ||
		sql[tagEnd] >= 'A' && sql[tagEnd] <= 'Z' ||
		sql[tagEnd] >= '0' && sql[tagEnd] <= '9') {
		tagEnd++
	}
	if tagEnd >= len(sql) || sql[tagEnd] != '$' {
		return "", start, false
	}
	delimiter := sql[start : tagEnd+1]
	valueStart := tagEnd + 1
	valueEnd := strings.Index(sql[valueStart:], delimiter)
	if valueEnd < 0 {
		return "", start, false
	}
	return sql[valueStart : valueStart+valueEnd], valueStart + valueEnd + len(delimiter), true
}

func isNumericStart(sql string, i int) bool {
	if i > 0 && isIdentifierByte(sql[i-1]) {
		return false
	}
	return sql[i] >= '0' && sql[i] <= '9' ||
		(sql[i] == '+' || sql[i] == '-' || sql[i] == '.') &&
			i+1 < len(sql) &&
			sql[i+1] >= '0' && sql[i+1] <= '9'
}

func readNumericLiteral(sql string, start int) (string, int) {
	i := start
	if sql[i] == '+' || sql[i] == '-' {
		i++
	}
	for i < len(sql) {
		ch := sql[i]
		if ch >= '0' && ch <= '9' ||
			ch >= 'a' && ch <= 'f' ||
			ch >= 'A' && ch <= 'F' ||
			ch == '.' || ch == '_' || ch == '+' || ch == '-' ||
			ch == 'e' || ch == 'E' || ch == 'x' || ch == 'X' {
			i++
			continue
		}
		break
	}
	if i < len(sql) && isIdentifierByte(sql[i]) {
		return "", i
	}
	return sql[start:i], i
}

func isIdentifierByte(ch byte) bool {
	return ch == '_' || ch >= '0' && ch <= '9' ||
		ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= 0x80
}
