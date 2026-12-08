package s3publish

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strings"
	"time"
)

type Config struct {
	Endpoint        string
	Region          string
	AccessKeyID     string
	SecretAccessKey string
	UseSSL          bool
	PathStyle       bool
	Bucket          string
	Client          *http.Client
}

func Load(directory string) (Config, error) {
	read := func(name string) (string, error) {
		value, err := os.ReadFile(path.Join(directory, name))
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(value)), nil
	}
	access, err := read("storageAccessKeyId")
	if err != nil {
		return Config{}, err
	}
	secret, err := read("storageSecretAccess")
	if err != nil {
		return Config{}, err
	}
	endpoint, err := read("storageEndpoint")
	if err != nil {
		return Config{}, err
	}
	ssl, _ := read("storageUseSSL")
	style, _ := read("storagePathStyle")
	bucket, _ := read("storageBucket")
	config := Config{
		Endpoint: endpoint, Region: "us-east-1",
		AccessKeyID: access, SecretAccessKey: secret,
		UseSSL: ssl == "true", PathStyle: style == "true", Bucket: bucket,
	}
	ca, err := os.ReadFile(path.Join(directory, "storageCABundle"))
	if err == nil {
		roots, err := x509.SystemCertPool()
		if err != nil || roots == nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(ca) {
			return Config{}, fmt.Errorf("storage CA bundle is invalid")
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		tlsConfig := &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    roots,
		}
		transport.TLSClientConfig = tlsConfig
		config.Client = &http.Client{
			Timeout: 30 * time.Second, Transport: transport,
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Config{}, err
	}
	return config, nil
}

func (c Config) Available() bool {
	return c.Endpoint != "" && c.AccessKeyID != "" && c.SecretAccessKey != "" && c.Bucket != ""
}

func (c Config) Publish(
	ctx context.Context, finalURI, stagingURI, operation string,
) (resultErr error) {
	final, err := parseS3(finalURI)
	if err != nil {
		return err
	}
	staging, err := parseS3(stagingURI)
	if err != nil {
		return err
	}
	if final.bucket != staging.bucket {
		return fmt.Errorf("staging and final S3 buckets differ")
	}
	if final.bucket != c.Bucket {
		return fmt.Errorf("export bucket is not configured for this target")
	}
	defer func() {
		if cleanupErr := c.Delete(context.WithoutCancel(ctx), stagingURI); cleanupErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("cleanup staging object: %w", cleanupErr))
		}
	}()
	response, err := c.do(ctx, http.MethodHead, final, nil, "")
	if err == nil {
		switch response.StatusCode {
		case http.StatusOK:
			_ = response.Body.Close()
			if response.Header.Get("X-Amz-Meta-Plugin-Duckdb-Operation") == operation {
				return nil
			}
			return fmt.Errorf("export destination already exists")
		case http.StatusNotFound:
			_ = response.Body.Close()
		default:
			_ = response.Body.Close()
			return fmt.Errorf("check export destination returned %d", response.StatusCode)
		}
	} else {
		return err
	}
	headers := map[string]string{
		"X-Amz-Copy-Source":                  "/" + staging.bucket + "/" + staging.key,
		"X-Amz-Metadata-Directive":           "REPLACE",
		"X-Amz-Meta-Plugin-Duckdb-Operation": operation,
		"If-None-Match":                      "*",
	}
	response, err = c.do(ctx, http.MethodPut, final, nil, "", headers)
	if err != nil {
		return err
	}
	bodyBytes, _ := io.ReadAll(io.LimitReader(response.Body, 1024*1024))
	_ = response.Body.Close()
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		if bytes.Contains(bodyBytes, []byte("<Error>")) {
			return fmt.Errorf("publish export returned an object-copy error")
		}
		return nil
	}
	if response.StatusCode == http.StatusPreconditionFailed {
		check, checkErr := c.do(ctx, http.MethodHead, final, nil, "")
		if checkErr == nil && check.StatusCode == http.StatusOK &&
			check.Header.Get("X-Amz-Meta-Plugin-Duckdb-Operation") == operation {
			_ = check.Body.Close()
			return nil
		}
		if check != nil {
			_ = check.Body.Close()
		}
		return fmt.Errorf("export destination was published concurrently by another operation")
	}
	return fmt.Errorf("publish export returned %d", response.StatusCode)
}

func (c Config) Delete(ctx context.Context, uri string) error {
	object, err := parseS3(uri)
	if err != nil {
		return err
	}
	response, err := c.do(ctx, http.MethodDelete, object, nil, "")
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1024))
	_ = response.Body.Close()
	if response.StatusCode >= http.StatusBadRequest && response.StatusCode != http.StatusNotFound {
		return fmt.Errorf("delete S3 object returned %d", response.StatusCode)
	}
	return nil
}

type object struct {
	bucket string
	key    string
}

func parseS3(raw string) (object, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "s3" || parsed.Host == "" || parsed.Path == "" {
		return object{}, fmt.Errorf("S3 URI is invalid")
	}
	return object{bucket: parsed.Host, key: strings.TrimPrefix(parsed.EscapedPath(), "/")}, nil
}

func (c Config) do(
	ctx context.Context,
	method string,
	object object,
	body io.Reader,
	payloadHash string,
	extra ...map[string]string,
) (*http.Response, error) {
	now := time.Now().UTC()
	u, err := c.objectURL(object)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Host", u.Host)
	request.Header.Set("X-Amz-Date", now.Format("20060102T150405Z"))
	if payloadHash == "" {
		payloadHash = hash("")
	}
	request.Header.Set("X-Amz-Content-Sha256", payloadHash)
	for _, values := range extra {
		for key, value := range values {
			request.Header.Set(key, value)
		}
	}
	request.Header.Set("Authorization", c.authorization(request, now, payloadHash))
	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return client.Do(request)
}

func (c Config) objectURL(object object) (*url.URL, error) {
	scheme := "http"
	if c.UseSSL {
		scheme = "https"
	}
	endpoint := c.Endpoint
	if strings.Contains(endpoint, "://") {
		parsed, err := url.Parse(endpoint)
		if err != nil {
			return nil, err
		}
		scheme = parsed.Scheme
		endpoint = parsed.Host + parsed.EscapedPath()
	}
	host := strings.TrimSuffix(endpoint, "/")
	objectPath := "/" + object.bucket + "/" + object.key
	if !c.PathStyle {
		host = object.bucket + "." + host
		objectPath = "/" + object.key
	}
	return url.Parse(scheme + "://" + host + objectPath)
}

func (c Config) authorization(request *http.Request, now time.Time, payloadHash string) string {
	headers := []string{}
	canonical := map[string]string{}
	for key, values := range request.Header {
		name := strings.ToLower(key)
		canonical[name] = strings.TrimSpace(strings.Join(values, ","))
		headers = append(headers, name)
	}
	headers = append(headers, "host")
	canonical["host"] = request.URL.Host
	sort.Strings(headers)
	unique := headers[:0]
	for _, value := range headers {
		if len(unique) == 0 || unique[len(unique)-1] != value {
			unique = append(unique, value)
		}
	}
	var signed strings.Builder
	for i, name := range unique {
		if i > 0 {
			signed.WriteByte(';')
		}
		signed.WriteString(name)
	}
	var canonicalHeaders strings.Builder
	for _, name := range unique {
		canonicalHeaders.WriteString(name)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(canonical[name])
		canonicalHeaders.WriteByte('\n')
	}
	canonicalRequest := strings.Join([]string{
		request.Method, request.URL.EscapedPath(), request.URL.RawQuery,
		canonicalHeaders.String(), signed.String(), payloadHash,
	}, "\n")
	scope := now.Format("20060102") + "/" + c.Region + "/s3/aws4_request"
	stringToSign := "AWS4-HMAC-SHA256\n" + now.Format("20060102T150405Z") + "\n" +
		scope + "\n" + hash(canonicalRequest)
	dateKey := hmacSHA256([]byte("AWS4"+c.SecretAccessKey), []byte(now.Format("20060102")))
	regionKey := hmacSHA256(dateKey, []byte(c.Region))
	serviceKey := hmacSHA256(regionKey, []byte("s3"))
	signingKey := hmacSHA256(serviceKey, []byte("aws4_request"))
	signature := hex.EncodeToString(hmacSHA256(signingKey, []byte(stringToSign)))
	return "AWS4-HMAC-SHA256 Credential=" + c.AccessKeyID + "/" + scope +
		", SignedHeaders=" + signed.String() + ", Signature=" + signature
}

func hash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key, value []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(value)
	return mac.Sum(nil)
}
