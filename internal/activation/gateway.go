package activation

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

type Config struct {
	TargetURL      string
	Token          string
	StartupTimeout time.Duration
	PollInterval   time.Duration
	ReadyCache     time.Duration
	ProbeClient    *http.Client
}

type Gateway struct {
	target         *url.URL
	token          string
	proxy          *httputil.ReverseProxy
	probeClient    *http.Client
	startupTimeout time.Duration
	pollInterval   time.Duration
	readyCache     time.Duration

	readyUntilUnixMilli atomic.Int64
	demand              atomic.Int64
	waiting             atomic.Int64
	activations         atomic.Int64
}

type Metrics struct {
	Demand      int64 `json:"demand"`
	Waiting     int64 `json:"waiting"`
	Activations int64 `json:"activations"`
}

func NewGateway(config Config) (*Gateway, error) {
	if config.TargetURL == "" {
		return nil, fmt.Errorf("target URL is required")
	}
	target, err := url.Parse(config.TargetURL)
	if err != nil {
		return nil, fmt.Errorf("parse target URL: %w", err)
	}
	if target.Scheme != "http" && target.Scheme != "https" {
		return nil, fmt.Errorf("target URL must use http or https")
	}
	if target.Host == "" {
		return nil, fmt.Errorf("target URL host is required")
	}
	if config.Token == "" {
		return nil, fmt.Errorf("query authentication token is required")
	}
	if config.StartupTimeout <= 0 {
		config.StartupTimeout = 2 * time.Minute
	}
	if config.PollInterval <= 0 {
		config.PollInterval = 250 * time.Millisecond
	}
	if config.ReadyCache <= 0 {
		config.ReadyCache = time.Second
	}
	if config.ProbeClient == nil {
		config.ProbeClient = &http.Client{Timeout: 2 * time.Second}
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]string{
				"code":    "runtime_unavailable",
				"message": "DuckDB worker is not ready; retry the request",
			},
		})
		_ = err
	}
	return &Gateway{
		target:         target,
		token:          config.Token,
		proxy:          proxy,
		probeClient:    config.ProbeClient,
		startupTimeout: config.StartupTimeout,
		pollInterval:   config.PollInterval,
		readyCache:     config.ReadyCache,
	}, nil
}

func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	})
	mux.HandleFunc("GET /activation/metrics", g.writeMetrics)
	mux.Handle("/", http.HandlerFunc(g.activateAndProxy))
	return mux
}

func (g *Gateway) writeMetrics(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, Metrics{
		Demand:      g.demand.Load(),
		Waiting:     g.waiting.Load(),
		Activations: g.activations.Load(),
	})
}

func (g *Gateway) activateAndProxy(w http.ResponseWriter, request *http.Request) {
	const prefix = "Bearer "
	authorization := request.Header.Get("Authorization")
	if !strings.HasPrefix(authorization, prefix) ||
		subtle.ConstantTimeCompare(
			[]byte(strings.TrimPrefix(authorization, prefix)),
			[]byte(g.token),
		) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": map[string]string{
				"code":    "unauthorized",
				"message": "a valid bearer token is required",
			},
		})
		return
	}
	g.demand.Add(1)
	defer g.demand.Add(-1)

	wasReady := time.Now().UnixMilli() < g.readyUntilUnixMilli.Load()
	if !wasReady {
		g.waiting.Add(1)
		g.activations.Add(1)
	}
	ready, err := g.waitForReady(request.Context())
	if !wasReady {
		g.waiting.Add(-1)
	}
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]string{
				"code":    "worker_activation_timeout",
				"message": "DuckDB worker did not become ready before the activation timeout",
			},
		})
		return
	}
	if !ready {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	g.proxy.ServeHTTP(w, request)
}

func (g *Gateway) waitForReady(ctx context.Context) (bool, error) {
	if time.Now().UnixMilli() < g.readyUntilUnixMilli.Load() {
		return true, nil
	}
	timeout, cancel := context.WithTimeout(ctx, g.startupTimeout)
	defer cancel()
	ticker := time.NewTicker(g.pollInterval)
	defer ticker.Stop()
	for {
		readyURL := *g.target
		readyURL.Path = "/readyz"
		readyURL.RawQuery = ""
		request, err := http.NewRequestWithContext(timeout, http.MethodGet, readyURL.String(), nil)
		if err != nil {
			return false, err
		}
		response, err := g.probeClient.Do(request)
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				g.readyUntilUnixMilli.Store(time.Now().Add(g.readyCache).UnixMilli())
				return true, nil
			}
		}
		select {
		case <-timeout.Done():
			return false, timeout.Err()
		case <-ticker.C:
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
