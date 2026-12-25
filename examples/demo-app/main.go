/*
Copyright 2026 Kunal Dadlani.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"sync/atomic"
	"time"
)

type demoServer struct {
	version   string
	errorRate float64
	okCount   atomic.Uint64
	errCount  atomic.Uint64
}

func newDemoServer(version string, errorRate float64) *demoServer {
	if errorRate < 0 {
		errorRate = 0
	}
	if errorRate > 1 {
		errorRate = 1
	}
	return &demoServer{
		version:   version,
		errorRate: errorRate,
	}
}

func (s *demoServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleRoot)
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/metrics", s.handleMetrics)
	return mux
}

func (s *demoServer) handleRoot(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	injectErr := s.errorRate >= 1.0 || (s.errorRate > 0 && rand.Float64() < s.errorRate) //nolint:gosec // synthetic fault injection
	if injectErr {
		s.errCount.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"version": s.version,
			"status":  "error",
		})
		return
	}
	s.okCount.Add(1)
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"version": s.version,
		"status":  "ok",
	})
}

func (s *demoServer) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	if s.errorRate >= 0.5 {
		s.errCount.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprintf(w, "unhealthy (version=%s error_rate=%.2f)\n", s.version, s.errorRate)
		return
	}
	s.okCount.Add(1)
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, "ok (version=%s)\n", s.version)
}

func (s *demoServer) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = fmt.Fprintf(w, "# HELP demo_http_requests_total Total HTTP requests handled by the demo app.\n")
	_, _ = fmt.Fprintf(w, "# TYPE demo_http_requests_total counter\n")
	_, _ = fmt.Fprintf(w, "demo_http_requests_total{version=%q,code=\"200\"} %d\n", s.version, s.okCount.Load())
	_, _ = fmt.Fprintf(w, "demo_http_requests_total{version=%q,code=\"500\"} %d\n", s.version, s.errCount.Load())
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func main() {
	version := envOrDefault("APP_VERSION", "v1")
	port := envOrDefault("PORT", "8080")
	errorRate := 0.0
	if raw := os.Getenv("ERROR_RATE"); raw != "" {
		if parsed, err := strconv.ParseFloat(raw, 64); err == nil {
			errorRate = parsed
		}
	}

	srv := newDemoServer(version, errorRate)
	httpSrv := &http.Server{
		Addr:              ":" + port,
		Handler:           srv.handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	log.Printf("rolloutguard demo-app listening on :%s (version=%s errorRate=%.2f)", port, version, errorRate)
	if err := httpSrv.ListenAndServe(); err != nil {
		log.Fatalf("server exited: %v", err)
	}
}
