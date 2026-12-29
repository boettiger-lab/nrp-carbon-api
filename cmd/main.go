package main

import (
	_ "embed"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/boettiger-lab/carbon-api/internal/fleet"
	"github.com/boettiger-lab/carbon-api/internal/prom"
)

//go:embed static/dashboard.html
var dashboardHTML []byte

//go:embed static/methodology.html
var methodologyHTML []byte

func main() {
	promURL := getenv("PROMETHEUS_URL", "https://prometheus.nrp-nautilus.io")
	addr := getenv("LISTEN_ADDR", ":8080")
	s := fleet.New(prom.NewClient(promURL, 60*time.Second))
	go s.Run()
	log.Printf("carbon-api listening on %s (prometheus=%s)", addr, promURL)
	// Timeouts so slow clients cannot hold connections open indefinitely.
	srv := &http.Server{
		Addr:              addr,
		Handler:           routes(s),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	log.Fatal(srv.ListenAndServe())
}

func routes(s *fleet.Store) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", page(dashboardHTML))
	mux.HandleFunc("GET /methodology", page(methodologyHTML))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {})
	snap := cached(20*time.Second, func() any { return s.Snapshot() })
	mux.HandleFunc("GET /api/v1/models", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, snap()) })
	mux.HandleFunc("GET /api/v1/carbon", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, legacy(snap().(*fleet.Snapshot))) })
	// ?model=<name>&range=24h|7d; without a model, the whole fleet.
	mux.HandleFunc("GET /api/v1/timeseries", func(w http.ResponseWriter, r *http.Request) {
		rng := r.URL.Query().Get("range")
		if rng == "" {
			rng = "24h"
		}
		lines, bucket, ok := s.Series(r.URL.Query().Get("model"), rng)
		if !ok {
			http.Error(w, "range must be 24h or 7d", http.StatusBadRequest)
			return
		}
		if lines == nil {
			lines = []fleet.Line{}
		}
		writeJSON(w, map[string]any{"range": rng, "step_seconds": int(bucket.Seconds()), "lines": lines})
	})
	mux.HandleFunc("GET /api/v1/carbon/timeseries", func(w http.ResponseWriter, r *http.Request) { legacySeries(w, r, s) })
	return mux
}

func page(b []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(b)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	json.NewEncoder(w).Encode(v)
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
