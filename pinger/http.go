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
	"time"
)

// TestHandlerConfig bounds the on-demand preflight ping endpoint (mục 11.8).
// It intentionally mirrors the SNMP preflight guardrails: a request cannot
// exceed the server's hard maximums, and results are never persisted or fed
// into the production ping scheduler.
type TestHandlerConfig struct {
	DefaultCount   int
	DefaultTimeout time.Duration
	MaxCount       int
	MaxTimeout     time.Duration
	PayloadSize    int
}

type testRequest struct {
	Target  string `json:"target"`
	Count   int    `json:"count,omitempty"`
	Timeout string `json:"timeout,omitempty"`
}

type testRTTSeconds struct {
	Best  float64 `json:"best"`
	Worst float64 `json:"worst"`
	Mean  float64 `json:"mean"`
	Sum   float64 `json:"sum"`
	SD    float64 `json:"sd"`
	USD   float64 `json:"usd"`
	CSD   float64 `json:"csd"`
	Range float64 `json:"range"`
}

type testResponse struct {
	Target      string         `json:"target"`
	Status      string         `json:"status"`
	Sent        int            `json:"sent"`
	Received    int            `json:"received"`
	LossPercent float64        `json:"lossPercent"`
	RTTSeconds  testRTTSeconds `json:"rttSeconds"`
}

// NewTestHandler returns POST /api/v1/preflight/ping (mục 11.8): a
// synchronous, read-only ICMP probe used to validate a target before it is
// committed to the device inventory. It does not create scheduler state and
// does not send samples to the active Output.
//
// This handler performs no authentication or CIDR allowlisting of its own
// (mục 17.2 flags the SSRF risk of probing arbitrary targets); callers must
// front it with the same network/authn boundary as the rest of the admin
// HTTP server before exposing it beyond a trusted network.
func NewTestHandler(prober Prober, config TestHandlerConfig) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST method expected", http.StatusMethodNotAllowed)
			return
		}

		var req testRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		if err := decoder.Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
		if req.Target == "" {
			writeError(w, http.StatusBadRequest, "target is required")
			return
		}

		count := config.DefaultCount
		if req.Count != 0 {
			count = req.Count
		}
		if count <= 0 {
			writeError(w, http.StatusBadRequest, "count must be positive")
			return
		}
		if count > config.MaxCount {
			writeError(w, http.StatusBadRequest, "count exceeds the server maximum")
			return
		}

		timeout := config.DefaultTimeout
		if req.Timeout != "" {
			parsed, err := time.ParseDuration(req.Timeout)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid timeout: "+err.Error())
				return
			}
			timeout = parsed
		}
		if timeout <= 0 {
			writeError(w, http.StatusBadRequest, "timeout must be positive")
			return
		}
		if timeout > config.MaxTimeout {
			writeError(w, http.StatusBadRequest, "timeout exceeds the server maximum")
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), timeout*time.Duration(count)+timeout)
		defer cancel()
		result, err := prober.Probe(ctx, req.Target, count, timeout, config.PayloadSize)
		if err != nil {
			writeError(w, http.StatusBadGateway, "ping probe failed: "+err.Error())
			return
		}

		status := "down"
		if result.Received > 0 {
			status = "up"
		}
		writeJSON(w, http.StatusOK, testResponse{
			Target:      result.Target,
			Status:      status,
			Sent:        result.Sent,
			Received:    result.Received,
			LossPercent: result.LossPercent,
			RTTSeconds: testRTTSeconds{
				Best: result.Stats.Best, Worst: result.Stats.Worst, Mean: result.Stats.Mean, Sum: result.Stats.Sum,
				SD: result.Stats.SD, USD: result.Stats.USD, CSD: result.Stats.CSD, Range: result.Stats.Range,
			},
		})
	})
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
