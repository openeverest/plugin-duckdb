package httpfetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const maxRedirects = 5

type Resolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

type Policy struct {
	AllowedHosts []string
	MaxBytes     int64
	Resolver     Resolver
	Directory    string
}

func (p Policy) Fetch(ctx context.Context, rawURL string) (string, func(), error) {
	if len(p.AllowedHosts) == 0 {
		return "", nil, fmt.Errorf("HTTP source requires allowedHosts")
	}
	parsed, err := safeURL(rawURL)
	if err != nil {
		return "", nil, err
	}
	resolver := p.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return nil, fmt.Errorf("split dial address: %w", err)
			}
			ips, err := resolvePublic(ctx, resolver, host)
			if err != nil {
				return nil, err
			}
			dialer := net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
			var failures []error
			for _, ip := range ips {
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), portOf(address)))
				if dialErr == nil {
					return conn, nil
				}
				failures = append(failures, dialErr)
			}
			return nil, fmt.Errorf("all approved addresses failed: %v", errors.Join(failures...))
		},
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   2 * time.Minute,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("too many redirects")
			}
			return p.validateRequest(ctx, resolver, request.URL)
		},
	}
	if err := p.validateRequest(ctx, resolver, parsed); err != nil {
		return "", nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return "", nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return "", nil, fmt.Errorf("fetch HTTP source: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", nil, fmt.Errorf("HTTP source returned status %d", response.StatusCode)
	}
	maxBytes := p.MaxBytes
	if maxBytes <= 0 {
		maxBytes = 16 * 1024 * 1024
	}
	directory := p.Directory
	if directory == "" {
		directory = "/tmp/plugin-duckdb-http"
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", nil, err
	}
	file, err := os.CreateTemp(directory, "source-*")
	if err != nil {
		return "", nil, err
	}
	path := file.Name()
	cleanup := func() { _ = os.Remove(path) }
	ok := false
	defer func() {
		_ = file.Close()
		if !ok {
			cleanup()
		}
	}()
	written, err := io.Copy(file, io.LimitReader(response.Body, maxBytes+1))
	if err != nil {
		return "", nil, fmt.Errorf("read HTTP source: %w", err)
	}
	if written > maxBytes {
		return "", nil, fmt.Errorf("HTTP source exceeds %d bytes", maxBytes)
	}
	if err := file.Close(); err != nil {
		return "", nil, err
	}
	ok = true
	return path, cleanup, nil
}

func (p Policy) validateRequest(ctx context.Context, resolver Resolver, parsed *url.URL) error {
	parsed, err := safeURL(parsed.String())
	if err != nil {
		return err
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	allowed := false
	for _, rule := range p.AllowedHosts {
		rule = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rule), "."))
		switch {
		case strings.HasPrefix(rule, "*."):
			suffix := strings.TrimPrefix(rule, "*")
			allowed = host != strings.TrimPrefix(suffix, ".") && strings.HasSuffix(host, suffix)
		default:
			allowed = host == rule
		}
		if allowed {
			break
		}
	}
	if !allowed {
		return fmt.Errorf("HTTP source host is not allowlisted")
	}
	if host == "kubernetes.default" ||
		strings.HasPrefix(host, "kubernetes.default.") ||
		strings.HasSuffix(host, ".cluster.local") ||
		strings.HasSuffix(host, ".svc") {
		return fmt.Errorf("HTTP source host targets cluster DNS")
	}
	_, err = resolvePublic(ctx, resolver, host)
	return err
}

func safeURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("HTTP source URL is invalid")
	}
	return parsed, nil
}

func resolvePublic(ctx context.Context, resolver Resolver, host string) ([]netip.Addr, error) {
	ips, err := resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("resolve HTTP source host: %w", err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("HTTP source host resolved to no addresses")
	}
	for _, ip := range ips {
		ip = ip.Unmap()
		if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() ||
			ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
			return nil, fmt.Errorf("HTTP source host resolves to a blocked address")
		}
	}
	return ips, nil
}

func portOf(address string) string {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return "443"
	}
	return port
}

func IsHTTP(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https")
}

func Name(path string) string {
	return filepath.Base(path)
}
