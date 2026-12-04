package main

import (
	"embed"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"time"
)

//go:embed dist/main.js
var frontend embed.FS

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /main.js", func(w http.ResponseWriter, _ *http.Request) {
		data, err := frontend.ReadFile("dist/main.js")
		if err != nil {
			http.Error(w, "frontend bundle is unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/javascript")
		_, _ = w.Write(data)
	})
	mux.HandleFunc("GET /api/v1/info", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]string{
			"name":  "plugin-duckdb",
			"phase": "0",
		})
	})

	address := ":8080"
	if value := os.Getenv("LISTEN_ADDRESS"); value != "" {
		address = value
	}
	server := &http.Server{
		Addr:              address,
		Handler:           requestLog(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("plugin backend listening on %s", address)
	if err := server.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func requestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s", r.Method, r.URL.Path)
		next.ServeHTTP(w, r)
	})
}
