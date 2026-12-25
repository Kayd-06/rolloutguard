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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

func TestDemoServerHealthy(t *testing.T) {
	srv := newDemoServer("v2", 0.0)
	h := srv.handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rec.Code)
	}
	var payload map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if payload["version"] != "v2" || payload["status"] != "ok" {
		t.Fatalf("unexpected payload: %+v", payload)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	wantMetric := "demo_http_requests_total{version=\"v2\",code=\"200\"} 2"
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), wantMetric) {
		t.Fatalf("unexpected /metrics output:\n%s", rec.Body.String())
	}
}

func TestDemoServerFaultInjected(t *testing.T) {
	srv := newDemoServer("v3-bad", 1.0)
	h := srv.handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("GET / status = %d, want 500", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("GET /healthz status = %d, want 500", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	wantMetric := "demo_http_requests_total{version=\"v3-bad\",code=\"500\"} 2"
	if !strings.Contains(rec.Body.String(), wantMetric) {
		t.Fatalf("unexpected /metrics output:\n%s", rec.Body.String())
	}
}

// TestDemoServerMetricsExposition verifies /metrics is valid Prometheus text format
// for both healthy and fault-injecting versions, and that scraping /metrics itself
// is not counted as application traffic.
func TestDemoServerMetricsExposition(t *testing.T) {
	cases := []struct {
		version   string
		errorRate float64
		wantCode  int
	}{
		{version: "v1", errorRate: 0.0, wantCode: http.StatusOK},
		{version: "v2", errorRate: 0.0, wantCode: http.StatusOK},
		{version: "v3-bad", errorRate: 1.0, wantCode: http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.version, func(t *testing.T) {
			srv := newDemoServer(tc.version, tc.errorRate)
			h := srv.handler()

			for i := 0; i < 3; i++ {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
				if rec.Code != tc.wantCode {
					t.Fatalf("GET / status = %d, want %d", rec.Code, tc.wantCode)
				}
			}

			var body string
			for i := 0; i < 2; i++ {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
				}
				if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
					t.Fatalf("GET /metrics Content-Type = %q, want text/plain exposition format", ct)
				}
				body = rec.Body.String()
			}

			parser := expfmt.NewTextParser(model.UTF8Validation)
			families, err := parser.TextToMetricFamilies(strings.NewReader(body))
			if err != nil {
				t.Fatalf("parse Prometheus exposition: %v\n%s", err, body)
			}
			fam, ok := families["demo_http_requests_total"]
			if !ok {
				t.Fatalf("demo_http_requests_total missing from /metrics:\n%s", body)
			}

			got := map[string]float64{}
			for _, m := range fam.GetMetric() {
				labels := map[string]string{}
				for _, lp := range m.GetLabel() {
					labels[lp.GetName()] = lp.GetValue()
				}
				if labels["version"] != tc.version {
					t.Fatalf("version label = %q, want %q", labels["version"], tc.version)
				}
				got[labels["code"]] = m.GetCounter().GetValue()
			}
			wantOK, wantErr := 3.0, 0.0
			if tc.wantCode == http.StatusInternalServerError {
				wantOK, wantErr = 0.0, 3.0
			}
			if got["200"] != wantOK || got["500"] != wantErr {
				t.Fatalf("counters code=200:%v code=500:%v, want %v/%v (scrapes must not be counted)", got["200"], got["500"], wantOK, wantErr)
			}
		})
	}
}
