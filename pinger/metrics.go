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

import "github.com/prometheus/client_golang/prometheus"

// Metrics contains the ping scheduler's self-instrumentation. These are
// exposed only on the collector's own /metrics endpoint and are never sent
// to the active Output (mục 11.7). A zero value disables instrumentation,
// useful for tests and embedding.
type Metrics struct {
	Up           prometheus.Gauge
	Targets      prometheus.Gauge
	QueueDepth   prometheus.Gauge
	PollSkipped  *prometheus.CounterVec
	WorkerActive prometheus.Gauge
}

// NewMetrics registers the ping scheduler metrics required by the collector
// spec. Business metrics (ping_status, ping_rtt_seconds, ...) are built by
// BuildSamples and delivered through the active Output instead.
func NewMetrics(registerer prometheus.Registerer) Metrics {
	metrics := Metrics{
		Up: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "snmpcollector_ping_up",
			Help: "Whether the ping subsystem is running (1) or not (0).",
		}),
		Targets: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "snmpcollector_ping_targets",
			Help: "Number of devices currently scheduled for ICMP ping.",
		}),
		QueueDepth: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "snmpcollector_ping_scheduler_queue_depth",
			Help: "Number of ping probes waiting in the ping scheduler worker queue.",
		}),
		PollSkipped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "snmpcollector_ping_scheduler_poll_skipped_total",
			Help: "Number of scheduled ping probes skipped or deferred.",
		}, []string{"reason"}),
		WorkerActive: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "snmpcollector_ping_worker_active",
			Help: "Number of workers currently probing a device.",
		}),
	}
	if registerer != nil {
		registerer.MustRegister(
			metrics.Up,
			metrics.Targets,
			metrics.QueueDepth,
			metrics.PollSkipped,
			metrics.WorkerActive,
		)
	}
	return metrics
}
