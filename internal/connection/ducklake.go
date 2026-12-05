package connection

import (
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	duckdbv1alpha1 "github.com/openeverest/plugin-duckdb/api/v1alpha1"
)

const ducklakeConnectionMountPath = "/var/run/plugin-duckdb/connection"

var ducklakeRequiredKeys = []string{
	"revision",
	"attachSpec",
	"catalogHost",
	"catalogPort",
	"catalogDatabase",
	"catalogUsername",
	"catalogPassword",
	"metadataSchema",
	"dataPath",
	"storageEndpoint",
	"storageBucket",
	"storagePrefix",
	"storageAccessKeyId",
	"storageSecretAccess",
	"storageUseSSL",
	"storagePathStyle",
	"duckdbVersion",
}

type DucklakeAdapter struct{}

func (DucklakeAdapter) Name() string {
	return DuckLakeAdapter
}

func (DucklakeAdapter) Resolve(
	secret *corev1.Secret,
	endpoint *duckdbv1alpha1.DuckDBEndpoint,
) (ResolvedConnection, error) {
	resolved, err := resolveCommon(secret, endpoint)
	if err != nil {
		return ResolvedConnection{}, err
	}
	if resolved.TargetType != "ducklake" {
		return ResolvedConnection{}, fmt.Errorf(
			"connection Secret %q targetType is %q, expected %q",
			secret.Name,
			resolved.TargetType,
			"ducklake",
		)
	}

	fields, err := requiredSecretStrings(secret, ducklakeRequiredKeys)
	if err != nil {
		return ResolvedConnection{}, err
	}
	port, err := strconv.Atoi(fields["catalogPort"])
	if err != nil || port < 1 || port > 65535 {
		return ResolvedConnection{}, fmt.Errorf(
			"connection Secret %q has invalid catalogPort %q",
			secret.Name,
			fields["catalogPort"],
		)
	}
	useSSL, err := strconv.ParseBool(fields["storageUseSSL"])
	if err != nil {
		return ResolvedConnection{}, fmt.Errorf(
			"connection Secret %q has invalid storageUseSSL %q",
			secret.Name,
			fields["storageUseSSL"],
		)
	}
	pathStyle, err := strconv.ParseBool(fields["storagePathStyle"])
	if err != nil {
		return ResolvedConnection{}, fmt.Errorf(
			"connection Secret %q has invalid storagePathStyle %q",
			secret.Name,
			fields["storagePathStyle"],
		)
	}

	startupSQL, err := validatedStartupSQL(secret)
	if err != nil {
		return ResolvedConnection{}, err
	}
	if startupSQL == "" {
		startupSQL, err = ducklakeStartupSQL(fields, port, useSSL, pathStyle)
		if err != nil {
			return ResolvedConnection{}, err
		}
	} else {
		for _, sensitiveKey := range []string{
			"catalogPassword",
			"storageAccessKeyId",
			"storageSecretAccess",
		} {
			value := fields[sensitiveKey]
			if value != "" && strings.Contains(startupSQL, value) {
				return ResolvedConnection{}, fmt.Errorf(
					"connection Secret %q startup SQL contains credential field %q",
					secret.Name,
					sensitiveKey,
				)
			}
		}
	}
	if len(startupSQL) > maxStartupSQLLen {
		return ResolvedConnection{}, fmt.Errorf(
			"connection Secret %q startup SQL exceeds %d bytes",
			secret.Name,
			maxStartupSQLLen,
		)
	}

	resolved.Startup.SQL = startupSQL
	resolved.SecretMount.Name = secret.Name
	return resolved, nil
}

func requiredSecretStrings(secret *corev1.Secret, keys []string) (map[string]string, error) {
	fields := make(map[string]string, len(keys))
	for _, key := range keys {
		value := strings.TrimSpace(string(secret.Data[key]))
		if value == "" {
			return nil, fmt.Errorf("connection Secret %q is missing %q", secret.Name, key)
		}
		if strings.IndexByte(value, 0) >= 0 {
			return nil, fmt.Errorf("connection Secret %q field %q contains a NUL byte", secret.Name, key)
		}
		fields[key] = value
	}
	return fields, nil
}

func ducklakeStartupSQL(fields map[string]string, port int, useSSL, pathStyle bool) (string, error) {
	attachSpec := fmt.Sprintf(
		"ATTACH 'ducklake:postgres:' AS lake (DATA_PATH %s, META_SECRET 'catalog_secret', METADATA_SCHEMA %s, DATA_INLINING_ROW_LIMIT 0)",
		sqlLiteral(fields["dataPath"]),
		sqlLiteral(fields["metadataSchema"]),
	)
	if strings.TrimSpace(fields["attachSpec"]) != attachSpec {
		return "", fmt.Errorf(
			"provider attachSpec is inconsistent with its published structured fields",
		)
	}

	region := strings.TrimSpace(fields["storageRegion"])
	regionClause := ""
	if region != "" {
		regionClause = "\n  REGION " + sqlLiteral(region) + ","
	}
	return strings.Join([]string{
		"INSTALL httpfs",
		"INSTALL postgres",
		"INSTALL ducklake",
		"LOAD httpfs",
		"LOAD postgres",
		"LOAD ducklake",
		"SET VARIABLE catalog_password = (SELECT trim(content) FROM read_text(" +
			sqlLiteral(secretKeyPath("catalogPassword")) + "))",
		"SET VARIABLE storage_access_key = (SELECT trim(content) FROM read_text(" +
			sqlLiteral(secretKeyPath("storageAccessKeyId")) + "))",
		"SET VARIABLE storage_secret_key = (SELECT trim(content) FROM read_text(" +
			sqlLiteral(secretKeyPath("storageSecretAccess")) + "))",
		"CREATE SECRET catalog_secret (\n" +
			"  TYPE postgres,\n" +
			"  HOST " + sqlLiteral(fields["catalogHost"]) + ",\n" +
			"  PORT " + strconv.Itoa(port) + ",\n" +
			"  DATABASE " + sqlLiteral(fields["catalogDatabase"]) + ",\n" +
			"  USER " + sqlLiteral(fields["catalogUsername"]) + ",\n" +
			"  PASSWORD getvariable('catalog_password')\n" +
			")",
		"CREATE SECRET storage_secret (\n" +
			"  TYPE s3,\n" +
			"  KEY_ID getvariable('storage_access_key'),\n" +
			"  SECRET getvariable('storage_secret_key')," +
			regionClause + "\n" +
			"  ENDPOINT " + sqlLiteral(fields["storageEndpoint"]) + ",\n" +
			"  URL_STYLE " + sqlLiteral(boolChoice(pathStyle, "path", "vhost")) + ",\n" +
			"  USE_SSL " + strconv.FormatBool(useSSL) + "\n" +
			")",
		attachSpec,
	}, ";\n") + ";", nil
}

func secretKeyPath(key string) string {
	return ducklakeConnectionMountPath + "/" + key
}

func sqlLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func boolChoice(value bool, yes, no string) string {
	if value {
		return yes
	}
	return no
}
