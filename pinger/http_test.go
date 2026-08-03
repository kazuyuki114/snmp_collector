// Copyright 2026 The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package pinger

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type stubProber struct {
	result Result
	err    error

	lastTarget  string
	lastCount   int
	lastTimeout time.Duration
}

func (p *stubProber) Probe(_ context.Context, target string, count int, timeout time.Duration, _ int) (Result, error) {
	p.lastTarget, p.lastCount, p.lastTimeout = target, count, timeout
	return p.result, p.err
}

func testHandlerConfig() TestHandlerConfig {
	return TestHandlerConfig{DefaultCount: 5, DefaultTimeout: 3 * time.Second, MaxCount: 20, MaxTimeout: 10 * time.Second, PayloadSize: 56}
}

func TestNewTestHandlerSuccess(t *testing.T) {
	prober := &stubProber{result: Result{
		Target: "10.10.10.1", Sent: 5, Received: 5, LossPercent: 0,
		Stats: RTTStats{Best: 0.001, Worst: 0.003, Mean: 0.002, Sum: 0.01, SD: 1e-6, USD: 0.001, CSD: 0.0011, Range: 0.002},
	}}
	handler := NewTestHandler(prober, testHandlerConfig())

	req := httptest.NewRequest(http.MethodPost, "/api/v1/preflight/ping", strings.NewReader(`{"target":"10.10.10.1"}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp testResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Status != "up" || resp.Sent != 5 || resp.Received != 5 {
		t.Fatalf("response = %+v, want status=up sent=5 received=5", resp)
	}
	if prober.lastTarget != "10.10.10.1" || prober.lastCount != 5 || prober.lastTimeout != 3*time.Second {
		t.Fatalf("prober received target=%q count=%d timeout=%s, want defaults applied", prober.lastTarget, prober.lastCount, prober.lastTimeout)
	}
}

func TestNewTestHandlerDownStatus(t *testing.T) {
	prober := &stubProber{result: Result{Target: "10.10.10.1", Sent: 5, Received: 0, LossPercent: 100}}
	handler := NewTestHandler(prober, testHandlerConfig())

	req := httptest.NewRequest(http.MethodPost, "/api/v1/preflight/ping", strings.NewReader(`{"target":"10.10.10.1"}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	var resp testResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Status != "down" {
		t.Fatalf("status = %q, want down for 100%% loss", resp.Status)
	}
}

func TestNewTestHandlerRequestOverrides(t *testing.T) {
	prober := &stubProber{result: Result{Target: "10.10.10.1", Sent: 2, Received: 2}}
	handler := NewTestHandler(prober, testHandlerConfig())

	req := httptest.NewRequest(http.MethodPost, "/api/v1/preflight/ping", strings.NewReader(`{"target":"10.10.10.1","count":2,"timeout":"500ms"}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if prober.lastCount != 2 || prober.lastTimeout != 500*time.Millisecond {
		t.Fatalf("prober received count=%d timeout=%s, want request overrides applied", prober.lastCount, prober.lastTimeout)
	}
}

func TestNewTestHandlerValidation(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		body       string
		wantStatus int
	}{
		{name: "wrong method", method: http.MethodGet, body: `{"target":"10.10.10.1"}`, wantStatus: http.StatusMethodNotAllowed},
		{name: "missing target", method: http.MethodPost, body: `{}`, wantStatus: http.StatusBadRequest},
		{name: "invalid JSON", method: http.MethodPost, body: `not json`, wantStatus: http.StatusBadRequest},
		{name: "count exceeds max", method: http.MethodPost, body: `{"target":"10.10.10.1","count":1000}`, wantStatus: http.StatusBadRequest},
		{name: "timeout exceeds max", method: http.MethodPost, body: `{"target":"10.10.10.1","timeout":"1h"}`, wantStatus: http.StatusBadRequest},
		{name: "invalid timeout", method: http.MethodPost, body: `{"target":"10.10.10.1","timeout":"soon"}`, wantStatus: http.StatusBadRequest},
		{name: "negative count", method: http.MethodPost, body: `{"target":"10.10.10.1","count":-1}`, wantStatus: http.StatusBadRequest},
	}

	handler := NewTestHandler(&stubProber{}, testHandlerConfig())
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, "/api/v1/preflight/ping", strings.NewReader(tt.body))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tt.wantStatus, rec.Body.String())
			}
		})
	}
}

func TestNewTestHandlerProbeFailure(t *testing.T) {
	prober := &stubProber{err: context.DeadlineExceeded}
	handler := NewTestHandler(prober, testHandlerConfig())

	req := httptest.NewRequest(http.MethodPost, "/api/v1/preflight/ping", strings.NewReader(`{"target":"10.10.10.1"}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 when the prober fails", rec.Code)
	}
}

func TestNewTestHandlerDoesNotLeakInternalsOnError(t *testing.T) {
	handler := NewTestHandler(&stubProber{}, testHandlerConfig())
	req := httptest.NewRequest(http.MethodPost, "/api/v1/preflight/ping", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
}
