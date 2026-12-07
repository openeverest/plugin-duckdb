package query

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const internalQueryRouteHeader = "X-DuckDB-Internal-Query-Route"

type RoutingConfig struct {
	Owner       string
	PeerService string
	Port        int
	Token       string
	HTTPClient  *http.Client
	LookupHost  func(context.Context, string) ([]string, error)
	OwnerURL    func(string) string
	PeerURLs    func(context.Context) ([]string, error)
}

type queryRoute struct {
	Owner string `json:"owner"`
	ID    string `json:"id"`
}

type queryRouter struct {
	config RoutingConfig
	aead   cipher.AEAD
}

func newQueryRouter(config RoutingConfig) (*queryRouter, error) {
	if config.Owner == "" || config.PeerService == "" || config.Port <= 0 || config.Token == "" {
		return nil, fmt.Errorf("query routing owner, peer service, port, and token are required")
	}
	key := sha256.Sum256([]byte("plugin-duckdb-query-routing-v1\x00" + config.Token))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, fmt.Errorf("initialize query routing cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("initialize query routing AEAD: %w", err)
	}
	if config.LookupHost == nil {
		config.LookupHost = net.DefaultResolver.LookupHost
	}
	if config.HTTPClient == nil {
		config.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &queryRouter{config: config, aead: aead}, nil
}

func (r *queryRouter) encode(id string) (string, error) {
	payload, err := json.Marshal(queryRoute{Owner: r.config.Owner, ID: id})
	if err != nil {
		return "", err
	}
	nonce := make([]byte, r.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate query route nonce: %w", err)
	}
	sealed := r.aead.Seal(nonce, nonce, payload, nil)
	return "q1_" + base64.RawURLEncoding.EncodeToString(sealed), nil
}

func (r *queryRouter) decode(value string) (queryRoute, bool) {
	if !strings.HasPrefix(value, "q1_") {
		return queryRoute{}, false
	}
	sealed, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(value, "q1_"))
	if err != nil || len(sealed) < r.aead.NonceSize() {
		return queryRoute{}, false
	}
	nonce := sealed[:r.aead.NonceSize()]
	payload, err := r.aead.Open(nil, nonce, sealed[r.aead.NonceSize():], nil)
	if err != nil {
		return queryRoute{}, false
	}
	var route queryRoute
	if err := json.Unmarshal(payload, &route); err != nil ||
		route.Owner == "" || route.ID == "" {
		return queryRoute{}, false
	}
	return route, true
}

func (r *queryRouter) endpointForOwner(owner string) string {
	if r.config.OwnerURL != nil {
		return r.config.OwnerURL(owner)
	}
	return fmt.Sprintf(
		"http://%s.%s:%d",
		owner,
		r.config.PeerService,
		r.config.Port,
	)
}

func (r *queryRouter) forwardOwned(
	w http.ResponseWriter,
	request *http.Request,
	owner string,
) (bool, error) {
	if owner == r.config.Owner {
		return false, nil
	}
	return true, r.proxy(w, request, r.endpointForOwner(owner)+request.URL.Path, true)
}

func (r *queryRouter) forwardToPeers(
	w http.ResponseWriter,
	request *http.Request,
) (bool, error) {
	if request.Header.Get(internalQueryRouteHeader) != "" {
		return false, nil
	}
	if r.config.PeerURLs != nil {
		peerURLs, err := r.config.PeerURLs(request.Context())
		if err != nil {
			return false, fmt.Errorf("resolve query peers: %w", err)
		}
		var relayErr error
		for _, url := range peerURLs {
			err := r.proxy(w, request, strings.TrimRight(url, "/")+request.URL.Path, false)
			if err == nil {
				return true, nil
			}
			relayErr = err
		}
		return false, relayErr
	}
	addresses, err := r.config.LookupHost(request.Context(), r.config.PeerService)
	if err != nil {
		return false, fmt.Errorf("resolve query peers: %w", err)
	}
	var relayErr error
	for _, address := range addresses {
		url := fmt.Sprintf("http://%s:%d%s", address, r.config.Port, request.URL.Path)
		err := r.proxy(w, request, url, false)
		if err == nil {
			return true, nil
		}
		relayErr = err
	}
	return false, relayErr
}

func (r *queryRouter) proxy(
	w http.ResponseWriter,
	original *http.Request,
	url string,
	writeNotFound bool,
) error {
	request, err := http.NewRequestWithContext(
		original.Context(),
		original.Method,
		url,
		nil,
	)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", original.Header.Get("Authorization"))
	request.Header.Set(internalQueryRouteHeader, r.config.Owner)
	response, err := r.config.HTTPClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		if writeNotFound {
			for key, values := range response.Header {
				for _, value := range values {
					w.Header().Add(key, value)
				}
			}
			w.WriteHeader(response.StatusCode)
			_, err = io.Copy(w, io.LimitReader(response.Body, maxProxiedResponse))
			return err
		}
		_, _ = io.Copy(io.Discard, response.Body)
		return errQueryNotOwned
	}
	for key, values := range response.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(response.StatusCode)
	_, err = io.Copy(w, io.LimitReader(response.Body, maxProxiedResponse))
	return err
}

var errQueryNotOwned = fmt.Errorf("query is not owned by peer")

const maxProxiedResponse = 9 * 1024 * 1024
