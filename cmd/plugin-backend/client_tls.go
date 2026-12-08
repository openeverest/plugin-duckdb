package main

import (
	"net"
	"net/http"
	"os"
	"strings"
)

func clientTrustedProxyNetworks() []*net.IPNet {
	raw := strings.TrimSpace(os.Getenv("EXTERNAL_CLIENT_TRUSTED_PROXY_CIDRS"))
	if raw == "" {
		return nil
	}
	var networks []*net.IPNet
	for _, value := range strings.Split(raw, ",") {
		_, network, err := net.ParseCIDR(strings.TrimSpace(value))
		if err != nil {
			return nil
		}
		networks = append(networks, network)
	}
	return networks
}

func (s *backendServer) requireClientTLS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secure := r.TLS != nil
		if !secure && trustedClientProxy(r.RemoteAddr, s.clientTrustedProxies) {
			protocols := r.Header.Values("X-Forwarded-Proto")
			hosts := r.Header.Values("X-Forwarded-Host")
			secure = len(protocols) == 1 && protocols[0] == "https" &&
				!strings.Contains(protocols[0], ",") &&
				len(hosts) == 1 && strings.TrimSpace(hosts[0]) != "" &&
				!strings.Contains(hosts[0], ",")
		}
		if !secure {
			writeClientError(
				w,
				http.StatusUpgradeRequired,
				"tls_required",
				"external DuckDB client requests require HTTPS",
			)
			return
		}
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		next.ServeHTTP(w, r)
	})
}

func trustedClientProxy(remoteAddress string, networks []*net.IPNet) bool {
	host, _, err := net.SplitHostPort(remoteAddress)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, network := range networks {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}
